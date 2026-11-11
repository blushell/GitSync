// Package changes collects working-tree changes, decides what may be sent to
// the model, trims large diffs and scans for secrets.
package changes

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/gitsync/gitsync/internal/config"
	"github.com/gitsync/gitsync/internal/gitx"
)

type Kind string

const (
	Added    Kind = "added"
	Modified Kind = "modified"
	Deleted  Kind = "deleted"
	Renamed  Kind = "renamed"
)

// Mode says how a file is handled.
type Mode int

const (
	SendDiff  Mode = iota // full (possibly truncated) diff goes to the model
	Summarize             // committed, model only sees name + stats
	Excluded              // never sent, never committed (secrets)
)

type File struct {
	Path     string
	OrigPath string // for renames
	Kind     Kind
	Mode     Mode
	Reason   string // why summarized/excluded
	Diff     string // text shown to the model
	Added    int
	Removed  int
	Binary   bool
}

// Paths returns the pathspecs needed to commit this file (both sides of a rename).
func (f File) Paths() []string {
	if f.OrigPath != "" && f.OrigPath != f.Path {
		return []string{f.Path, f.OrigPath}
	}
	return []string{f.Path}
}

// Collect reads `git status` and builds the file list. Must be run from the repo root.
func Collect(cfg config.Config) ([]File, error) {
	out, err := gitx.Run("status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return nil, err
	}
	hasHead := gitx.HasHead()
	tokens := strings.Split(out, "\x00")
	var files []File
	for i := 0; i < len(tokens); i++ {
		t := tokens[i]
		if len(t) < 4 {
			continue
		}
		x, y, p := t[0], t[1], t[3:]
		f := File{Path: p}
		switch {
		case x == 'U' || y == 'U' || (x == 'A' && y == 'A') || (x == 'D' && y == 'D'):
			return nil, fmt.Errorf("merge conflict in %s: resolve conflicts first", p)
		case x == 'R' || x == 'C':
			f.Kind = Renamed
			if i+1 < len(tokens) {
				f.OrigPath = tokens[i+1]
				i++
			}
			if x == 'C' {
				f.Kind, f.OrigPath = Added, ""
			}
		case x == '?' || x == 'A':
			f.Kind = Added
		case x == 'D' || y == 'D':
			f.Kind = Deleted
		default:
			f.Kind = Modified
		}
		if !hasHead && f.Kind != Deleted {
			f.Kind = Added
		}
		classify(&f, cfg)
		if f.Mode != Excluded {
			loadDiff(&f, hasHead)
		}
		files = append(files, f)
	}
	budget(files, cfg)
	return files, nil
}

func matchAny(p string, patterns []string) (string, bool) {
	p = strings.ReplaceAll(p, "\\", "/")
	base := path.Base(p)
	for _, pat := range patterns {
		pat = strings.ReplaceAll(pat, "\\", "/")
		if strings.HasSuffix(pat, "/") { // directory pattern: any path segment
			dir := strings.TrimSuffix(pat, "/")
			if strings.HasPrefix(p, dir+"/") || strings.Contains(p, "/"+dir+"/") {
				return pat, true
			}
			continue
		}
		if ok, _ := path.Match(pat, base); ok {
			return pat, true
		}
		if ok, _ := path.Match(pat, p); ok {
			return pat, true
		}
	}
	return "", false
}

func classify(f *File, cfg config.Config) {
	if pat, ok := matchAny(f.Path, cfg.NeverSend); ok {
		if _, allowed := matchAny(f.Path, cfg.AllowSend); !allowed {
			f.Mode = Excluded
			f.Reason = fmt.Sprintf("matches never_send pattern %q", pat)
			return
		}
	}
	if pat, ok := matchAny(f.Path, cfg.SummarizeOnly); ok {
		f.Mode = Summarize
		f.Reason = fmt.Sprintf("generated/lockfile (%s)", pat)
	}
}

func isBinary(b []byte) bool {
	n := len(b)
	if n > 8000 {
		n = 8000
	}
	return bytes.IndexByte(b[:n], 0) >= 0
}

func loadDiff(f *File, hasHead bool) {
	if f.Kind == Added {
		info, err := os.Stat(f.Path)
		if err != nil || info.IsDir() {
			f.Mode, f.Reason = Summarize, "directory or submodule"
			return
		}
		data, err := os.ReadFile(f.Path)
		if err != nil {
			f.Mode, f.Reason = Summarize, "unreadable"
			return
		}
		if isBinary(data) {
			f.Binary = true
			f.Mode, f.Reason = Summarize, fmt.Sprintf("binary file, %d bytes", len(data))
			return
		}
		text := strings.ReplaceAll(string(data), "\r\n", "\n")
		lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
		f.Added = len(lines)
		var sb strings.Builder
		sb.WriteString("new file\n")
		for _, l := range lines {
			sb.WriteString("+")
			sb.WriteString(l)
			sb.WriteString("\n")
		}
		f.Diff = sb.String()
		return
	}
	if !hasHead {
		return
	}
	args := []string{"diff", "HEAD", "-M", "--no-color", "--no-ext-diff", "--"}
	args = append(args, f.Paths()...)
	if stat, err := gitx.Run(append([]string{"diff", "HEAD", "-M", "--numstat", "--"}, f.Paths()...)...); err == nil {
		for _, line := range strings.Split(stat, "\n") {
			fs := strings.Fields(line)
			if len(fs) >= 2 {
				if fs[0] == "-" {
					f.Binary = true
				}
				var a, r int
				fmt.Sscan(fs[0], &a)
				fmt.Sscan(fs[1], &r)
				f.Added += a
				f.Removed += r
			}
		}
	}
	if f.Binary {
		f.Mode, f.Reason = Summarize, "binary file"
		return
	}
	out, err := gitx.Run(args...)
	if err != nil {
		f.Mode, f.Reason = Summarize, "diff unavailable"
		return
	}
	// Drop the "diff --git / index" header noise; keep hunks.
	var sb strings.Builder
	for _, l := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(l, "diff --git") || strings.HasPrefix(l, "index ") ||
			strings.HasPrefix(l, "--- ") || strings.HasPrefix(l, "+++ ") {
			continue
		}
		sb.WriteString(l)
		sb.WriteString("\n")
	}
	f.Diff = sb.String()
}

// budget truncates per-file diffs and downgrades files to summaries once the
// total budget is used up. Smaller diffs get priority.
func budget(files []File, cfg config.Config) {
	for i := range files {
		if files[i].Mode == SendDiff && len(files[i].Diff) > cfg.MaxFileChars {
			files[i].Diff = truncate(files[i].Diff, cfg.MaxFileChars)
		}
	}
	order := make([]int, 0, len(files))
	for i := range files {
		if files[i].Mode == SendDiff {
			order = append(order, i)
		}
	}
	// simple insertion sort by diff size
	for a := 1; a < len(order); a++ {
		for b := a; b > 0 && len(files[order[b]].Diff) < len(files[order[b-1]].Diff); b-- {
			order[b], order[b-1] = order[b-1], order[b]
		}
	}
	used := 0
	for _, i := range order {
		if used+len(files[i].Diff) > cfg.MaxTotalChars {
			files[i].Mode = Summarize
			files[i].Reason = "diff budget exceeded"
			continue
		}
		used += len(files[i].Diff)
	}
}

func truncate(diff string, max int) string {
	lines := strings.Split(diff, "\n")
	var sb strings.Builder
	for i, l := range lines {
		if sb.Len()+len(l)+1 > max {
			sb.WriteString(fmt.Sprintf("[... %d more lines truncated ...]\n", len(lines)-i))
			break
		}
		sb.WriteString(l)
		sb.WriteString("\n")
	}
	return sb.String()
}

// Summary returns a one-line description used for summarized files.
func (f File) Summary() string {
	s := string(f.Kind)
	if f.OrigPath != "" {
		s += " from " + f.OrigPath
	}
	if f.Binary {
		s += ", binary"
	} else if f.Added+f.Removed > 0 {
		s += fmt.Sprintf(", +%d -%d lines", f.Added, f.Removed)
	}
	if f.Reason != "" {
		s += " (" + f.Reason + ")"
	}
	return s
}

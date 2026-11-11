// Package gitx wraps the git command line.
package gitx

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
)

// Run executes git with args and returns trimmed stdout.
func Run(args ...string) (string, error) {
	return RunInput("", args...)
}

// RunInput executes git with stdin set to input.
func RunInput(input string, args ...string) (string, error) {
	return RunEnv(nil, input, args...)
}

// RunEnv executes git with extra environment variables (e.g. GIT_INDEX_FILE).
func RunEnv(env []string, input string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if input != "" {
		cmd.Stdin = strings.NewReader(input)
	}
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		return stdout.String(), fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return strings.TrimRight(stdout.String(), "\r\n"), nil
}

// RunInteractive runs git attached to the terminal (for push, so credential prompts work).
func RunInteractive(args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

func RepoRoot() (string, error) {
	out, err := Run("rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("not inside a git repository")
	}
	return strings.TrimSpace(out), nil
}

func HasHead() bool {
	_, err := Run("rev-parse", "--verify", "-q", "HEAD")
	return err == nil
}

// CurrentBranch returns the checked-out branch name, or "" when HEAD is detached.
func CurrentBranch() string {
	out, err := Run("symbolic-ref", "--short", "-q", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func Upstream(branch string) string {
	out, err := Run("rev-parse", "--abbrev-ref", "--symbolic-full-name", branch+"@{upstream}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func Remotes() []string {
	out, err := Run("remote")
	if err != nil || out == "" {
		return nil
	}
	return strings.Fields(out)
}

// PickRemote returns preferred if it exists, else "origin", else the first remote.
func PickRemote(preferred string) string {
	rs := Remotes()
	for _, want := range []string{preferred, "origin"} {
		for _, r := range rs {
			if want != "" && r == want {
				return r
			}
		}
	}
	if len(rs) > 0 {
		return rs[0]
	}
	return ""
}

func RecentSubjects(n int) []string {
	out, err := Run("log", fmt.Sprintf("-%d", n), "--no-merges", "--format=%s")
	if err != nil || out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// Branch is a branch name as it would be pushed (without the remote prefix).
type Branch struct {
	Name     string
	Local    bool
	Remote   bool
	Current  bool
	Upstream string
	Updated  string // relative date of last commit
	sortKey  int64
}

// Branches merges local branches and branches on remote into one list,
// current branch first, then most recently updated.
func Branches(remote string) []Branch {
	byName := map[string]*Branch{}
	current := CurrentBranch()

	add := func(ref, kind string) {
		out, err := Run("for-each-ref", "--format=%(refname:short)%09%(upstream:short)%09%(committerdate:relative)%09%(committerdate:unix)", ref)
		if err != nil || out == "" {
			return
		}
		for _, line := range strings.Split(out, "\n") {
			f := strings.Split(line, "\t")
			if len(f) < 4 {
				continue
			}
			name := f[0]
			if kind == "remote" {
				if !strings.HasPrefix(name, remote+"/") {
					continue
				}
				name = strings.TrimPrefix(name, remote+"/")
				if name == "HEAD" || name == "" {
					continue
				}
			}
			b, ok := byName[name]
			if !ok {
				b = &Branch{Name: name}
				byName[name] = b
			}
			var ts int64
			fmt.Sscan(f[3], &ts)
			if ts > b.sortKey {
				b.sortKey, b.Updated = ts, f[2]
			}
			if kind == "local" {
				b.Local = true
				b.Upstream = f[1]
			} else {
				b.Remote = true
			}
		}
	}
	add("refs/heads", "local")
	if remote != "" {
		add("refs/remotes/"+remote, "remote")
	}
	if current != "" {
		if _, ok := byName[current]; !ok { // unborn branch in a brand-new repo
			byName[current] = &Branch{Name: current, Local: true}
		}
		byName[current].Current = true
	}

	list := make([]Branch, 0, len(byName))
	for _, b := range byName {
		list = append(list, *b)
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Current != list[j].Current {
			return list[i].Current
		}
		if list[i].sortKey != list[j].sortKey {
			return list[i].sortKey > list[j].sortKey
		}
		return list[i].Name < list[j].Name
	})
	return list
}

// Fetch refreshes remote branches; errors are returned but are safe to ignore.
func Fetch(remote string) error {
	if remote == "" {
		return nil
	}
	cmd := exec.Command("git", "fetch", "--prune", "--quiet", remote)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0") // never block the UI on a password prompt
	return cmd.Run()
}

func ValidBranchName(name string) bool {
	if strings.TrimSpace(name) == "" {
		return false
	}
	_, err := Run("check-ref-format", "--branch", name)
	return err == nil
}

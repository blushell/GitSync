// gitsync: AI commit messages from free OpenRouter models, reviewed in a
// Bubble Tea UI, committed in logical groups and pushed to the branch you pick.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/gitsync/gitsync/internal/changes"
	"github.com/gitsync/gitsync/internal/config"
	"github.com/gitsync/gitsync/internal/gitx"
	"github.com/gitsync/gitsync/internal/llm"
	"github.com/gitsync/gitsync/internal/ui"
)

var version = "0.3.0"

var (
	okStyle   = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#1A7F37", Dark: "#4ADE80"})
	errStyle  = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#CF222E", Dark: "#F87171"})
	warnStyle = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#9A6700", Dark: "#FACC15"})
	dimStyle  = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#6E7781", Dark: "#7D8590"})
	boldStyle = lipgloss.NewStyle().Bold(true)
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, errStyle.Render("✗ "+err.Error()))
		os.Exit(1)
	}
}

func run() error {
	dryRun := flag.Bool("dry-run", false, "show the proposed commits and branch, change nothing")
	noPush := flag.Bool("no-push", false, "commit on the current branch but do not push")
	yes := flag.Bool("yes", false, "no interface, for scripts and AI agents: commit everything and push the current branch")
	single := flag.Bool("single", false, "put everything in one commit")
	models := flag.String("model", "", "comma-separated model ids to use instead of the configured list")
	initCfg := flag.Bool("init", false, "write a default config.json next to the executable")
	showCfg := flag.Bool("config", false, "print which config file is used")
	showVer := flag.Bool("version", false, "print version")
	debug := flag.Bool("debug", false, "save raw model replies to a log file in the temp folder")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "gitsync %s - AI commit messages + push\n\nUsage: git ai [flags]\n\nFlags:\n", version)
		flag.PrintDefaults()
	}
	flag.Parse()

	if *showVer {
		fmt.Println("gitsync", version)
		return nil
	}
	if *initCfg {
		path := config.Candidates()[0] // $GITSYNC_CONFIG, else next to the executable
		if err := config.WriteDefault(path); err != nil {
			return err
		}
		fmt.Println(okStyle.Render("✓ wrote " + path))
		fmt.Println(dimStyle.Render("  put your OpenRouter key in api_key (or set OPENROUTER_API_KEY)"))
		return nil
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if *showCfg {
		if cfg.Path == "" {
			fmt.Println("no config file found; using defaults. Looked in:")
			for _, p := range config.Candidates() {
				fmt.Println("  " + p)
			}
		} else {
			fmt.Println(cfg.Path)
		}
		fmt.Println("api key set:", cfg.APIKey != "")
		fmt.Println("models:", strings.Join(cfg.Models, ", "))
		return nil
	}
	if *debug {
		cfg.Debug = true
	}
	if *models != "" {
		cfg.Models = splitList(*models)
	}

	root, err := gitx.RepoRoot()
	if err != nil {
		return err
	}
	if err := os.Chdir(root); err != nil {
		return err
	}

	files, err := changes.Collect(cfg)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		fmt.Println(okStyle.Render("✓ nothing to commit, working tree clean"))
		return nil
	}
	sendable := 0
	for _, f := range files {
		if f.Mode != changes.Excluded {
			sendable++
		}
	}
	if sendable == 0 {
		fmt.Println(warnStyle.Render("Only files matching never_send changed; nothing to commit:"))
		for _, f := range files {
			fmt.Println("  " + f.Path)
		}
		return nil
	}

	branch := gitx.CurrentBranch()
	remote := gitx.PickRemote(cfg.Remote)

	decide := ui.Run
	if *yes {
		decide = autoAccept
	}
	out, err := decide(ui.Options{
		RepoName: filepath.Base(root),
		Files:    files,
		Findings: changes.Scan(files),
		Client:   llm.New(cfg),
		Branch:   branch,
		Remote:   remote,
		Recent:   gitx.RecentSubjects(10),
		Single:   *single,
		DryRun:   *dryRun,
		NoPush:   *noPush,
	})
	if err != nil {
		return err
	}
	if !out.Accepted {
		fmt.Println(dimStyle.Render("cancelled, nothing changed"))
		return nil
	}

	printPlan(out, branch, remote)
	if *dryRun {
		fmt.Println(warnStyle.Render("\ndry run: nothing was committed or pushed"))
		return nil
	}
	return execute(out, branch, remote)
}

// autoAccept is the --yes counterpart of ui.Run: it accepts the model's commits
// for the current branch without asking, and fails where a person would have to decide.
func autoAccept(opt ui.Options) (ui.Outcome, error) {
	if opt.Branch == "" {
		return ui.Outcome{}, fmt.Errorf("HEAD is detached; switch to a branch first")
	}
	if len(opt.Findings) > 0 {
		var sb strings.Builder
		for _, f := range opt.Findings {
			fmt.Fprintf(&sb, "\n  %s: %s: %s", f.Path, f.Rule, f.Preview)
		}
		return ui.Outcome{}, fmt.Errorf("possible secrets found, nothing was sent or committed:%s\nRemove them, or have a person run `git ai` to review", sb.String())
	}
	// Nobody is there to answer a login prompt: make git fail instead of hanging.
	os.Setenv("GIT_TERMINAL_PROMPT", "0")
	os.Setenv("GCM_INTERACTIVE", "false")

	var sendable []changes.File
	for _, f := range opt.Files {
		if f.Mode == changes.Excluded {
			fmt.Println(warnStyle.Render("skipped (not sent, not committed): " + f.Path))
			continue
		}
		sendable = append(sendable, f)
	}
	res, err := opt.Client.Generate(context.Background(), llm.Request{
		Files:  sendable,
		Branch: opt.Branch,
		Recent: opt.Recent,
		Single: opt.Single,
	}, func(s string) { fmt.Fprintln(os.Stderr, dimStyle.Render(s)) })
	if err != nil {
		return ui.Outcome{}, err
	}
	return ui.Outcome{
		Accepted:     true,
		Files:        opt.Files,
		Commits:      res.Commits,
		Model:        res.Model,
		TargetBranch: opt.Branch,
		Push:         !opt.NoPush && opt.Remote != "",
	}, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func printPlan(out ui.Outcome, current, remote string) {
	fmt.Println()
	target := out.TargetBranch
	switch {
	case out.CreateBranch:
		fmt.Printf("%s new branch %s\n", boldStyle.Render("→"), boldStyle.Render(target))
	case target != current && target != "":
		fmt.Printf("%s switch to %s\n", boldStyle.Render("→"), boldStyle.Render(target))
	}
	for i, c := range out.Commits {
		subject := strings.SplitN(c.Message, "\n", 2)[0]
		fmt.Printf("%s %s %s\n", dimStyle.Render(fmt.Sprintf("%d.", i+1)), subject, dimStyle.Render(fmt.Sprintf("(%d files)", len(c.Files))))
	}
	if out.Push {
		fmt.Printf("%s push to %s/%s\n", boldStyle.Render("→"), remote, target)
	}
}

func execute(out ui.Outcome, current, remote string) error {
	target := out.TargetBranch

	// 1. move to the target branch first so the commits land where they will be pushed
	if target != "" && target != current {
		var err error
		switch {
		case out.CreateBranch && !gitx.HasHead():
			_, err = gitx.Run("symbolic-ref", "HEAD", "refs/heads/"+target)
		case out.CreateBranch:
			_, err = gitx.Run("switch", "-c", target)
		default:
			_, err = gitx.Run("switch", target)
		}
		if err != nil {
			return fmt.Errorf("could not switch to %s, nothing was committed:\n%v", target, err)
		}
		fmt.Println(okStyle.Render("✓ on branch " + target))
	}

	// 2. commits
	byPath := map[string]changes.File{}
	for _, f := range out.Files {
		byPath[f.Path] = f
	}
	tmp, err := os.MkdirTemp("", "gitsync-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	made := 0
	for i, c := range out.Commits {
		// Each commit is built in its own temporary index, starting from HEAD and
		// containing exactly this group's files as they are on disk. This works no
		// matter how the files are currently staged, and still runs commit hooks.
		var present, gone, all []string
		for _, p := range c.Files {
			f, ok := byPath[p]
			if !ok || f.Mode == changes.Excluded {
				continue
			}
			for _, sp := range f.Paths() {
				lit := ":(literal)" + sp // so names with * or ? are not globs
				all = append(all, lit)
				if _, err := os.Lstat(sp); err == nil {
					present = append(present, lit)
				} else {
					gone = append(gone, lit)
				}
			}
		}
		if len(all) == 0 {
			continue
		}
		write := func(name string, specs []string) string {
			p := filepath.Join(tmp, fmt.Sprintf("%s-%d", name, i))
			_ = os.WriteFile(p, []byte(strings.Join(specs, "\x00")), 0o600)
			return p
		}
		msgFile := filepath.Join(tmp, fmt.Sprintf("msg-%d", i))
		if err := os.WriteFile(msgFile, []byte(c.Message+"\n"), 0o600); err != nil {
			return err
		}
		env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, fmt.Sprintf("index-%d", i))}

		var err error
		if gitx.HasHead() {
			_, err = gitx.RunEnv(env, "", "read-tree", "HEAD")
		} else {
			_, err = gitx.RunEnv(env, "", "read-tree", "--empty")
		}
		if err == nil && len(present) > 0 {
			_, err = gitx.RunEnv(env, "", "add", "-A", "-f", "--pathspec-from-file="+write("present", present), "--pathspec-file-nul")
		}
		if err == nil && len(gone) > 0 {
			_, err = gitx.RunEnv(env, "", "rm", "--cached", "-q", "--ignore-unmatch", "--pathspec-from-file="+write("gone", gone), "--pathspec-file-nul")
		}
		if err != nil {
			return commitFailed(i, made, out, err)
		}
		subject := strings.SplitN(c.Message, "\n", 2)[0]
		if gitx.HasHead() {
			if _, derr := gitx.RunEnv(env, "", "diff", "--cached", "--quiet", "HEAD"); derr == nil {
				fmt.Printf("%s %s %s\n", warnStyle.Render("–"), subject, dimStyle.Render("(no changes left, skipped)"))
				continue
			}
		}
		if _, err := gitx.RunEnv(env, "", "commit", "-q", "--cleanup=strip", "-F", msgFile); err != nil {
			return commitFailed(i, made, out, err)
		}
		made++
		// Bring the real index in line with the new commit for these paths.
		if _, err := gitx.Run("reset", "-q", "--pathspec-from-file="+write("all", all), "--pathspec-file-nul"); err != nil {
			for _, sp := range all {
				_, _ = gitx.Run("reset", "-q", "--", sp)
			}
		}
		hash, _ := gitx.Run("rev-parse", "--short", "HEAD")
		fmt.Printf("%s %s %s\n", okStyle.Render("✓"), dimStyle.Render(hash), subject)
	}

	// 3. push
	if !out.Push {
		if remote == "" {
			fmt.Println(warnStyle.Render("no remote configured, skipped push"))
		}
		return nil
	}
	fmt.Println(dimStyle.Render(fmt.Sprintf("pushing to %s/%s …", remote, target)))
	if err := gitx.RunInteractive("push", "-u", remote, target); err != nil {
		return fmt.Errorf("push failed; your commits are saved locally. Fix the problem and run: git push -u %s %s", remote, target)
	}
	fmt.Println(okStyle.Render(fmt.Sprintf("✓ pushed to %s/%s", remote, target)))
	return nil
}

func commitFailed(i, made int, out ui.Outcome, err error) error {
	done := ""
	if made > 0 {
		done = fmt.Sprintf(" (%d commit(s) before it were made)", made)
	}
	return fmt.Errorf("commit %d of %d failed%s; nothing was pushed:\n%v", i+1, len(out.Commits), done, err)
}

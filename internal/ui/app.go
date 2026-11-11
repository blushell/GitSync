// Package ui is the Bubble Tea interface: secret warning, commit review/edit
// and branch picker. It never touches the repository; it only returns an Outcome.
package ui

import (
	"context"
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/gitsync/gitsync/internal/changes"
	"github.com/gitsync/gitsync/internal/gitx"
	"github.com/gitsync/gitsync/internal/llm"
)

type phase int

const (
	phaseSecrets phase = iota
	phaseGenerating
	phaseReview
	phaseEdit
	phaseHint
	phaseBranch
	phaseNewBranch
	phaseError
)

type Options struct {
	RepoName string
	Files    []changes.File // everything, including excluded files
	Findings []changes.Finding
	Client   *llm.Client
	Branch   string // current branch ("" = detached)
	Remote   string // "" = no remote
	Recent   []string
	Single   bool
	DryRun   bool
	NoPush   bool
}

type Outcome struct {
	Accepted     bool
	Files        []changes.File // final file list (after the secrets decision)
	Commits      []llm.Commit
	Model        string
	TargetBranch string // branch to commit on and push to
	CreateBranch bool   // TargetBranch does not exist yet
	Push         bool
}

// messages
type (
	progressMsg string
	genDoneMsg  struct {
		res llm.Result
		err error
	}
	branchesMsg []gitx.Branch
)

type model struct {
	opt   Options
	phase phase
	w, h  int

	files []changes.File

	// generation
	spin     spinner.Model
	status   string
	progress chan string
	cancel   context.CancelFunc
	single   bool
	hint     string

	// review
	commits []llm.Commit
	notes   []string
	usedBy  string
	took    string
	cursor  int
	editor  textarea.Model
	input   textinput.Model
	errText string

	// branch picker
	branches   []gitx.Branch
	fetching   bool
	filter     textinput.Model
	bCursor    int
	newBranch  textinput.Model
	branchNote string

	out Outcome
}

// Run shows the interface and returns what the user decided.
func Run(opt Options) (Outcome, error) {
	m := newModel(opt)
	p := tea.NewProgram(m, tea.WithAltScreen())
	final, err := p.Run()
	if err != nil {
		return Outcome{}, err
	}
	fm := final.(*model)
	if fm.cancel != nil {
		fm.cancel()
	}
	return fm.out, nil
}

func newModel(opt Options) *model {
	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = sAccent

	ed := textarea.New()
	ed.ShowLineNumbers = false
	ed.CharLimit = 0
	ed.Prompt = "┃ "

	in := textinput.New()
	in.Placeholder = "e.g. use the scope 'api', or make it one commit"
	in.CharLimit = 300

	fl := textinput.New()
	fl.Placeholder = "type to filter branches"
	fl.Prompt = "🔍 "

	nb := textinput.New()
	nb.Placeholder = "feature/my-branch"
	nb.Prompt = "new branch: "

	m := &model{
		opt:       opt,
		files:     append([]changes.File(nil), opt.Files...),
		spin:      sp,
		single:    opt.Single,
		editor:    ed,
		input:     in,
		filter:    fl,
		newBranch: nb,
		w:         100,
		h:         30,
	}
	if len(opt.Findings) > 0 {
		m.phase = phaseSecrets
	} else {
		m.phase = phaseGenerating
	}
	return m
}

func (m *model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.spin.Tick, m.loadBranches()}
	if m.pushEnabled() {
		m.fetching = true
		cmds = append(cmds, m.fetch())
	}
	if m.phase == phaseGenerating {
		cmds = append(cmds, m.startGenerate())
	}
	return tea.Batch(cmds...)
}

func (m *model) pushEnabled() bool { return !m.opt.NoPush && m.opt.Remote != "" }

func (m *model) loadBranches() tea.Cmd {
	remote := m.opt.Remote
	return func() tea.Msg { return branchesMsg(gitx.Branches(remote)) }
}

func (m *model) fetch() tea.Cmd {
	remote := m.opt.Remote
	return func() tea.Msg {
		_ = gitx.Fetch(remote)
		return branchesMsg(gitx.Branches(remote))
	}
}

func (m *model) sendable() []changes.File {
	var out []changes.File
	for _, f := range m.files {
		if f.Mode != changes.Excluded {
			out = append(out, f)
		}
	}
	return out
}

func (m *model) startGenerate() tea.Cmd {
	m.phase = phaseGenerating
	m.status = "preparing request …"
	m.errText = ""
	ctx, cancel := context.WithCancel(context.Background())
	if m.cancel != nil {
		m.cancel()
	}
	m.cancel = cancel
	ch := make(chan string, 16)
	m.progress = ch
	req := llm.Request{
		Files:  m.sendable(),
		Branch: m.opt.Branch,
		Recent: m.opt.Recent,
		Single: m.single,
		Hint:   m.hint,
	}
	client := m.opt.Client
	gen := func() tea.Msg {
		defer close(ch)
		res, err := client.Generate(ctx, req, func(s string) {
			select {
			case ch <- s:
			default:
			}
		})
		return genDoneMsg{res, err}
	}
	return tea.Batch(gen, waitProgress(ch), m.spin.Tick)
}

func waitProgress(ch chan string) tea.Cmd {
	return func() tea.Msg {
		s, ok := <-ch
		if !ok {
			return nil
		}
		return progressMsg(s)
	}
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.editor.SetWidth(min(msg.Width-6, 100))
		m.editor.SetHeight(min(12, max(4, msg.Height-12)))
		return m, nil
	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		return m, cmd
	case progressMsg:
		m.status = string(msg)
		return m, waitProgress(m.progress)
	case genDoneMsg:
		if msg.err != nil {
			if m.phase == phaseGenerating {
				m.phase = phaseError
				m.errText = msg.err.Error()
			}
			return m, nil
		}
		m.commits = msg.res.Commits
		m.notes = msg.res.Notes
		m.usedBy = msg.res.Model
		m.took = fmt.Sprintf("%.0fs", msg.res.Elapsed.Seconds())
		m.cursor = 0
		m.phase = phaseReview
		return m, nil
	case branchesMsg:
		m.branches = msg
		m.fetching = false
		m.clampBranchCursor()
		return m, nil
	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			return m.quit(false)
		}
		switch m.phase {
		case phaseSecrets:
			return m.updateSecrets(msg)
		case phaseGenerating:
			if msg.String() == "q" || msg.String() == "esc" {
				return m.quit(false)
			}
		case phaseError:
			switch msg.String() {
			case "r":
				return m, m.startGenerate()
			case "q", "esc", "enter":
				return m.quit(false)
			}
		case phaseReview:
			return m.updateReview(msg)
		case phaseEdit:
			return m.updateEdit(msg)
		case phaseHint:
			return m.updateHint(msg)
		case phaseBranch:
			return m.updateBranch(msg)
		case phaseNewBranch:
			return m.updateNewBranch(msg)
		}
	}
	return m, nil
}

func (m *model) quit(accepted bool) (tea.Model, tea.Cmd) {
	m.out.Accepted = accepted
	m.out.Files = m.files
	m.out.Commits = m.commits
	m.out.Model = m.usedBy
	if m.cancel != nil {
		m.cancel()
	}
	return m, tea.Quit
}

// ---------- secrets ----------

func (m *model) updateSecrets(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "x":
		changes.Exclude(m.files, m.opt.Findings)
		if len(m.sendable()) == 0 {
			m.phase = phaseError
			m.errText = "Nothing left to commit after excluding files with possible secrets."
			return m, nil
		}
		return m, m.startGenerate()
	case "r":
		changes.Redact(m.files)
		return m, m.startGenerate()
	case "q", "esc":
		return m.quit(false)
	}
	return m, nil
}

// ---------- review ----------

func (m *model) updateReview(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "j":
		if m.cursor < len(m.commits)-1 {
			m.cursor++
		}
	case "e":
		m.editor.SetValue(m.commits[m.cursor].Message)
		m.editor.Focus()
		for i := 0; i < m.editor.LineCount(); i++ {
			m.editor.CursorUp()
		}
		m.editor.CursorEnd() // end of the subject line
		m.phase = phaseEdit
		return m, textarea.Blink
	case "r":
		m.hint = ""
		return m, m.startGenerate()
	case "h":
		m.input.SetValue(m.hint)
		m.input.Focus()
		m.phase = phaseHint
		return m, textinput.Blink
	case "s":
		m.single = !m.single
		return m, m.startGenerate()
	case "m":
		// merge selected commit into the previous one
		if m.cursor > 0 {
			prev := &m.commits[m.cursor-1]
			prev.Files = append(prev.Files, m.commits[m.cursor].Files...)
			m.commits = append(m.commits[:m.cursor], m.commits[m.cursor+1:]...)
			m.cursor--
		}
	case "enter":
		if !m.pushEnabled() {
			m.out.TargetBranch = m.opt.Branch
			m.out.Push = false
			if m.opt.Branch == "" {
				m.errText = "HEAD is detached; switch to a branch first or run without --no-push"
				return m, nil
			}
			return m.quit(true)
		}
		m.phase = phaseBranch
		m.filter.SetValue("")
		m.filter.Focus()
		m.bCursor = m.defaultBranchCursor()
		return m, textinput.Blink
	case "q", "esc":
		return m.quit(false)
	}
	return m, nil
}

func (m *model) updateEdit(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "esc":
		m.phase = phaseReview
		return m, nil
	case "ctrl+s":
		v := strings.TrimSpace(m.editor.Value())
		if v != "" {
			m.commits[m.cursor].Message = v
		}
		m.phase = phaseReview
		return m, nil
	}
	var cmd tea.Cmd
	m.editor, cmd = m.editor.Update(k)
	return m, cmd
}

func (m *model) updateHint(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "esc":
		m.phase = phaseReview
		return m, nil
	case "enter":
		m.hint = strings.TrimSpace(m.input.Value())
		return m, m.startGenerate()
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(k)
	return m, cmd
}

// ---------- branch picker ----------

// item 0 is always "create new branch"; items 1.. are filtered branches.
func (m *model) filtered() []gitx.Branch {
	q := strings.ToLower(strings.TrimSpace(m.filter.Value()))
	if q == "" {
		return m.branches
	}
	var out []gitx.Branch
	for _, b := range m.branches {
		if strings.Contains(strings.ToLower(b.Name), q) {
			out = append(out, b)
		}
	}
	return out
}

func (m *model) defaultBranchCursor() int {
	for i, b := range m.filtered() {
		if b.Current {
			return i + 1
		}
	}
	if len(m.filtered()) > 0 {
		return 1
	}
	return 0
}

func (m *model) clampBranchCursor() {
	n := len(m.filtered())
	if m.bCursor > n {
		m.bCursor = n
	}
	if m.bCursor < 0 {
		m.bCursor = 0
	}
}

func (m *model) updateBranch(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	list := m.filtered()
	switch k.String() {
	case "up", "ctrl+p":
		if m.bCursor > 0 {
			m.bCursor--
		}
		return m, nil
	case "down", "ctrl+n", "tab":
		if m.bCursor < len(list) {
			m.bCursor++
		}
		return m, nil
	case "esc":
		m.phase = phaseReview
		m.filter.Blur()
		return m, nil
	case "enter":
		if m.bCursor == 0 {
			m.newBranch.SetValue(strings.TrimSpace(m.filter.Value()))
			m.newBranch.CursorEnd()
			m.newBranch.Focus()
			m.branchNote = ""
			m.phase = phaseNewBranch
			return m, textinput.Blink
		}
		b := list[m.bCursor-1]
		m.out.TargetBranch = b.Name
		m.out.CreateBranch = false
		m.out.Push = true
		return m.quit(true)
	}
	var cmd tea.Cmd
	before := m.filter.Value()
	m.filter, cmd = m.filter.Update(k)
	if m.filter.Value() != before {
		if len(m.filtered()) > 0 {
			m.bCursor = 1
		} else {
			m.bCursor = 0
		}
	}
	return m, cmd
}

func (m *model) updateNewBranch(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "esc":
		m.phase = phaseBranch
		return m, nil
	case "enter":
		name := strings.TrimSpace(m.newBranch.Value())
		if !gitx.ValidBranchName(name) {
			m.branchNote = "not a valid branch name"
			return m, nil
		}
		for _, b := range m.branches {
			if b.Name == name {
				m.branchNote = "that branch already exists; pick it from the list instead"
				return m, nil
			}
		}
		m.out.TargetBranch = name
		m.out.CreateBranch = true
		m.out.Push = true
		return m.quit(true)
	}
	var cmd tea.Cmd
	m.newBranch, cmd = m.newBranch.Update(k)
	m.branchNote = ""
	return m, cmd
}

// ---------- views ----------

func (m *model) header() string {
	title := sTitle.Render("gitsync")
	parts := []string{m.opt.RepoName}
	if m.opt.Branch != "" {
		parts = append(parts, "on "+sBlue.Render(m.opt.Branch))
	} else {
		parts = append(parts, sYellow.Render("detached HEAD"))
	}
	if m.opt.DryRun {
		parts = append(parts, sYellow.Render("DRY RUN"))
	}
	if m.opt.NoPush {
		parts = append(parts, sYellow.Render("no push"))
	}
	if m.usedBy != "" && m.phase != phaseGenerating {
		parts = append(parts, "model "+sAccent.Render(m.usedBy)+sDim.Render(" ("+m.took+")"))
	}
	return title + " " + sHeader.Render(strings.Join(parts, sDim.Render("  ·  ")))
}

func (m *model) View() string {
	var b strings.Builder
	b.WriteString(m.header())
	b.WriteString("\n\n")
	switch m.phase {
	case phaseSecrets:
		b.WriteString(m.viewSecrets())
	case phaseGenerating:
		n := len(m.sendable())
		fmt.Fprintf(&b, "%s Writing commit messages for %d file(s)…\n\n", m.spin.View(), n)
		b.WriteString(sDim.Render("  "+m.status) + "\n\n")
		b.WriteString(help("q", "cancel"))
	case phaseError:
		b.WriteString(sRed.Render("✗ Could not generate commit messages") + "\n\n")
		b.WriteString(lipgloss.NewStyle().Width(min(m.w-2, 110)).Render(m.errText) + "\n\n")
		b.WriteString(help("r", "retry", "q", "quit"))
	case phaseReview:
		b.WriteString(m.viewReview())
	case phaseEdit:
		b.WriteString(sBold.Render(fmt.Sprintf("Edit commit %d of %d", m.cursor+1, len(m.commits))) + "\n")
		b.WriteString(sDim.Render("First line is the subject; leave a blank line before the body.") + "\n\n")
		b.WriteString(m.editor.View() + "\n\n")
		b.WriteString(help("ctrl+s", "save", "esc", "discard"))
	case phaseHint:
		b.WriteString(sBold.Render("Regenerate with an extra instruction") + "\n\n")
		b.WriteString(m.input.View() + "\n\n")
		b.WriteString(help("enter", "regenerate", "esc", "back"))
	case phaseBranch:
		b.WriteString(m.viewBranches())
	case phaseNewBranch:
		b.WriteString(sBold.Render("Create a new branch") + "\n")
		from := m.opt.Branch
		if from == "" {
			from = "HEAD"
		}
		b.WriteString(sDim.Render("It starts from "+from+"; your changes move with you and are committed there.") + "\n\n")
		b.WriteString(m.newBranch.View() + "\n")
		if m.branchNote != "" {
			b.WriteString(sRed.Render("  "+m.branchNote) + "\n")
		}
		b.WriteString("\n" + help("enter", "create", "esc", "back"))
	}
	return b.String()
}

func (m *model) viewSecrets() string {
	var b strings.Builder
	b.WriteString(sYellow.Bold(true).Render("⚠  Possible secrets in the changes that would be sent to the model") + "\n\n")
	shown := 0
	for _, f := range m.opt.Findings {
		if shown == 12 {
			fmt.Fprintf(&b, sDim.Render("  … and %d more\n"), len(m.opt.Findings)-shown)
			break
		}
		fmt.Fprintf(&b, "  %s  %s\n     %s\n", sBold.Render(f.Path), sYellow.Render(f.Rule), sDim.Render(f.Preview))
		shown++
	}
	b.WriteString("\n")
	b.WriteString("  " + sKey.Render("x") + "  exclude those files (not sent, not committed)\n")
	b.WriteString("  " + sKey.Render("r") + "  redact the values in what is sent, keep the files in the commit\n")
	b.WriteString("  " + sKey.Render("q") + "  cancel\n")
	return b.String()
}

func (m *model) kindOf(path string) changes.File {
	for _, f := range m.files {
		if f.Path == path {
			return f
		}
	}
	return changes.File{Path: path}
}

func (m *model) renderCard(i int, c llm.Commit, width int) string {
	lines := strings.Split(c.Message, "\n")
	var b strings.Builder
	num := sDim.Render(fmt.Sprintf("%d/%d ", i+1, len(m.commits)))
	b.WriteString(num + sSubject.Render(lines[0]))
	if n := len([]rune(lines[0])); n > 72 {
		b.WriteString(sYellow.Render(fmt.Sprintf("  (%d chars)", n)))
	}
	for _, l := range lines[1:] {
		b.WriteString("\n" + l)
	}
	b.WriteString("\n")
	var fs []string
	for j, p := range c.Files {
		if j == 8 {
			fs = append(fs, sDim.Render(fmt.Sprintf("+%d more", len(c.Files)-8)))
			break
		}
		f := m.kindOf(p)
		mark := sYellow.Render("M")
		switch f.Kind {
		case changes.Added:
			mark = sGreen.Render("A")
		case changes.Deleted:
			mark = sRed.Render("D")
		case changes.Renamed:
			mark = sBlue.Render("R")
		}
		fs = append(fs, mark+" "+sDim.Render(p))
	}
	b.WriteString("\n" + strings.Join(fs, "\n"))
	st := sCard
	if i == m.cursor {
		st = sCardActive
	}
	return st.Width(width).Render(b.String())
}

func (m *model) viewReview() string {
	var b strings.Builder
	total, excluded := 0, []string{}
	for _, f := range m.files {
		if f.Mode == changes.Excluded {
			excluded = append(excluded, f.Path)
		} else {
			total++
		}
	}
	fmt.Fprintf(&b, "%s %d file(s) in %d commit(s)\n", sGreen.Render("✓"), total, len(m.commits))
	if len(excluded) > 0 {
		b.WriteString(sYellow.Render(fmt.Sprintf("  skipped (not sent, not committed): %s", strings.Join(excluded, ", "))) + "\n")
	}
	for _, n := range m.notes {
		b.WriteString(sDim.Render("  note: "+n) + "\n")
	}
	if m.errText != "" {
		b.WriteString(sRed.Render("  "+m.errText) + "\n")
	}
	b.WriteString("\n")

	width := min(m.w-4, 100)
	cards := make([]string, len(m.commits))
	for i, c := range m.commits {
		cards[i] = m.renderCard(i, c, width)
	}
	// scroll so the selected card is visible
	avail := m.h - lipgloss.Height(b.String()) - 5
	start := 0
	for {
		used := 0
		for i := start; i <= m.cursor; i++ {
			used += lipgloss.Height(cards[i])
		}
		if used <= avail || start >= m.cursor {
			break
		}
		start++
	}
	used := 0
	if start > 0 {
		b.WriteString(sDim.Render(fmt.Sprintf("  ↑ %d more", start)) + "\n")
	}
	end := start
	for i := start; i < len(cards); i++ {
		h := lipgloss.Height(cards[i])
		if used+h > avail && i > m.cursor {
			break
		}
		b.WriteString(cards[i] + "\n")
		used += h
		end = i + 1
	}
	if end < len(cards) {
		b.WriteString(sDim.Render(fmt.Sprintf("  ↓ %d more", len(cards)-end)) + "\n")
	}

	next := "choose branch"
	if !m.pushEnabled() {
		next = "commit"
		if m.opt.DryRun {
			next = "show plan"
		}
	}
	single := "single commit"
	if m.single {
		single = "let it split"
	}
	b.WriteString("\n" + help("↑/↓", "select", "e", "edit", "m", "merge into previous", "r", "regenerate", "h", "regenerate w/ hint") + "\n")
	b.WriteString(help("s", single, "enter", next, "q", "cancel"))
	if m.opt.Remote == "" && !m.opt.NoPush {
		b.WriteString("\n" + sYellow.Render("no git remote configured: commits will be made but not pushed"))
	}
	return b.String()
}

func (m *model) viewBranches() string {
	var b strings.Builder
	b.WriteString(sBold.Render("Where should these commits go?") + "  ")
	if m.fetching {
		b.WriteString(m.spin.View() + sDim.Render(" fetching "+m.opt.Remote+" …"))
	}
	b.WriteString("\n\n" + m.filter.View() + "\n\n")

	list := m.filtered()
	rows := []string{}
	cursorLine := func(i int) string {
		if i == m.bCursor {
			return sAccent.Render("▸ ")
		}
		return "  "
	}
	newLabel := "+ create new branch"
	if q := strings.TrimSpace(m.filter.Value()); q != "" {
		newLabel += " " + sBold.Render(q)
	}
	if m.bCursor == 0 {
		rows = append(rows, cursorLine(0)+sAccent.Render(newLabel))
	} else {
		rows = append(rows, cursorLine(0)+sGreen.Render(newLabel))
	}
	for i, br := range list {
		name := br.Name
		if i+1 == m.bCursor {
			name = sAccent.Render(name)
		} else if br.Current {
			name = sBold.Render(name)
		}
		var tags []string
		if br.Current {
			tags = append(tags, sBlue.Render("current"))
		}
		switch {
		case br.Local && br.Remote:
			tags = append(tags, "local+remote")
		case br.Local:
			tags = append(tags, "local only")
		case br.Remote:
			tags = append(tags, "remote only")
		}
		if br.Updated != "" {
			tags = append(tags, br.Updated)
		}
		rows = append(rows, cursorLine(i+1)+name+"  "+sTag.Render(strings.Join(tags, " · ")))
	}
	// scroll window
	avail := max(5, m.h-14)
	start := 0
	if m.bCursor >= avail {
		start = m.bCursor - avail + 1
	}
	end := min(len(rows), start+avail)
	if start > 0 {
		b.WriteString(sDim.Render(fmt.Sprintf("  ↑ %d more", start)) + "\n")
	}
	b.WriteString(strings.Join(rows[start:end], "\n") + "\n")
	if end < len(rows) {
		b.WriteString(sDim.Render(fmt.Sprintf("  ↓ %d more", len(rows)-end)) + "\n")
	}

	// explain what will happen
	b.WriteString("\n")
	if m.bCursor == 0 {
		b.WriteString(sDim.Render("Creates a new branch from where you are, commits there and pushes it to "+m.opt.Remote+".") + "\n")
	} else if m.bCursor-1 < len(list) {
		t := list[m.bCursor-1]
		if t.Current {
			b.WriteString(sDim.Render(fmt.Sprintf("Commits on %s and pushes to %s/%s.", t.Name, m.opt.Remote, t.Name)) + "\n")
		} else {
			b.WriteString(sYellow.Render(fmt.Sprintf("Switches to %s (your changes come along), commits there and pushes to %s/%s.", t.Name, m.opt.Remote, t.Name)) + "\n")
		}
	}
	if m.opt.DryRun {
		b.WriteString(sYellow.Render("Dry run: nothing will actually be changed.") + "\n")
	}
	b.WriteString("\n" + help("↑/↓", "move", "type", "filter", "enter", "select", "esc", "back to commits"))
	return b.String()
}

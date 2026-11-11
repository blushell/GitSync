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
	fl.Placeholder = "filter branches…"
	fl.Prompt = "› "
	fl.PromptStyle = sAccent
	fl.PlaceholderStyle = sDim

	nb := textinput.New()
	nb.Placeholder = "feature/my-branch"
	nb.Prompt = "› "
	nb.PromptStyle = sAccent
	nb.PlaceholderStyle = sDim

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
		if m.opt.Branch == "" { // detached HEAD: must choose a branch
			return m.openBranchPicker()
		}
		// quick path: commit on the current branch and push it
		m.out.TargetBranch = m.opt.Branch
		m.out.CreateBranch = false
		m.out.Push = true
		return m.quit(true)
	case "b":
		if m.pushEnabled() {
			return m.openBranchPicker()
		}
	case "q", "esc":
		return m.quit(false)
	}
	return m, nil
}

func (m *model) openBranchPicker() (tea.Model, tea.Cmd) {
	m.phase = phaseBranch
	m.filter.SetValue("")
	m.filter.Focus()
	m.bCursor = m.defaultBranchCursor()
	return m, textinput.Blink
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

// Rows are the filtered branches followed by one "new branch" row (index len(list)).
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
			return i
		}
	}
	return 0
}

func (m *model) clampBranchCursor() {
	n := len(m.filtered()) // the "new branch" row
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
	case "up", "ctrl+p", "shift+tab":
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
		if m.bCursor >= len(list) {
			m.newBranch.SetValue(strings.TrimSpace(m.filter.Value()))
			m.newBranch.CursorEnd()
			m.newBranch.Focus()
			m.branchNote = ""
			m.phase = phaseNewBranch
			return m, textinput.Blink
		}
		b := list[m.bCursor]
		m.out.TargetBranch = b.Name
		m.out.CreateBranch = false
		m.out.Push = true
		return m.quit(true)
	}
	var cmd tea.Cmd
	before := m.filter.Value()
	m.filter, cmd = m.filter.Update(k)
	if m.filter.Value() != before {
		m.bCursor = 0 // first match, or the "new branch" row when nothing matches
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
		from := m.opt.Branch
		if from == "" {
			from = "HEAD"
		}
		var card strings.Builder
		card.WriteString(sBold.Render("New branch") + "\n\n")
		card.WriteString(m.newBranch.View() + "\n")
		if m.branchNote != "" {
			card.WriteString(sRed.Render(m.branchNote))
		} else {
			card.WriteString(sDim.Render("starts from " + from + "; your changes come along"))
		}
		b.WriteString(sCardActive.Width(min(m.w-2, 84)).Render(card.String()) + "\n")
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

	next := "commit & push"
	if m.opt.Branch != "" {
		next += " to " + m.opt.Branch
	}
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
	if m.pushEnabled() {
		b.WriteString(help("s", single, "b", "other branch", "q", "cancel") + "\n")
	} else {
		b.WriteString(help("s", single, "q", "cancel") + "\n")
	}
	b.WriteString(sKey.Render("enter") + " " + sAccent.Render(next))
	if m.opt.Remote == "" && !m.opt.NoPush {
		b.WriteString("\n" + sYellow.Render("no git remote configured: commits will be made but not pushed"))
	}
	return b.String()
}

func (m *model) viewBranches() string {
	list := m.filtered()
	width := min(m.w-2, 84)
	inner := width - 2 // lipgloss Width includes the 1-cell padding on each side

	// column width from ALL branches so columns don't jump while filtering
	nameW := 16
	for _, br := range m.branches {
		nameW = max(nameW, len([]rune(br.Name)))
	}
	nameW = min(nameW, inner-30)

	// Each row is built twice: styled (normal) and plain (selected, so the
	// highlight background is not broken up by inner colors).
	type cell struct{ plain, styled string }
	var rows []string
	row := func(selected bool, marker, name, meta, when cell) string {
		if meta.plain != "" {
			name.plain = truncate(name.plain, nameW)
		}
		pad := strings.Repeat(" ", max(1, nameW+2-len([]rune(name.plain))))
		used := 2 + len([]rune(name.plain)) + len(pad) + lipgloss.Width(meta.plain) + lipgloss.Width(when.plain)
		gap := strings.Repeat(" ", max(2, inner-used))
		if selected {
			line := marker.plain + " " + name.plain + pad + meta.plain + gap + when.plain
			return sRowActive.Width(inner).Render(line)
		}
		styledName := name.styled
		if styledName == "" {
			styledName = name.plain
		}
		return marker.styled + " " + styledName + pad + meta.styled + gap + when.styled
	}
	for i, br := range list {
		sel := i == m.bCursor
		marker := cell{" ", " "}
		if br.Current {
			marker = cell{"●", sGreen.Render("●")}
		}
		if sel {
			marker = cell{"❯", ""}
		}
		var meta cell
		switch {
		case br.Current && br.Remote:
			meta = cell{"current · on " + m.opt.Remote, sBlue.Render("current") + sDim.Render(" · on "+m.opt.Remote)}
		case br.Current:
			meta = cell{"current · not pushed yet", sBlue.Render("current") + sDim.Render(" · not pushed yet")}
		case br.Local && br.Remote:
			meta = cell{"local · on " + m.opt.Remote, sDim.Render("local · on " + m.opt.Remote)}
		case br.Local:
			meta = cell{"local only", sDim.Render("local only")}
		default:
			meta = cell{m.opt.Remote + " only", sDim.Render(m.opt.Remote + " only")}
		}
		name := cell{plain: br.Name}
		if br.Current {
			name.styled = sBold.Render(truncate(br.Name, nameW))
		}
		rows = append(rows, row(sel, marker, name, meta, cell{br.Updated, sDim.Render(br.Updated)}))
	}
	newName := "new branch…"
	if q := strings.TrimSpace(m.filter.Value()); q != "" {
		newName = "new branch \"" + q + "\""
	}
	selNew := m.bCursor >= len(list)
	rows = append(rows, row(selNew, cell{"+", sGreen.Render("+")},
		cell{plain: newName, styled: sGreen.Render(newName)}, cell{}, cell{}))

	// scroll
	avail := max(4, m.h-14)
	start := 0
	if m.bCursor >= avail {
		start = m.bCursor - avail + 1
	}
	end := min(len(rows), start+avail)

	var body strings.Builder
	title := sBold.Render("Push to branch")
	if m.fetching {
		title += "  " + m.spin.View() + sDim.Render("refreshing "+m.opt.Remote)
	}
	body.WriteString(title + "\n\n")
	body.WriteString(m.filter.View() + "\n")
	body.WriteString(sDim.Render(strings.Repeat("─", inner)) + "\n")
	if start > 0 {
		body.WriteString(sDim.Render(fmt.Sprintf("  ↑ %d more", start)) + "\n")
	}
	body.WriteString(strings.Join(rows[start:end], "\n"))
	if end < len(rows) {
		body.WriteString("\n" + sDim.Render(fmt.Sprintf("  ↓ %d more", len(rows)-end)))
	}

	var b strings.Builder
	b.WriteString(sCardActive.Width(width).Render(body.String()) + "\n")

	// what will happen
	what := fmt.Sprintf("%d commit", len(m.commits))
	if len(m.commits) != 1 {
		what += "s"
	}
	dot := sDim.Render(" · ")
	switch {
	case selNew:
		name := strings.TrimSpace(m.filter.Value())
		if name == "" {
			name = "…"
		}
		b.WriteString(" " + sGreen.Render("→ new branch ") + sBold.Render(name) + dot + what + dot + "push to " + sBold.Render(m.opt.Remote+"/"+name) + "\n")
	case m.bCursor < len(list):
		t := list[m.bCursor]
		dest := "push to " + sBold.Render(m.opt.Remote+"/"+t.Name)
		if t.Current {
			b.WriteString(" " + sGreen.Render("→ ") + what + " on " + sBold.Render(t.Name) + dot + dest + "\n")
		} else {
			b.WriteString(" " + sYellow.Render("→ switch to ") + sBold.Render(t.Name) + dot + what + dot + dest + "\n")
		}
	}
	if m.opt.DryRun {
		b.WriteString(" " + sYellow.Render("dry run: nothing will actually change") + "\n")
	}
	b.WriteString("\n" + help("↑/↓", "move", "type", "filter", "enter", "select", "esc", "back"))
	return b.String()
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n || n < 2 {
		return s
	}
	return string(r[:n-1]) + "…"
}

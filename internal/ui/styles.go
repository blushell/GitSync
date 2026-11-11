package ui

import "github.com/charmbracelet/lipgloss"

var (
	cAccent = lipgloss.AdaptiveColor{Light: "#6A3FE0", Dark: "#A78BFA"}
	cGreen  = lipgloss.AdaptiveColor{Light: "#1A7F37", Dark: "#4ADE80"}
	cYellow = lipgloss.AdaptiveColor{Light: "#9A6700", Dark: "#FACC15"}
	cRed    = lipgloss.AdaptiveColor{Light: "#CF222E", Dark: "#F87171"}
	cDim    = lipgloss.AdaptiveColor{Light: "#6E7781", Dark: "#7D8590"}
	cBlue   = lipgloss.AdaptiveColor{Light: "#0969DA", Dark: "#60A5FA"}

	sTitle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#FFFFFF")).Background(cAccent).Padding(0, 1)
	sHeader  = lipgloss.NewStyle().Foreground(cDim)
	sBold    = lipgloss.NewStyle().Bold(true)
	sAccent  = lipgloss.NewStyle().Foreground(cAccent).Bold(true)
	sDim     = lipgloss.NewStyle().Foreground(cDim)
	sGreen   = lipgloss.NewStyle().Foreground(cGreen)
	sYellow  = lipgloss.NewStyle().Foreground(cYellow)
	sRed     = lipgloss.NewStyle().Foreground(cRed)
	sBlue    = lipgloss.NewStyle().Foreground(cBlue)
	sSubject = lipgloss.NewStyle().Bold(true)
	sKey     = lipgloss.NewStyle().Foreground(cAccent).Bold(true)
	sHelp    = lipgloss.NewStyle().Foreground(cDim)

	sCard = lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(cDim).
		Padding(0, 1)
	sCardActive = sCard.BorderForeground(cAccent)

	sTag = lipgloss.NewStyle().Foreground(cDim)

	sRowActive = lipgloss.NewStyle().Background(lipgloss.AdaptiveColor{Light: "#EDE7FF", Dark: "#2A2440"})
)

// help renders "key desc · key desc".
func help(pairs ...string) string {
	out := ""
	for i := 0; i+1 < len(pairs); i += 2 {
		if out != "" {
			out += sHelp.Render("  ·  ")
		}
		out += sKey.Render(pairs[i]) + " " + sHelp.Render(pairs[i+1])
	}
	return out
}

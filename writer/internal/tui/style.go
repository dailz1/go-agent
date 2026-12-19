package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

var (
	iris        = lipgloss.Color("105")
	teal        = lipgloss.Color("37")
	slate       = lipgloss.Color("243")
	paper       = lipgloss.Color("255")
	ink         = lipgloss.Color("235")
	chrome      = lipgloss.Color("237")
	accent      = lipgloss.NewStyle().Foreground(iris).Bold(true)
	speaker     = lipgloss.NewStyle().Bold(true)
	artifact    = lipgloss.NewStyle().Foreground(teal).Bold(true)
	muted       = lipgloss.NewStyle().Foreground(slate)
	danger      = lipgloss.NewStyle().Foreground(lipgloss.Color("167")).Bold(true)
	titleBar    = lipgloss.NewStyle().Foreground(paper).Background(ink).Bold(true)
	keyBar      = lipgloss.NewStyle().Foreground(paper).Background(chrome)
	selectedRow = lipgloss.NewStyle().Foreground(paper).Background(chrome).Bold(true)
)

const readingWidth = 80

func bar(style lipgloss.Style, text string, width int) string {
	text = ansi.Truncate(text, width, "…")
	return style.Render(text + strings.Repeat(" ", width-ansi.StringWidth(text)))
}

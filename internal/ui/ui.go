package ui

import (
	"fmt"
	"os"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/lipgloss/table"
)

// Colors
var (
	Amber     = lipgloss.Color("#F59E0B")
	Blue      = lipgloss.Color("#3B82F6")
	Gray      = lipgloss.Color("#6B7280")
	Green     = lipgloss.Color("#10B981")
	LightGray = lipgloss.Color("241")
	Red       = lipgloss.Color("#f87171")
	Purple    = lipgloss.Color("#8B5CF6")
)

// Styles
var (
	s          = lipgloss.NewStyle()
	titleStyle = s.Bold(true)
)

const (
	bulletSymbol  = "●"
	debugSymbol   = "◆"
	warningSymbol = "⚠"
	errorSymbol   = "✖"
)

func infoPrefix() string {
	return s.Foreground(Blue).Render(bulletSymbol)
}

func successPrefix() string {
	return s.Foreground(Green).Render(bulletSymbol)
}

func debugPrefix() string {
	return s.Foreground(Purple).Render(debugSymbol)
}

func warningPrefix() string {
	return s.Foreground(Amber).Render(warningSymbol)
}

func errorPrefix() string {
	return s.Foreground(Red).Render(errorSymbol)
}

func Basic(format string, a ...any) {
	printStyledLines(os.Stdout, "", s, format, a...)
}

func Info(format string, a ...any) {
	printStyledLines(os.Stdout, infoPrefix(), s, format, a...)
}

func Success(format string, a ...any) {
	printStyledLines(os.Stdout, successPrefix(), s.Bold(true), format, a...)
}

func Debug(format string, a ...any) {
	printStyledLines(os.Stdout, debugPrefix(), s, format, a...)
}

func Warn(format string, a ...any) {
	printStyledLines(os.Stderr, warningPrefix(), s, format, a...)
}

func Error(format string, a ...any) {
	printStyledLines(os.Stderr, errorPrefix(), s, format, a...)
}

var lineStyle = lipgloss.NewStyle().
	TabWidth(5)

func Section(title string, textLines []string) {
	fmt.Println(titleStyle.BorderStyle(lipgloss.NormalBorder()).BorderBottom(true).Render(title))
	for _, line := range textLines {
		fmt.Println(lineStyle.Render(line))
	}
}

func Table(headers []string, rows [][]string) {
	cellStyle := lipgloss.NewStyle().Padding(0, 1)

	t := table.New().
		Border(lipgloss.NormalBorder()).
		BorderStyle(lipgloss.NewStyle().Foreground(Gray)).
		StyleFunc(func(row, col int) lipgloss.Style {
			switch {
			case row == table.HeaderRow:
				return titleStyle.Align(lipgloss.Center)
			case row%2 == 0:
				return cellStyle.Foreground(LightGray)
			default:
				return cellStyle.Foreground(Gray)
			}
		}).
		Headers(headers...).
		Rows(rows...)
	fmt.Println(t)
}

func printStyledLines(output *os.File, prefix string, style lipgloss.Style, format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	lines := strings.SplitSeq(msg, "\n")
	for line := range lines {
		if line != "" {
			prefixedLine := fmt.Sprintf("%s %s", prefix, style.Render(line))
			fmt.Fprintln(output, prefixedLine)
		}
	}
}

func stylePrefix(prefix string) string {
	if prefix == "" {
		return ""
	}

	return lipgloss.NewStyle().Bold(true).Render(prefix)
}

type PrefixedUI struct {
	Prefix string
}

func (p *PrefixedUI) call(fn func(string, ...any), format string, a ...any) {
	if p.Prefix != "" {
		format = "%s " + format
		a = append([]any{stylePrefix(p.Prefix)}, a...)
	}
	fn(format, a...)
}

func (p *PrefixedUI) Info(format string, a ...any) {
	p.call(Info, format, a...)
}

func (p *PrefixedUI) Warn(format string, a ...any) {
	p.call(Warn, format, a...)
}

func (p *PrefixedUI) Error(format string, a ...any) {
	p.call(Error, format, a...)
}

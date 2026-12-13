package main

import (
	"regexp"
	"strings"

	"charm.land/glamour/v2"
	"charm.land/glamour/v2/styles"
	"github.com/charmbracelet/x/ansi"
)

var terminalSGR = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

func renderReplyMarkdown(text string, width int) string {
	// Glamour's nested blocks need a few columns for indentation and padding.
	if width >= 12 {
		style := styles.DarkStyleConfig
		style.Document.Margin = new(uint)
		style.Document.BlockPrefix, style.Document.BlockSuffix = "", ""
		style.Document.Color = nil // use the terminal's default foreground for prose
		renderer, err := glamour.NewTermRenderer(glamour.WithStyles(style), glamour.WithWordWrap(width))
		if err == nil {
			if rendered, err := renderer.Render(text); err == nil {
				rendered = wrapMarkdownOutput(markdownTerminalText(rendered), width)
				if strings.TrimSpace(ansi.Strip(rendered)) != "" {
					return rendered
				}
			}
		}
	}
	return ansi.Wrap(text, width, "")
}

// Rendering may decode Markdown entities into control characters. Keep color
// and emphasis sequences, but do not pass through other terminal commands.
func markdownTerminalText(rendered string) string {
	var out strings.Builder
	start := 0
	for _, loc := range terminalSGR.FindAllStringIndex(rendered, -1) {
		out.WriteString(terminalText(rendered[start:loc[0]]))
		out.WriteString(rendered[loc[0]:loc[1]])
		start = loc[1]
	}
	out.WriteString(terminalText(rendered[start:]))
	return out.String()
}

func wrapMarkdownOutput(rendered string, width int) string {
	lines := strings.Split(rendered, "\n")
	for len(lines) > 0 && strings.TrimSpace(ansi.Strip(lines[len(lines)-1])) == "" {
		lines = lines[:len(lines)-1]
	}
	for i, line := range lines {
		if ansi.StringWidth(line) > width {
			lines[i] = ansi.Hardwrap(line, width, true)
		}
	}
	return strings.Join(lines, "\n")
}

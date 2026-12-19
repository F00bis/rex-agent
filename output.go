package main

import (
	"fmt"
	"io"
	"os"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	rexColor  = "\x1b[38;2;230;25;25m"
	userColor = "\x1b[38;2;0;216;200m"
)

func isTerminal(file *os.File) bool {
	_, err := unix.IoctlGetTermios(int(file.Fd()), unix.TCGETS)
	return err == nil
}

func useColor(terminalOutput bool) bool {
	return canRewriteProgress(terminalOutput) && os.Getenv("NO_COLOR") == ""
}

func canRewriteProgress(terminalOutput bool) bool {
	return terminalOutput && os.Getenv("TERM") != "dumb"
}

func colorLabel(label, color string, enabled bool) string {
	if !enabled {
		return label
	}
	return color + label + "\x1b[39m"
}

func renderTurn(out io.Writer, events <-chan turnEvent, rexLabel string, rewrite bool) error {
	ticker := time.NewTicker(16 * time.Millisecond)
	defer ticker.Stop()
	prefix := rexLabel + ": "
	progressWidth := 79 - len("rex: ")
	if file, ok := out.(*os.File); ok {
		if size, err := unix.IoctlGetWinsize(int(file.Fd()), unix.TIOCGWINSZ); err == nil && size.Col > 0 {
			// Leave the last column empty so the active line never wraps.
			progressWidth = int(size.Col) - 1 - len("rex: ")
		}
	}

	var pending []rune
	lineOpen := false
	responseOpen := false
	writePending := func(n int) {
		if n == 0 {
			return
		}
		if !responseOpen {
			fmt.Fprint(out, prefix)
			responseOpen = true
		}
		fmt.Fprint(out, string(pending[:n]))
		lineOpen = pending[n-1] != '\n'
		pending = pending[n:]
	}
	finishText := func() {
		writePending(len(pending))
		if lineOpen {
			fmt.Fprintln(out)
			lineOpen = false
		}
		responseOpen = false
	}

	// An active tool line stays open so a consecutive matching call can redraw it.
	var activeTool string
	count := 0
	finishProgress := func() {
		if count > 0 {
			fmt.Fprintln(out)
			count = 0
		}
	}
	showProgress := func(event turnEvent) {
		if rewrite && event.kind == turnToolStarted {
			if count > 0 && activeTool == event.tool {
				fmt.Fprint(out, "\r\x1b[2K")
				count++
			} else {
				finishProgress()
				activeTool, count = event.tool, 1
			}
			suffix := ""
			if count > 1 {
				suffix = fmt.Sprintf(" ×%d", count)
			}
			fmt.Fprintf(out, "%s%s", prefix, event.toolStatus(suffix, progressWidth))
			return
		}
		finishProgress()
		switch event.kind {
		case turnToolHandoff:
		case turnToolStarted:
			fmt.Fprintf(out, "%s%s\n", prefix, event.toolStatus(event.positionSuffix(), progressWidth))
		default:
			fmt.Fprintf(out, "%s%s\n", prefix, clipProgress(event.status(), progressWidth))
		}
	}

	var turnErr error
	for {
		select {
		case event, ok := <-events:
			if !ok {
				finishText()
				finishProgress()
				return turnErr
			}
			switch event.kind {
			case turnUserMessage, turnSummary, turnCompleted:
				continue
			case turnFailed:
				turnErr = event.err
				continue
			case turnText:
				if event.text == "" {
					continue
				}
				finishProgress()
				pending = append(pending, []rune(event.text)...)
				continue
			}
			finishText()
			showProgress(event)
		case <-ticker.C:
			writePending(min(2, len(pending)))
		}
	}
}

func (event turnEvent) status() string {
	switch event.kind {
	case turnModelWait:
		return "Waiting for model…"
	case turnToolHandoff:
		return "Reviewing tool results…"
	case turnToolStarted:
		action, _ := toolLabels(event.tool)
		if event.detail != "" {
			action += " " + event.detail
		}
		return action + "…" + event.positionSuffix()
	}

	_, name := toolLabels(event.tool)
	return name + " failed: " + event.reason + event.positionSuffix()
}

func (event turnEvent) positionSuffix() string {
	return fmt.Sprintf(" (%d/%d)", event.position, event.total)
}

func (event turnEvent) toolStatus(suffix string, width int) string {
	action, _ := toolLabels(event.tool)
	tail := "…" + suffix
	room := width - utf8.RuneCountInString(action+tail) - 1
	if event.detail != "" && room >= 6 {
		return action + " " + clipProgress(event.detail, room) + tail
	}
	return clipProgress(action+tail, width)
}

func clipProgress(text string, width int) string {
	if width <= 0 {
		return ""
	}
	if utf8.RuneCountInString(text) <= width {
		return text
	}
	return string([]rune(text)[:width-1]) + "…"
}

func toolLabels(tool string) (action, name string) {
	switch tool {
	case "glob":
		return "Finding files", "File lookup"
	case "grep":
		return "Searching file contents", "Search"
	case "read":
		return "Reading file", "Read"
	case "apply_patch":
		return "Applying patch", "Patch"
	default:
		return "Running tool", "Tool call"
	}
}

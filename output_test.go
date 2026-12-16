package main

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTerminalOutputModes(t *testing.T) {
	for _, tt := range []struct {
		name, term, noColor              string
		terminal, wantColor, wantRewrite bool
	}{
		{name: "terminal", term: "xterm-256color", terminal: true, wantColor: true, wantRewrite: true},
		{name: "redirected", term: "xterm-256color"},
		{name: "dumb terminal", term: "dumb", terminal: true},
		{name: "NO_COLOR", term: "xterm-256color", noColor: "1", terminal: true, wantRewrite: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TERM", tt.term)
			t.Setenv("NO_COLOR", tt.noColor)
			if got := useColor(tt.terminal); got != tt.wantColor {
				t.Errorf("useColor(%t) = %t, want %t", tt.terminal, got, tt.wantColor)
			}
			if got := canRewriteProgress(tt.terminal); got != tt.wantRewrite {
				t.Errorf("canRewriteProgress(%t) = %t, want %t", tt.terminal, got, tt.wantRewrite)
			}
		})
	}
}

func TestRenderTurnColorsOnlyNames(t *testing.T) {
	events := make(chan turnEvent, 2)
	events <- turnEvent{kind: turnModelWait}
	events <- turnEvent{kind: turnText, text: "Hi!\n"}
	close(events)

	var output strings.Builder
	fmt.Fprintf(&output, "%s: \n", colorLabel("You", userColor, true))
	renderTurn(&output, events, colorLabel("rex", rexColor, true), true)

	want := "\x1b[38;2;0;216;200mYou\x1b[39m: \n" +
		"\x1b[38;2;230;25;25mrex\x1b[39m: Waiting for model…\n" +
		"\x1b[38;2;230;25;25mrex\x1b[39m: Hi!\n"
	if got := output.String(); got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestRenderTurnGroupsConsecutiveTools(t *testing.T) {
	sequence := []turnEvent{
		{kind: turnModelWait},
		{kind: turnText, text: "I’ll "},
		{kind: turnSummary, summary: thinkingSummary{text: "TUI-only summary"}},
		{kind: turnText, text: "look."},
		{kind: turnToolStarted, tool: "grep", position: 1, total: 6},
		{kind: turnText}, // Empty deltas do not end a group or print a label.
		{kind: turnToolStarted, tool: "grep", detail: `"second"`, position: 2, total: 6},
		{kind: turnToolStarted, tool: "grep", detail: `"third"`, position: 3, total: 6},
		{kind: turnToolFailed, tool: "grep", position: 3, total: 6, reason: "tool returned an error"},
		{kind: turnToolStarted, tool: "grep", position: 4, total: 6},
		{kind: turnToolStarted, tool: "read", position: 5, total: 6},
		{kind: turnToolStarted, tool: "grep", position: 6, total: 6},
		{kind: turnToolHandoff},
		{kind: turnToolStarted, tool: "grep", position: 1, total: 1},
		{kind: turnToolHandoff},
		{kind: turnText, text: "All "},
		{kind: turnText, text: "done.\n"},
	}
	const search = "rex: Searching file contents…"
	const second = "rex: Searching file contents \"second\"…"
	const third = "rex: Searching file contents \"third\"…"
	for _, tt := range []struct {
		name    string
		rewrite bool
		want    string
	}{
		{
			name:    "terminal",
			rewrite: true,
			want: "rex: Waiting for model…\nrex: I’ll look.\n" +
				search + "\r\x1b[2K" + second + " ×2\r\x1b[2K" + third + " ×3\n" +
				"rex: Search failed: tool returned an error (3/6)\n" +
				search + "\nrex: Reading file…\n" + search + "\n" + search + "\nrex: All done.\n",
		},
		{
			name: "plain output",
			want: "rex: Waiting for model…\nrex: I’ll look.\n" +
				search + " (1/6)\n" + second + " (2/6)\n" + third + " (3/6)\n" +
				"rex: Search failed: tool returned an error (3/6)\n" +
				search + " (4/6)\nrex: Reading file… (5/6)\n" + search + " (6/6)\n" +
				search + " (1/1)\nrex: All done.\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			events := make(chan turnEvent, len(sequence))
			for _, event := range sequence {
				events <- event
			}
			close(events)
			var output strings.Builder
			renderTurn(&output, events, "rex", tt.rewrite)
			if got := output.String(); got != tt.want {
				t.Errorf("output = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestToolProgressDetail(t *testing.T) {
	for _, tt := range []struct{ tool, args, want string }{
		{"glob", `{"pattern":"**/*.go","path":"src"}`, `"**/*.go" in "src"`},
		{"grep", `{"pattern":"one\ntwo\u001b[2K","path":"."}`, `"one\ntwo\x1b[2K"`},
		{"read", `{"path":"agent.go","start_line":40,"line_count":10}`, `"agent.go":40`},
		{"read", `{"path":"` + strings.Repeat("a", 100) + `"}`, `"` + strings.Repeat("a", 31) + `..."`},
		{"read", `{"path":17}`, ""},
		{"apply_patch", `{"patchText":"*** Begin Patch\n*** Add File: hello.go\n+body\n*** End Patch"}`, `starting with "hello.go"`},
		{"other", `{"path":"irrelevant"}`, ""},
	} {
		if got := toolProgressDetail(tt.tool, []byte(tt.args)); got != tt.want {
			t.Errorf("toolProgressDetail(%q, %s) = %q, want %q", tt.tool, tt.args, got, tt.want)
		}
	}
}

func TestToolProgressFitsNarrowLineWithoutLosingCount(t *testing.T) {
	event := turnEvent{tool: "grep", detail: `"long pattern" in "directory"`}
	const width = 36
	got := event.toolStatus(" ×3", width)
	if utf8.RuneCountInString(got) > width || !strings.Contains(got, `"long`) || !strings.HasSuffix(got, " ×3") {
		t.Errorf("narrow progress line = %q, want a short preview and count within %d columns", got, width)
	}
}

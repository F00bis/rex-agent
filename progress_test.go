package main

import (
	"encoding/json"
	"testing"
)

func TestToolProgressLabel(t *testing.T) {
	for _, tt := range []struct {
		name   string
		tool   string
		args   string
		reason string
		want   toolProgress
	}{
		{
			name: "glob omits workspace root", tool: "glob", args: `{"pattern":"**/*.go","path":"."}`,
			want: toolProgress{text: `Finding files "**/*.go"… (2/3)`},
		},
		{
			name: "grep describes pattern and directory", tool: "grep", args: `{"pattern":"RunTurn","path":"src"}`,
			want: toolProgress{text: `Searching file contents "RunTurn" in "src"… (2/3)`},
		},
		{
			name: "read includes starting line", tool: "read", args: `{"path":"agent.go","start_line":42}`,
			want: toolProgress{text: `Reading file "agent.go":42… (2/3)`},
		},
		{
			name: "read omits unspecified line", tool: "read", args: `{"path":"agent.go"}`,
			want: toolProgress{text: `Reading file "agent.go"… (2/3)`},
		},
		{
			name: "patch previews only first target", tool: "apply_patch",
			args: `{"patchText":"*** Begin Patch\n*** Add File: first.go\n+patch contents\n*** Delete File: second.go\n*** End Patch"}`,
			want: toolProgress{text: `Applying patch starting with "first.go"… (2/3)`},
		},
		{
			name: "invalid JSON falls back to action", tool: "read", args: `{"path":`,
			want: toolProgress{text: "Reading file… (2/3)"},
		},
		{
			name: "missing pattern falls back to action", tool: "grep", args: `{"path":"src"}`,
			want: toolProgress{text: "Searching file contents… (2/3)"},
		},
		{
			name: "unrecognized patch header falls back to action", tool: "apply_patch",
			args: `{"patchText":"*** Begin Patch\n*** End Patch"}`,
			want: toolProgress{text: "Applying patch… (2/3)"},
		},
		{
			name: "unknown tool uses generic action", tool: "lookup", args: `{"pattern":"hidden"}`,
			want: toolProgress{text: "Running tool… (2/3)"},
		},
		{
			name: "failure replaces argument preview", tool: "read", args: `{"path":"agent.go"}`, reason: "tool returned an error",
			want: toolProgress{text: "Read failed: tool returned an error (2/3)", failed: true},
		},
		{
			name: "unknown tool failure", tool: "lookup", reason: "unknown tool",
			want: toolProgress{text: "Tool call failed: unknown tool (2/3)", failed: true},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := toolProgressLabel(tt.tool, json.RawMessage(tt.args), 2, 3, tt.reason)
			if got != tt.want {
				t.Errorf("toolProgressLabel() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestQuoteProgress(t *testing.T) {
	for _, tt := range []struct {
		name  string
		input string
		width int
		want  string
	}{
		{"single escape fits exactly", "界", 8, `"\u754c"`},
		{"escapes controls, quotes, and Unicode", "a\n\t\x1b\"\\界🙂", 40, `"a\n\t\x1b\"\\\u754c\U0001f642"`},
		{"keeps complete escape on truncation", "界🙂long", 11, `"\u754c..."`},
		{"omits escape too wide to fit", "界🙂long", 10, `"..."`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := quoteProgress(tt.input, tt.width); got != tt.want {
				t.Errorf("quoteProgress(%q, %d) = %q, want %q", tt.input, tt.width, got, tt.want)
			}
		})
	}
}

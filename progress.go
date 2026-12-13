package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

type toolProgress struct {
	text   string
	failed bool
}

func toolProgressLabel(tool string, args json.RawMessage, position, total int, reason string) toolProgress {
	action, name := "Running tool", "Tool call"
	switch tool {
	case "glob":
		action, name = "Finding files", "File lookup"
	case "grep":
		action, name = "Searching file contents", "Search"
	case "read":
		action, name = "Reading file", "Read"
	case "apply_patch":
		action, name = "Applying patch", "Patch"
	}
	suffix := fmt.Sprintf(" (%d/%d)", position, total)
	if reason != "" {
		return toolProgress{text: name + " failed: " + reason + suffix, failed: true}
	}
	if detail := toolProgressDetail(tool, args); detail != "" {
		action += " " + detail
	}
	return toolProgress{text: action + "…" + suffix}
}

func toolProgressDetail(tool string, raw json.RawMessage) string {
	switch tool {
	case "glob", "grep":
		var args struct {
			Pattern string `json:"pattern"`
			Path    string `json:"path"`
		}
		if json.Unmarshal(raw, &args) != nil || args.Pattern == "" {
			return ""
		}
		detail := quoteProgress(args.Pattern, 22)
		if args.Path != "" && args.Path != "." {
			detail += " in " + quoteProgress(args.Path, 17)
		}
		return detail
	case "read":
		var args struct {
			Path  string `json:"path"`
			Start int    `json:"start_line"`
		}
		if json.Unmarshal(raw, &args) != nil || args.Path == "" {
			return ""
		}
		detail := quoteProgress(args.Path, 36)
		if args.Start > 0 {
			detail += ":" + strconv.Itoa(args.Start)
		}
		return detail
	case "apply_patch":
		var args struct {
			Text string `json:"patchText"`
		}
		if json.Unmarshal(raw, &args) != nil {
			return ""
		}
		// Preview only the first target; patch contents stay out of progress.
		begin, rest, ok := strings.Cut(args.Text, "\n")
		if !ok || begin != patchBegin {
			return ""
		}
		header, _, _ := strings.Cut(rest, "\n")
		for _, op := range []string{patchAdd, patchDelete, patchUpdate, patchMkdir, patchRmdir} {
			if path, ok := strings.CutPrefix(header, op); ok && path != "" {
				return "starting with " + quoteProgress(path, 30)
			}
		}
	}
	return ""
}

// quoteProgress escapes controls and truncates between escapes so the preview
// remains compact and single-line.
func quoteProgress(s string, maxWidth int) string {
	var b strings.Builder
	b.WriteByte('"')
	for s != "" {
		r, size := utf8.DecodeRuneInString(s)
		s = s[size:]
		quoted := strconv.QuoteToASCII(string(r))
		piece := quoted[1 : len(quoted)-1]
		room := maxWidth - b.Len() - 1
		if len(piece) > room || (s != "" && len(piece)+3 > room) {
			b.WriteString("...")
			break
		}
		b.WriteString(piece)
	}
	b.WriteByte('"')
	return b.String()
}

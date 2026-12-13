package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"
)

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
		// Preview only the first target; patch contents never go into progress.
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

// quoteProgress makes controls and wide characters visible as ASCII escapes,
// truncating between escapes so the preview stays compact and single-line.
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

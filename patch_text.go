package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	patchMaxBytes        = 1 << 20
	patchMaxOps          = 64
	patchMaxHunksPerFile = 256 // Each hunk scans the original file for a unique match.
	patchBegin           = "*** Begin Patch"
	patchEnd             = "*** End Patch"
	patchAdd             = "*** Add File: "
	patchDelete          = "*** Delete File: "
	patchUpdate          = "*** Update File: "
	patchMove            = "*** Move to: "
	patchMkdir           = "*** Add Directory: "
	patchRmdir           = "*** Delete Directory: "
)

type patchOperation struct {
	kind        string
	path, move  string
	addContents string
	hunks       []patchHunk
}

type patchHunk struct {
	line     int
	oldLines []string
	newLines []string
}

func parsePatchArgs(msg json.RawMessage) ([]patchOperation, error) {
	if !utf8.Valid(msg) {
		return nil, fmt.Errorf("apply_patch arguments must be UTF-8 JSON")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(msg, &fields); err != nil {
		return nil, fmt.Errorf("parse apply_patch arguments: %w", err)
	}
	for name := range fields {
		if name != "patchText" {
			return nil, fmt.Errorf("unknown apply_patch argument %q", name)
		}
	}
	var text *string
	if raw, ok := fields["patchText"]; !ok || json.Unmarshal(raw, &text) != nil || text == nil {
		return nil, fmt.Errorf("apply_patch requires a patchText string")
	}
	return parsePatch(*text)
}

func parsePatch(text string) ([]patchOperation, error) {
	if len(text) > patchMaxBytes {
		return nil, fmt.Errorf("patchText exceeds %d bytes", patchMaxBytes)
	}
	if !utf8.ValidString(text) || strings.ContainsAny(text, "\r\x00") {
		return nil, fmt.Errorf("patchText must be UTF-8 text with LF line endings and no NUL bytes")
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if lines[0] != patchBegin || lines[len(lines)-1] != patchEnd {
		return nil, fmt.Errorf("patch must start with %q and end with %q", patchBegin, patchEnd)
	}
	if len(lines) < 3 {
		return nil, fmt.Errorf("patch must contain at least one operation")
	}

	used := make(map[string]bool)
	claim := func(path string, line int, directory bool) (string, error) {
		if err := validateWorkspacePath(path); err != nil {
			return "", fmt.Errorf("patch line %d: %w", line, err)
		}
		if filepath.Base(path) == "." || strings.HasSuffix(path, "/") {
			return "", fmt.Errorf("patch line %d: expected a path to a named file or directory without a trailing slash, got %q", line, path)
		}
		if directory && filepath.Base(path) == ".gitignore" {
			return "", fmt.Errorf("patch line %d: hidden directories are not allowed: %q", line, path)
		}
		path = filepath.Clean(path)
		if used[path] {
			return "", fmt.Errorf("patch line %d: path %q occurs more than once", line, path)
		}
		used[path] = true
		return path, nil
	}

	var ops []patchOperation
	end := len(lines) - 1
	for i := 1; i < end; {
		if len(ops) == patchMaxOps {
			return nil, fmt.Errorf("patch exceeds %d operations", patchMaxOps)
		}
		op := patchOperation{}
		switch {
		case strings.HasPrefix(lines[i], patchAdd):
			op.kind = patchAdd
		case strings.HasPrefix(lines[i], patchDelete):
			op.kind = patchDelete
		case strings.HasPrefix(lines[i], patchUpdate):
			op.kind = patchUpdate
		case strings.HasPrefix(lines[i], patchMkdir):
			op.kind = patchMkdir
		case strings.HasPrefix(lines[i], patchRmdir):
			op.kind = patchRmdir
		default:
			return nil, fmt.Errorf("patch line %d: expected Add File, Delete File, Update File, Add Directory, or Delete Directory", i+1)
		}
		var err error
		op.path, err = claim(strings.TrimPrefix(lines[i], op.kind), i+1, op.kind == patchMkdir || op.kind == patchRmdir)
		if err != nil {
			return nil, err
		}
		i++
		switch op.kind {
		case patchAdd:
			var content strings.Builder
			for i < end && strings.HasPrefix(lines[i], "+") {
				content.WriteString(lines[i][1:])
				content.WriteByte('\n')
				i++
			}
			op.addContents = content.String()
		case patchUpdate:
			if i < end && strings.HasPrefix(lines[i], patchMove) {
				op.move, err = claim(strings.TrimPrefix(lines[i], patchMove), i+1, false)
				if err != nil {
					return nil, err
				}
				i++
			}
			for i < end && lines[i] == "@@" {
				if len(op.hunks) == patchMaxHunksPerFile {
					return nil, fmt.Errorf("patch line %d: update of %q exceeds %d hunks", i+1, op.path, patchMaxHunksPerFile)
				}
				hunk := patchHunk{line: i + 1}
				changed := false
				i++
			body:
				for ; i < end && len(lines[i]) > 0; i++ {
					line := lines[i][1:]
					switch lines[i][0] {
					case ' ':
						hunk.oldLines = append(hunk.oldLines, line)
						hunk.newLines = append(hunk.newLines, line)
					case '-':
						hunk.oldLines = append(hunk.oldLines, line)
						changed = true
					case '+':
						hunk.newLines = append(hunk.newLines, line)
						changed = true
					default:
						break body
					}
				}
				if !changed {
					return nil, fmt.Errorf("patch line %d: hunk must contain an addition or removal", hunk.line)
				}
				op.hunks = append(op.hunks, hunk)
			}
			if op.move == "" && len(op.hunks) == 0 {
				return nil, fmt.Errorf("patch line %d: update of %q requires a bare @@ hunk or Move to directive", i+1, op.path)
			}
		}
		ops = append(ops, op)
	}
	return ops, nil
}

func applyPatchHunks(ctx context.Context, original string, hunks []patchHunk) (string, error) {
	if !utf8.ValidString(original) || strings.ContainsAny(original, "\r\x00") {
		return "", fmt.Errorf("updates require UTF-8 text with LF line endings and no NUL bytes")
	}
	if original == "" && len(hunks) == 1 && len(hunks[0].oldLines) == 0 {
		return strings.Join(hunks[0].newLines, "\n") + "\n", nil
	}

	// Pad the input so that a single substring search can enforce whole-line
	// matching, even at the beginning of a file or at an unterminated last line.
	finalNL := strings.HasSuffix(original, "\n")
	source := original
	if source != "" && !finalNL {
		source += "\n"
	}
	search := "\n" + source
	var result strings.Builder
	cursor := 0
	for _, hunk := range hunks {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if len(hunk.oldLines) == 0 {
			return "", fmt.Errorf("patch line %d: anchor an insertion with an unchanged line (only one unanchored hunk is allowed for an empty file)", hunk.line)
		}
		needle := "\n" + strings.Join(hunk.oldLines, "\n") + "\n"
		start := strings.Index(search, needle)
		if start < 0 {
			return "", fmt.Errorf("patch line %d: hunk does not match the original file", hunk.line)
		}
		if strings.Contains(search[start+1:], needle) {
			return "", fmt.Errorf("patch line %d: hunk is ambiguous; add more context", hunk.line)
		}
		if start < cursor {
			return "", fmt.Errorf("patch line %d: hunks must be in file order and must not overlap", hunk.line)
		}
		result.WriteString(source[cursor:start])
		for _, line := range hunk.newLines {
			result.WriteString(line)
			result.WriteByte('\n')
		}
		cursor = start + len(needle) - 1
	}
	result.WriteString(source[cursor:])
	if !finalNL {
		return strings.TrimSuffix(result.String(), "\n"), nil
	}
	return result.String(), nil
}

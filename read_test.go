package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestReadHandler(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"src", ".hidden"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, path), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("src/notes.txt", strings.Repeat("note\n", 101))
	writeFile(".gitignore", "build/\n")
	writeFile("src/.gitignore", "generated/\n")
	writeFile(".hidden/.gitignore", "private/\n")
	writeFile(".secret", "private\n")
	for name, target := range map[string]string{
		"visible.txt": ".secret",
		"alias":       "src",
		"outside":     t.TempDir(),
	} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mkfifo(filepath.Join(root, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}

	workspace, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close()
	handle := newReadHandler(workspace)
	t.Chdir(t.TempDir())

	got, err := handle(t.Context(), json.RawMessage(`{"path":"./src/notes.txt"}`))
	if err != nil || !strings.HasPrefix(got, "1: note\n") || !strings.HasSuffix(got, "100: note\n\nnext_line: 101") {
		t.Fatalf("path-only read didn't use the captured workspace and default range: %q, %v", got, err)
	}
	for _, tt := range []struct{ path, want string }{
		{".gitignore", "1: build/"},
		{"src/.gitignore", "1: generated/"},
	} {
		got, err := handle(t.Context(), json.RawMessage(`{"path":"`+tt.path+`"}`))
		if err != nil || got != tt.want {
			t.Errorf("read %q = (%q, %v), want %q", tt.path, got, err, tt.want)
		}
	}
	for _, tt := range []struct{ args, want string }{
		{`null`, "JSON object"},
		{`{}`, "workspace-relative"},
		{`{"path":"src/notes.txt","start_line":null}`, "cannot be null"},
		{`{"path":"src/notes.txt","line_count":"1"}`, "invalid read argument"},
		{`{"path":"src/notes.txt","line_count":501}`, "between 1 and 500"},
		{`{"path":"src/notes.txt","start_line":0}`, "at least 1"},
		{`{"path":"src/notes.txt","line_cout":1}`, "unknown read argument"},
		{`{"path":"/src/notes.txt"}`, "workspace-relative"},
		{`{"path":"src/../.gitignore"}`, "'..' components"},
		{`{"path":".hidden/.gitignore"}`, "hidden paths"},
		{`{"path":".gitignore/child"}`, "hidden paths"},
		{`{"path":".secret"}`, "hidden paths"},
		{`{"path":"visible.txt"}`, "symlinks are not allowed"},
		{`{"path":"alias/notes.txt"}`, "symlinks are not allowed"},
		{`{"path":"outside/file.txt"}`, "symlinks are not allowed"},
		{`{"path":"src"}`, "use glob"},
		{`{"path":"pipe"}`, "not a regular file"},
	} {
		t.Run(tt.args, func(t *testing.T) {
			got, err := handle(t.Context(), json.RawMessage(tt.args))
			if got != "" || err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("read = (%q, %v), want error containing %q", got, err, tt.want)
			}
		})
	}
}

func TestReadLinePage(t *testing.T) {
	for _, tt := range []struct {
		name, input  string
		start, count int
		want         string
	}{
		{"range and continuation", "skip\r\n\n  value\r\nlast", 2, 2, "2: \n3:   value\n\nnext_line: 4"},
		{"unterminated final line", "first\nlast", 2, 1, "2: last"},
		{"exact EOF after newline", "first\n", 1, 1, "1: first"},
		{"past EOF", "first\n", 2, 1, "No lines at or after line 2."},
		{"empty file", "", 1, 1, "No lines at or after line 1."},
		{"exact buffer at EOF", strings.Repeat("x", readBufferSize), 1, 1, "1: " + strings.Repeat("x", readBufferSize)},
		{"exact line limit with CRLF", strings.Repeat("x", readMaxLineBytes) + "\r\n", 1, 1, "1: " + strings.Repeat("x", readMaxLineBytes)},
		{"exact line limit at EOF", strings.Repeat("x", readMaxLineBytes), 1, 1, "1: " + strings.Repeat("x", readMaxLineBytes)},
		{"oversized lookahead", "first\n" + strings.Repeat("x", 2*readMaxLineBytes), 1, 1, "1: first\n\nnext_line: 2"},
		{"split UTF-8 rune", strings.Repeat("x", readBufferSize-1) + "🌱\n", 1, 1, "1: " + strings.Repeat("x", readBufferSize-1) + "🌱"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readLinePage(t.Context(), strings.NewReader(tt.input), tt.start, tt.count)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("unexpected page (got %d bytes, want %d); page prefix: %q", len(got), len(tt.want), got[:min(80, len(got))])
			}
		})
	}
}

func TestReadLinePageOversizedLine(t *testing.T) {
	for _, tt := range []struct {
		name, input string
		start       int
		want        string
	}{
		{"one byte over with LF", strings.Repeat("x", readMaxLineBytes+1) + "\n", 1, "read line 1: line exceeds 8192 bytes"},
		{"far over with no newline", "first\n" + strings.Repeat("x", 2*readMaxLineBytes), 2, "read line 2: line exceeds 8192 bytes"},
		{"before requested range", strings.Repeat("x", 2*readMaxLineBytes) + "\nlast", 2, "read line 1: line exceeds 8192 bytes"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readLinePage(t.Context(), strings.NewReader(tt.input), tt.start, 1)
			if got != "" || err == nil || err.Error() != tt.want {
				t.Errorf("readLinePage = (%q, %v), want %q", got, err, tt.want)
			}
		})
	}
}

func TestReadLinePageByteBudget(t *testing.T) {
	line := strings.Repeat("x", readMaxLineBytes)
	input := strings.Repeat(line+"\n", 4) + "last"
	got, err := readLinePage(t.Context(), strings.NewReader(input), 1, 5)
	if err != nil {
		t.Fatal(err)
	}
	want := "1: " + line + "\n2: " + line + "\n3: " + line + "\n\nnext_line: 4"
	if len(got) > readMaxPageBytes || got != want {
		t.Fatalf("expected a bounded page with lines 1–3 and next_line: 4; got %d bytes", len(got))
	}
	got, err = readLinePage(t.Context(), strings.NewReader(input), 4, 5)
	if err != nil {
		t.Fatal(err)
	}
	if got != "4: "+line+"\n5: last" {
		t.Fatal("continuation did not return the deferred line and the final line")
	}
}

func TestReadLinePageInvalidText(t *testing.T) {
	for _, input := range []string{
		"bad\x00\nlast",
		"bad\xff\nlast",
		strings.Repeat("x", readBufferSize-1) + "\xf0x\nlast",
		"bad\xe2\x82",
	} {
		got, err := readLinePage(t.Context(), strings.NewReader(input), 2, 1)
		if got != "" || err == nil || !strings.Contains(err.Error(), "line 1: file is not UTF-8 text") {
			t.Errorf("readLinePage = (%q, %v), want an invalid text error on skipped line 1", got, err)
		}
	}
}

func TestReadLinePageCancellationDuringScan(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader := cancelReadSource{strings.NewReader("first\n"), cancel}
	got, err := readLinePage(ctx, reader, 1, 1)
	if got != "" || !errors.Is(err, context.Canceled) {
		t.Errorf("readLinePage = (%q, %v), want cancellation during the first logical line", got, err)
	}
}

type cancelReadSource struct {
	io.Reader
	cancel context.CancelFunc
}

func (r cancelReadSource) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.cancel()
	return n, err
}

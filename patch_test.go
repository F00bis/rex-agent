package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func openPatchTestWorkspace(t *testing.T) *os.File {
	t.Helper()
	workspace, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = workspace.Close() })
	return workspace
}

func patchTestArgs(t *testing.T, body string) json.RawMessage {
	t.Helper()
	args, err := json.Marshal(map[string]string{"patchText": "*** Begin Patch\n" + body + "\n*** End Patch\n"})
	if err != nil {
		t.Fatal(err)
	}
	return args
}

func writePatchTestFile(t *testing.T, root, path, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, path), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPatchHandlerMixedBatch(t *testing.T) {
	workspace := openPatchTestWorkspace(t)
	root := workspace.Name()
	if err := os.Mkdir(filepath.Join(root, "docs"), 0700); err != nil {
		t.Fatal(err)
	}
	writePatchTestFile(t, root, "README.md", "intro\nold\n\nlast")
	writePatchTestFile(t, root, "config.bin", "\x00\xff\r\n")
	writePatchTestFile(t, root, "old.txt", "before\n")
	writePatchTestFile(t, root, "docs/obsolete.md", "obsolete\n")
	writePatchTestFile(t, root, "blank.txt", "")
	if err := os.Chmod(filepath.Join(root, "old.txt"), 0750); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	got, err := newPatchHandler(workspace)(t.Context(), patchTestArgs(t, `*** Add File: docs/usage.md
+# Usage
+
+  indented
*** Add File: docs/empty.md
*** Update File: ./README.md
@@
 intro
-old
+new
@@
 last
+extra
*** Update File: config.bin
*** Move to: docs/config.bin
*** Update File: old.txt
*** Move to: docs/new.txt
@@
-before
+after
*** Delete File: docs/obsolete.md
*** Update File: blank.txt
@@
+first line`))
	if err != nil {
		t.Fatal(err)
	}
	want := `Patch applied:
A "docs/usage.md"
A "docs/empty.md"
M "README.md"
R "config.bin" -> "docs/config.bin"
R "old.txt" -> "docs/new.txt"
D "docs/obsolete.md"
M "blank.txt"`
	if got != want {
		t.Errorf("unexpected summary:\n%s", got)
	}
	for path, want := range map[string]string{
		"docs/usage.md":   "# Usage\n\n  indented\n",
		"docs/empty.md":   "",
		"README.md":       "intro\nnew\n\nlast\nextra",
		"docs/config.bin": "\x00\xff\r\n",
		"docs/new.txt":    "after\n",
		"blank.txt":       "first line\n",
	} {
		data, err := os.ReadFile(filepath.Join(root, path))
		if err != nil || string(data) != want {
			t.Errorf("%q = %q, %v; want %q", path, data, err, want)
		}
	}
	for _, path := range []string{"config.bin", "old.txt", "docs/obsolete.md"} {
		if _, err := os.Lstat(filepath.Join(root, path)); !os.IsNotExist(err) {
			t.Errorf("expected %q to be absent, got %v", path, err)
		}
	}
	if info, err := os.Stat(filepath.Join(root, "docs/new.txt")); err != nil || info.Mode().Perm() != 0750 {
		t.Errorf("move with edits did not preserve permissions: %v, %v", info, err)
	}
}

func TestPatchValidationLeavesBatchUntouched(t *testing.T) {
	workspace := openPatchTestWorkspace(t)
	root := workspace.Name()
	writePatchTestFile(t, root, "source.txt", "before\n")
	writePatchTestFile(t, root, "repeat.txt", "same\nsame\n")
	writePatchTestFile(t, root, "ordered.txt", "alpha\nbeta\ngamma\n")
	writePatchTestFile(t, root, "crlf.txt", "a\r\n")
	if err := os.Symlink("source.txt", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(root, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	handle := newPatchHandler(workspace)
	for _, tc := range []struct{ name, section, want string }{
		{"missing add parent", "*** Add File: missing/new.txt\n+hello", `parent directory "missing" for "missing/new.txt" does not exist`},
		{"missing move parent", "*** Update File: source.txt\n*** Move to: missing/new.txt", `parent directory "missing" for "missing/new.txt" does not exist`},
		{"ambiguous hunk", "*** Update File: repeat.txt\n@@\n-same\n+new", "ambiguous"},
		{"missing hunk", "*** Update File: source.txt\n@@\n-fore\n+new", "does not match"},
		{"unanchored insertion", "*** Update File: source.txt\n@@\n+new", "anchor an insertion"},
		{"out of order", "*** Update File: ordered.txt\n@@\n-gamma\n+last\n@@\n-alpha\n+first", "file order"},
		{"overlap", "*** Update File: ordered.txt\n@@\n-alpha\n beta\n@@\n-beta\n+second", "must not overlap"},
		{"existing add target", "*** Add File: source.txt\n+hello", "already exists"},
		{"existing move target", "*** Update File: source.txt\n*** Move to: repeat.txt", "already exists"},
		{"symlink source", "*** Delete File: link", "symlinks are not allowed"},
		{"symlink parent", "*** Add File: alias/new.txt", "symlinks are not allowed"},
		{"symlink destination", "*** Update File: source.txt\n*** Move to: link", "already exists"},
		{"nonregular source", "*** Delete File: pipe", "not a regular file"},
		{"hidden path", "*** Add File: .git/config", "hidden paths"},
		{"traversal", "*** Add File: dir/../new.txt", "'..' components"},
		{"repeated path", "*** Add File: ./first.txt", "occurs more than once"},
		{"CRLF source", "*** Update File: crlf.txt\n@@\n-a\n+b", "require UTF-8 text with LF"},
		{"named hunk", "*** Update File: source.txt\n@@ before\n-before\n+new", "bare @@"},
		{"delete with body", "*** Delete File: source.txt\n-before", "patch line 5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := handle(t.Context(), patchTestArgs(t, "*** Add File: first.txt\n+first\n"+tc.section))
			if got != "" || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got (%q, %v), want an error containing %q", got, err, tc.want)
			}
			for _, path := range []string{"first.txt", "missing"} {
				if _, err := os.Lstat(filepath.Join(root, path)); !os.IsNotExist(err) {
					t.Errorf("validation changed the workspace: %q, %v", path, err)
				}
			}
			if data, err := os.ReadFile(filepath.Join(root, "source.txt")); err != nil || string(data) != "before\n" {
				t.Errorf("source changed: %q, %v", data, err)
			}
		})
	}
}

func TestPatchPublishDoesNotOverwriteNewDestination(t *testing.T) {
	workspace := openPatchTestWorkspace(t)
	root := workspace.Name()
	step, err := (patchState{}).prepare(t.Context(), workspace, patchOperation{kind: patchAdd, path: "new.txt", addContents: "patch\n"})
	if err != nil {
		t.Fatal(err)
	}
	writePatchTestFile(t, root, "new.txt", "external\n")
	if got, err := step.apply(t.Context(), workspace); got != "" || !errors.Is(err, unix.EEXIST) {
		t.Fatalf("apply = (%q, %v), want existing destination error", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "new.txt")); err != nil || string(got) != "external\n" {
		t.Errorf("destination changed: %q, %v", got, err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
		t.Errorf("staged file was not cleaned up: %v, %v", entries, err)
	}
}

func TestPatchDirectoriesMixedBatch(t *testing.T) {
	workspace := openPatchTestWorkspace(t)
	root := workspace.Name()
	if err := os.MkdirAll(filepath.Join(root, "old/nested"), 0700); err != nil {
		t.Fatal(err)
	}
	writePatchTestFile(t, root, "old/nested/guide.md", "guide\n")
	writePatchTestFile(t, root, "old/obsolete.txt", "obsolete\n")

	got, err := newPatchHandler(workspace)(t.Context(), patchTestArgs(t, `*** Add Directory: docs
*** Add Directory: ./docs/guides
*** Add File: docs/index.md
+# Guides
*** Update File: old/nested/guide.md
*** Move to: docs/guides/guide.md
*** Delete Directory: old/nested
*** Delete File: old/obsolete.txt
*** Delete Directory: old`))
	if err != nil {
		t.Fatal(err)
	}
	want := `Patch applied:
A directory "docs"
A directory "docs/guides"
A "docs/index.md"
R "old/nested/guide.md" -> "docs/guides/guide.md"
D directory "old/nested"
D "old/obsolete.txt"
D directory "old"`
	if got != want {
		t.Errorf("unexpected summary:\n%s", got)
	}
	for path, want := range map[string]string{"docs/index.md": "# Guides\n", "docs/guides/guide.md": "guide\n"} {
		if data, err := os.ReadFile(filepath.Join(root, path)); err != nil || string(data) != want {
			t.Errorf("%q = %q, %v; want %q", path, data, err, want)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, "old")); !os.IsNotExist(err) {
		t.Errorf("old directory should be absent, got %v", err)
	}
}

func TestPatchDirectoryValidationLeavesBatchUntouched(t *testing.T) {
	workspace := openPatchTestWorkspace(t)
	root := workspace.Name()
	for _, path := range []string{"old", "empty", "hidden"} {
		if err := os.Mkdir(filepath.Join(root, path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writePatchTestFile(t, root, "old/guide.md", "guide\n")
	writePatchTestFile(t, root, "hidden/.keep", "")
	if err := os.Symlink("empty", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, section, want string }{
		{"move comes too late", "*** Delete Directory: old\n*** Update File: old/guide.md\n*** Move to: docs/guide.md", `"guide.md" would remain`},
		{"hidden entry", "*** Delete Directory: hidden", `".keep" would remain`},
		{"planned file remains", "*** Add File: empty/new.txt\n*** Delete Directory: empty", `"new.txt" would remain`},
		{"planned directory remains", "*** Add Directory: empty/sub\n*** Delete Directory: empty", `"sub" would remain`},
		{"moved file remains", "*** Update File: old/guide.md\n*** Move to: empty/guide.md\n*** Delete Directory: empty", `"guide.md" would remain`},
		{"parent removed earlier", "*** Delete Directory: empty\n*** Add File: empty/new.txt", `parent directory "empty"`},
		{"no implicit parents", "*** Add Directory: docs/missing/new", `parent directory "docs/missing"`},
		{"creation comes too late", "*** Add Directory: parent/child\n*** Add Directory: parent", `parent directory "parent"`},
		{"symlink target", "*** Delete Directory: alias", "symlinks are not allowed"},
		{"symlink parent", "*** Add Directory: alias/sub", "symlinks are not allowed"},
		{"existing directory", "*** Add Directory: empty", "already exists"},
		{"file target", "*** Delete Directory: old/guide.md", "not a directory"},
		{"duplicate path", "*** Add File: ./docs", "occurs more than once"},
		{"directory body", "*** Add Directory: new\n+body", "patch line 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := newPatchHandler(workspace)(t.Context(), patchTestArgs(t, "*** Add Directory: docs\n"+tc.section))
			if got != "" || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got (%q, %v), want an error containing %q", got, err, tc.want)
			}
			if _, err := os.Lstat(filepath.Join(root, "docs")); !os.IsNotExist(err) {
				t.Errorf("validation created docs: %v", err)
			}
			if data, err := os.ReadFile(filepath.Join(root, "old/guide.md")); err != nil || string(data) != "guide\n" {
				t.Errorf("guide changed: %q, %v", data, err)
			}
			if info, err := os.Stat(filepath.Join(root, "empty")); err != nil || !info.IsDir() {
				t.Errorf("empty directory changed: %v, %v", info, err)
			}
		})
	}
}

func TestPatchRmdirRejectsNewEntryAfterValidation(t *testing.T) {
	workspace := openPatchTestWorkspace(t)
	root := workspace.Name()
	if err := os.Mkdir(filepath.Join(root, "old"), 0700); err != nil {
		t.Fatal(err)
	}
	step, err := (patchState{}).prepare(t.Context(), workspace, patchOperation{kind: patchRmdir, path: "old"})
	if err != nil {
		t.Fatal(err)
	}
	writePatchTestFile(t, root, "old/new.txt", "external\n")
	if got, err := step.apply(t.Context(), workspace); got != "" || !errors.Is(err, unix.ENOTEMPTY) {
		t.Fatalf("apply = (%q, %v), want directory not empty", got, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "old/new.txt")); err != nil || string(data) != "external\n" {
		t.Errorf("new file changed: %q, %v", data, err)
	}
}

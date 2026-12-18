package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"golang.org/x/sys/unix"
)

type globArguments struct {
	Path    string `json:"path"`
	Pattern string `json:"pattern"`
}

func newGlobHandler(workspace *os.File) func(context.Context, json.RawMessage) (string, error) {
	return func(ctx context.Context, msg json.RawMessage) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		var args globArguments
		if err := json.Unmarshal(msg, &args); err != nil {
			return "", fmt.Errorf("Error parsing glob args: %w", err)
		}

		if args.Path == "" {
			return "", fmt.Errorf("Path is missing")
		}
		if !filepath.IsLocal(args.Path) || strings.ContainsRune(args.Path, 0) {
			return "", fmt.Errorf("path must be workspace-relative: %q", args.Path)
		}
		for part := range strings.SplitSeq(args.Path, "/") {
			if part == ".." {
				return "", fmt.Errorf("path must not contain '..' components: %q", args.Path)
			}
		}

		fsys := globFS{workspace: workspace, base: args.Path}
		dir, err := fsys.open(".", unix.O_PATH|unix.O_DIRECTORY)
		if err != nil {
			switch {
			case errors.Is(err, unix.ENOENT):
				return "", fmt.Errorf("File path does not exist")
			case errors.Is(err, unix.ENOTDIR):
				return "", fmt.Errorf("File path is not a directory")
			case errors.Is(err, unix.ELOOP):
				return "", fmt.Errorf("symlinks are not allowed in %q: %w", args.Path, err)
			default:
				return "", err
			}
		}
		dir.Close()

		res, err := doublestar.Glob(fsys, args.Pattern, doublestar.WithNoFollow())
		if errors.Is(err, doublestar.ErrBadPattern) {
			return "", fmt.Errorf("Glob pattern is invalid")
		}
		if err != nil {
			return "", fmt.Errorf("Error during glob: %w", err)
		}
		return strings.Join(res, "\n"), nil
	}
}

// globFS presents names relative to base while resolving each lookup against
// the startup workspace. WithNoFollow alone does not protect literal prefixes.
type globFS struct {
	workspace *os.File
	base      string
}

func (g globFS) Open(name string) (fs.File, error) {
	return g.open(name, unix.O_RDONLY|unix.O_NONBLOCK)
}

func (g globFS) Stat(name string) (fs.FileInfo, error) {
	f, err := g.open(name, unix.O_PATH)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

func (g globFS) open(name string, flags uint64) (*os.File, error) {
	if !fs.ValidPath(name) || strings.ContainsRune(name, 0) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	lookup := path.Join(g.base, name)
	fd, err := unix.Openat2(int(g.workspace.Fd()), lookup, &unix.OpenHow{
		Flags:   flags | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	runtime.KeepAlive(g.workspace)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: lookup, Err: err}
	}
	return os.NewFile(uintptr(fd), lookup), nil
}

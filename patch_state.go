package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

type patchEntry uint8

const (
	patchEntryFile patchEntry = iota + 1
	patchEntryDirectory
	patchEntryRemoved
)

// patchState overlays earlier path changes on the untouched workspace. The
// parser ensures that a path is a source or destination at most once.
type patchState map[string]patchEntry

func (state patchState) record(op patchOperation) {
	switch op.kind {
	case patchAdd:
		state[op.path] = patchEntryFile
	case patchMkdir:
		state[op.path] = patchEntryDirectory
	case patchDelete, patchRmdir:
		state[op.path] = patchEntryRemoved
	case patchUpdate:
		if op.move != "" {
			state[op.path] = patchEntryRemoved
			state[op.move] = patchEntryFile
		}
	}
}

func missingPatchParent(path string) error {
	return fmt.Errorf("parent directory %q for %q does not exist: %w", filepath.Dir(path), path, unix.ENOENT)
}

// plannedParent reports whether the immediate parent is itself a planned
// creation. Unmentioned ancestors are resolved on disk by the caller.
func (state patchState) plannedParent(path string) (bool, error) {
	parent := filepath.Dir(path)
	underNewDirectory := false
	for dir, change := range state {
		if !strings.HasPrefix(path, dir) || len(path) == len(dir) || path[len(dir)] != '/' {
			continue
		}
		switch change {
		case patchEntryDirectory:
			underNewDirectory = true
		case patchEntryFile:
			return false, fmt.Errorf("%q is a file, not a parent directory for %q: %w", dir, path, unix.ENOTDIR)
		case patchEntryRemoved:
			return false, missingPatchParent(path)
		}
	}
	if state[parent] == patchEntryDirectory {
		return true, nil
	}
	if underNewDirectory {
		return false, missingPatchParent(path)
	}
	return false, nil
}

func (state patchState) requireAbsent(workspace *os.File, path string) error {
	virtual, err := state.plannedParent(path)
	if err != nil || virtual {
		// A target in a planned parent cannot already exist: paths are unique.
		return err
	}
	target, err := openPatchTarget(workspace, path)
	if err != nil {
		return err
	}
	defer unix.Close(target.parent)
	return target.requireAbsent(path)
}

func (state patchState) requireEmpty(ctx context.Context, target patchTarget, path string, expected unix.Stat_t) error {
	notEmpty := func(name string) error {
		return fmt.Errorf("directory %q is not empty; %q would remain: %w", path, name, unix.ENOTEMPTY)
	}
	for entry, change := range state {
		if change != patchEntryRemoved && filepath.Dir(entry) == path {
			return notEmpty(filepath.Base(entry))
		}
	}

	fd, err := unix.Openat(target.parent, target.name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}
	dir := os.NewFile(uintptr(fd), target.name)
	defer dir.Close()
	var actual unix.Stat_t
	if err := unix.Fstat(fd, &actual); err != nil {
		return fmt.Errorf("stat directory: %w", err)
	}
	if actual.Dev != expected.Dev || actual.Ino != expected.Ino {
		return fmt.Errorf("directory changed during validation")
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := dir.Readdirnames(64)
		for _, name := range entries {
			if state[filepath.Join(path, name)] != patchEntryRemoved {
				return notEmpty(name)
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read directory: %w", err)
		}
	}
}

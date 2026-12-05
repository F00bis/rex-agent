package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	patchMaxFileBytes = 4 << 20
	patchMaxPlanBytes = 16 << 20
)

type plannedPatch struct {
	op       patchOperation
	source   unix.Stat_t
	contents string
}

func newPatchHandler(workspace *os.File) func(context.Context, json.RawMessage) (string, error) {
	return func(ctx context.Context, msg json.RawMessage) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		ops, err := parsePatchArgs(msg)
		if err != nil {
			return "", err
		}
		plan := make([]plannedPatch, 0, len(ops))
		state := make(patchState)
		bytes := 0
		for _, op := range ops {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			step, err := state.prepare(ctx, workspace, op)
			if err != nil {
				return "", fmt.Errorf("validate %q: %w", op.path, err)
			}
			bytes += len(step.contents)
			if bytes > patchMaxPlanBytes {
				return "", fmt.Errorf("prepared file contents exceed %d bytes in total", patchMaxPlanBytes)
			}
			plan = append(plan, step)
			state.record(op)
		}
		var completed []string
		for _, step := range plan {
			entry, err := step.apply(ctx, workspace)
			if entry != "" {
				completed = append(completed, entry)
			}
			if err != nil {
				if len(completed) == 0 {
					return "", fmt.Errorf("apply %q: %w", step.op.path, err)
				}
				return "", fmt.Errorf("apply %q: %w\nChanges already made:\n%s", step.op.path, err, strings.Join(completed, "\n"))
			}
		}
		return "Patch applied:\n" + strings.Join(completed, "\n"), nil
	}
}

// Resolve the parent under the startup workspace, then use its descriptor for
// leaf operations so none of them follow a symlink in the path.
type patchTarget struct {
	parent int
	name   string
}

func openPatchTarget(workspace *os.File, path string) (patchTarget, error) {
	parent := filepath.Dir(path)
	fd, err := unix.Openat2(int(workspace.Fd()), parent, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	runtime.KeepAlive(workspace)
	if err != nil {
		switch {
		case errors.Is(err, unix.ENOENT):
			return patchTarget{}, missingPatchParent(path)
		case errors.Is(err, unix.ELOOP):
			return patchTarget{}, fmt.Errorf("symlinks are not allowed in parent directory %q for %q: %w", parent, path, err)
		default:
			return patchTarget{}, fmt.Errorf("open parent directory %q for %q: %w", parent, path, err)
		}
	}
	return patchTarget{parent: fd, name: filepath.Base(path)}, nil
}

func (t patchTarget) requireType(mode uint32, description string) (unix.Stat_t, error) {
	var info unix.Stat_t
	if err := unix.Fstatat(t.parent, t.name, &info, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return info, err
	}
	switch info.Mode & unix.S_IFMT {
	case mode:
		return info, nil
	case unix.S_IFLNK:
		return info, fmt.Errorf("symlinks are not allowed")
	default:
		return info, fmt.Errorf("not a %s", description)
	}
}

func (t patchTarget) regularFile() (unix.Stat_t, error) {
	return t.requireType(unix.S_IFREG, "regular file")
}

func (t patchTarget) requireAbsent(path string) error {
	var info unix.Stat_t
	err := unix.Fstatat(t.parent, t.name, &info, unix.AT_SYMLINK_NOFOLLOW)
	switch {
	case err == nil:
		return fmt.Errorf("destination %q already exists", path)
	case errors.Is(err, unix.ENOENT):
		return nil
	default:
		return fmt.Errorf("check destination %q: %w", path, err)
	}
}

func patchSameFile(a, b unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Mode == b.Mode &&
		a.Size == b.Size && a.Mtim == b.Mtim && a.Ctim == b.Ctim
}

func (t patchTarget) checkSource(expected unix.Stat_t) error {
	actual, err := t.regularFile()
	if err != nil {
		return fmt.Errorf("recheck source: %w", err)
	}
	if !patchSameFile(expected, actual) {
		return fmt.Errorf("source changed since validation")
	}
	return nil
}

func (t patchTarget) readContents(expected unix.Stat_t) (string, error) {
	if expected.Size > patchMaxFileBytes {
		return "", fmt.Errorf("source exceeds %d bytes", patchMaxFileBytes)
	}
	fd, err := unix.Openat(t.parent, t.name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	file := os.NewFile(uintptr(fd), t.name)
	defer file.Close()
	var actual unix.Stat_t
	if err := unix.Fstat(fd, &actual); err != nil {
		return "", err
	}
	if !patchSameFile(expected, actual) {
		return "", fmt.Errorf("source changed before reading")
	}
	data, err := io.ReadAll(io.LimitReader(file, patchMaxFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > patchMaxFileBytes {
		return "", fmt.Errorf("source exceeds %d bytes", patchMaxFileBytes)
	}
	if err := t.checkSource(expected); err != nil {
		return "", err
	}
	return string(data), nil
}

func (state patchState) prepare(ctx context.Context, workspace *os.File, op patchOperation) (plannedPatch, error) {
	step := plannedPatch{op: op, contents: op.addContents}
	if op.kind == patchAdd || op.kind == patchMkdir {
		return step, state.requireAbsent(workspace, op.path)
	}
	virtual, err := state.plannedParent(op.path)
	if err != nil {
		return step, err
	}
	if virtual {
		return step, fmt.Errorf("source %q does not exist: %w", op.path, unix.ENOENT)
	}
	target, err := openPatchTarget(workspace, op.path)
	if err != nil {
		return step, err
	}
	defer unix.Close(target.parent)
	if op.kind == patchRmdir {
		step.source, err = target.requireType(unix.S_IFDIR, "directory")
		if err != nil {
			return step, err
		}
		return step, state.requireEmpty(ctx, target, op.path, step.source)
	}
	step.source, err = target.regularFile()
	if err != nil {
		return step, err
	}
	if op.move != "" {
		if err := state.requireAbsent(workspace, op.move); err != nil {
			return step, err
		}
	}
	if len(op.hunks) > 0 {
		original, err := target.readContents(step.source)
		if err != nil {
			return step, fmt.Errorf("read source: %w", err)
		}
		step.contents, err = applyPatchHunks(ctx, original, op.hunks)
		if err != nil {
			return step, err
		}
		if len(step.contents) > patchMaxFileBytes {
			return step, fmt.Errorf("updated file exceeds %d bytes", patchMaxFileBytes)
		}
	}
	return step, nil
}

func (step plannedPatch) apply(ctx context.Context, workspace *os.File) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	op := step.op
	target, err := openPatchTarget(workspace, op.path)
	if err != nil {
		return "", err
	}
	defer unix.Close(target.parent)
	switch op.kind {
	case patchMkdir:
		if err := unix.Mkdirat(target.parent, target.name, 0777); err != nil {
			return "", fmt.Errorf("create directory: %w", err)
		}
		return fmt.Sprintf("A directory %q", op.path), nil
	case patchRmdir:
		actual, err := target.requireType(unix.S_IFDIR, "directory")
		if err != nil {
			return "", fmt.Errorf("recheck directory: %w", err)
		}
		// Earlier operations may have changed directory timestamps by removing children.
		if actual.Dev != step.source.Dev || actual.Ino != step.source.Ino {
			return "", fmt.Errorf("directory changed since validation")
		}
		if err := unix.Unlinkat(target.parent, target.name, unix.AT_REMOVEDIR); err != nil {
			return "", fmt.Errorf("remove directory: %w", err)
		}
		return fmt.Sprintf("D directory %q", op.path), nil
	}
	checkSource := func() error { return target.checkSource(step.source) }
	if op.kind != patchAdd {
		if err := checkSource(); err != nil {
			return "", err
		}
	}
	switch {
	case op.kind == patchAdd:
		// The staged file is created with ordinary new-file permissions and umask.
		if err := target.publish(step.contents, 0666, true, nil); err != nil {
			return "", err
		}
		return fmt.Sprintf("A %q", op.path), nil
	case op.kind == patchDelete:
		if err := unix.Unlinkat(target.parent, target.name, 0); err != nil {
			return "", err
		}
		return fmt.Sprintf("D %q", op.path), nil
	case op.move == "":
		if err := target.publish(step.contents, step.source.Mode&0777, false, checkSource); err != nil {
			return "", err
		}
		return fmt.Sprintf("M %q", op.path), nil
	}

	dest, err := openPatchTarget(workspace, op.move)
	if err != nil {
		return "", err
	}
	defer unix.Close(dest.parent)
	if len(op.hunks) == 0 {
		if err := checkSource(); err != nil {
			return "", err
		}
		if err := unix.Renameat2(target.parent, target.name, dest.parent, dest.name, unix.RENAME_NOREPLACE); err != nil {
			return "", fmt.Errorf("rename to %q: %w", op.move, err)
		}
	} else {
		if err := dest.publish(step.contents, step.source.Mode&0777, true, checkSource); err != nil {
			return "", fmt.Errorf("write move destination %q: %w", op.move, err)
		}
		if err := checkSource(); err != nil {
			return fmt.Sprintf("A %q", op.move), fmt.Errorf("move destination written, but could not remove source: %w", err)
		}
		if err := unix.Unlinkat(target.parent, target.name, 0); err != nil {
			return fmt.Sprintf("A %q", op.move), fmt.Errorf("move destination written, but could not remove source: %w", err)
		}
	}
	return fmt.Sprintf("R %q -> %q", op.path, op.move), nil
}

func (t patchTarget) publish(contents string, mode uint32, noReplace bool, checkSource func() error) error {
	temp := ".rex-patch-" + rand.Text()
	createMode := mode
	if checkSource != nil {
		createMode = 0600
	}
	fd, err := unix.Openat(t.parent, temp, unix.O_WRONLY|unix.O_CLOEXEC|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW, createMode)
	if err != nil {
		return fmt.Errorf("create staged file: %w", err)
	}
	defer func() {
		if temp != "" {
			_ = unix.Unlinkat(t.parent, temp, 0)
		}
	}()
	file := os.NewFile(uintptr(fd), temp)
	_, err = file.WriteString(contents)
	if err == nil && checkSource != nil {
		err = unix.Fchmod(fd, mode)
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write staged file: %w", err)
	}
	if checkSource != nil {
		if err := checkSource(); err != nil {
			return err
		}
	}
	if noReplace {
		err = unix.Renameat2(t.parent, temp, t.parent, t.name, unix.RENAME_NOREPLACE)
	} else {
		err = unix.Renameat(t.parent, temp, t.parent, t.name)
	}
	if err != nil {
		return fmt.Errorf("publish staged file: %w", err)
	}
	temp = ""
	return nil
}

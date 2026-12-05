package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	readBufferSize   = 4 * 1024
	readMaxLineBytes = 8 * 1024
	readMaxPageBytes = 32 * 1024
	// Leave room for a continuation footer with any uint64 line number.
	readFooterBytes = len("\n\nnext_line: 18446744073709551615")
)

type readArgs struct {
	Path      string
	StartLine int
	LineCount int
}

func newReadHandler(workspace *os.File) func(context.Context, json.RawMessage) (string, error) {
	return func(ctx context.Context, msg json.RawMessage) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		args, err := parseReadArgs(msg)
		if err != nil {
			return "", err
		}
		file, err := openReadFile(workspace, args.Path)
		if err != nil {
			return "", err
		}
		defer file.Close()

		info, err := file.Stat()
		if err != nil {
			return "", fmt.Errorf("stat %q: %w", args.Path, err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("%q is a directory; use glob to discover files", args.Path)
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("%q is not a regular file", args.Path)
		}
		return readLinePage(ctx, file, args.StartLine, args.LineCount)
	}
}

func parseReadArgs(msg json.RawMessage) (readArgs, error) {
	args := readArgs{StartLine: 1, LineCount: 100}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(msg, &fields); err != nil {
		return args, fmt.Errorf("parse read arguments: %w", err)
	}
	if fields == nil {
		return args, fmt.Errorf("read arguments must be a JSON object")
	}
	for name, value := range fields {
		var target any
		switch name {
		case "path":
			target = &args.Path
		case "start_line":
			target = &args.StartLine
		case "line_count":
			target = &args.LineCount
		default:
			return args, fmt.Errorf("unknown read argument %q", name)
		}
		if string(value) == "null" {
			return args, fmt.Errorf("read argument %q cannot be null", name)
		}
		if err := json.Unmarshal(value, target); err != nil {
			return args, fmt.Errorf("invalid read argument %q: %w", name, err)
		}
	}
	if args.StartLine < 1 {
		return args, fmt.Errorf("start_line must be at least 1, got %d", args.StartLine)
	}
	if args.LineCount < 1 || args.LineCount > 500 {
		return args, fmt.Errorf("line_count must be between 1 and 500, got %d", args.LineCount)
	}
	return args, validateWorkspacePath(args.Path)
}

func validateWorkspacePath(path string) error {
	if !filepath.IsLocal(path) || strings.ContainsRune(path, 0) {
		return fmt.Errorf("path must be a non-empty workspace-relative path: %q", path)
	}
	parts := strings.Split(filepath.ToSlash(path), "/")
	for i, part := range parts {
		if part == "." || part == ".gitignore" && i == len(parts)-1 {
			continue
		}
		if part == ".." {
			return fmt.Errorf("path must not contain '..' components: %q", path)
		}
		if strings.HasPrefix(part, ".") {
			return fmt.Errorf("hidden paths are not allowed: %q", path)
		}
	}
	return nil
}

func openReadFile(workspace *os.File, path string) (*os.File, error) {
	// Enforce both policies during lookup. NONBLOCK keeps a FIFO from
	// blocking the open before the handler can check the file type.
	fd, err := unix.Openat2(int(workspace.Fd()), path, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	runtime.KeepAlive(workspace)
	if err == unix.ELOOP {
		return nil, fmt.Errorf("symlinks are not allowed in %q: %w", path, err)
	}
	if err == unix.ENOSYS {
		return nil, fmt.Errorf("read requires Linux openat2 support: %w", err)
	}
	if err != nil {
		return nil, fmt.Errorf("open %q: %w", path, err)
	}
	return os.NewFile(uintptr(fd), path), nil
}

// readLinePage takes a validated, 1-based line range and reads at most one page.
func readLinePage(ctx context.Context, input io.Reader, startLine, lineCount int) (string, error) {
	scanner := bufio.NewScanner(input)
	// Allow room for CRLF; check the actual line length after Scan strips it.
	scanner.Buffer(make([]byte, readBufferSize), readMaxLineBytes+2)
	var page strings.Builder
	var lineNo uint64
	returned := 0

	for ctx.Err() == nil && scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		lineNo++
		if returned == lineCount {
			return finishReadPage(&page, lineNo), nil
		}
		line := scanner.Bytes()
		if len(line) > readMaxLineBytes {
			return "", readLineTooLong(lineNo)
		}
		if !utf8.Valid(line) || bytes.IndexByte(line, 0) >= 0 {
			return "", fmt.Errorf("read line %d: file is not UTF-8 text (invalid UTF-8 or NUL byte)", lineNo)
		}
		if lineNo < uint64(startLine) {
			continue
		}

		row := fmt.Sprintf("%d: %s", lineNo, line)
		if page.Len()+1+len(row)+readFooterBytes > readMaxPageBytes {
			return finishReadPage(&page, lineNo), nil
		}
		if returned > 0 {
			page.WriteByte('\n')
		}
		page.WriteString(row)
		returned++
	}

	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := scanner.Err(); err != nil {
		if err == bufio.ErrTooLong {
			// An oversized lookahead still confirms that there is another line.
			if returned == lineCount {
				return finishReadPage(&page, lineNo+1), nil
			}
			return "", readLineTooLong(lineNo + 1)
		}
		return "", fmt.Errorf("read line %d: %w", lineNo+1, err)
	}
	if returned == 0 {
		return fmt.Sprintf("No lines at or after line %d.", startLine), nil
	}
	return page.String(), nil
}

func finishReadPage(page *strings.Builder, nextLine uint64) string {
	fmt.Fprintf(page, "\n\nnext_line: %d", nextLine)
	return page.String()
}

func readLineTooLong(lineNo uint64) error {
	return fmt.Errorf("read line %d: line exceeds %d bytes", lineNo, readMaxLineBytes)
}

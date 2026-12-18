// Package envmerge provides byte-preserving managed-block merging for dotenv
// files and lightweight, zero-config project stack detection.
package envmerge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/koshou9/treelane/internal/fsutil"
)

const (
	// BeginMarker marks the start of the treelane-managed block.
	BeginMarker = "# >>> treelane managed (auto-generated, do not edit) >>>"
	// EndMarker marks the end of the treelane-managed block.
	EndMarker = "# <<< treelane managed <<<"
)

// KV represents a single environment variable entry in the managed block.
type KV struct {
	Key   string
	Value string
}

type lineSpan struct {
	start   int // inclusive byte offset of line start
	textEnd int // exclusive byte offset before line ending (\r\n or \n)
	end     int // exclusive byte offset after line ending (len(data) if none)
}

// FormatBlock renders vars wrapped by BeginMarker and EndMarker using eol.
// An empty eol defaults to "\n". Every line, including EndMarker, ends with eol.
func FormatBlock(vars []KV, eol string) string {
	if eol == "" {
		eol = "\n"
	}
	var b strings.Builder
	b.WriteString(BeginMarker)
	b.WriteString(eol)
	for _, kv := range vars {
		b.WriteString(kv.Key)
		b.WriteByte('=')
		b.WriteString(kv.Value)
		b.WriteString(eol)
	}
	b.WriteString(EndMarker)
	b.WriteString(eol)
	return b.String()
}

// MergeVars atomically creates or updates the treelane-managed block in path.
//
// If path does not exist, parent directories are created and the file is
// written with mode 0600. If path exists, its permissions, line endings
// ("\r\n" vs "\n"), and every byte outside the managed block are preserved.
// Corrupted markers (missing pair, reversed order, or duplicate markers)
// return an error without modifying the file.
func MergeVars(path string, vars []KV) error {
	if path == "" {
		return errors.New("envmerge: path cannot be empty")
	}
	for _, kv := range vars {
		if kv.Key == "" {
			return errors.New("envmerge: variable key cannot be empty")
		}
		if strings.ContainsAny(kv.Key, "=\r\n") {
			return fmt.Errorf("envmerge: invalid key %q: must not contain '=', CR, or LF", kv.Key)
		}
		if strings.ContainsAny(kv.Value, "\r\n") {
			return fmt.Errorf("envmerge: invalid value for key %q: must not contain CR or LF", kv.Key)
		}
	}

	canonicalPath, err := fsutil.CanonicalPath(path)
	if err != nil {
		return fmt.Errorf("envmerge: canonicalize %s: %w", path, err)
	}

	return fsutil.WithFileLock(context.Background(), fsutil.TempLockPath("treelane-env", canonicalPath), 15*time.Second, func() error {
		f, err := os.Open(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("envmerge: open %s: %w", path, err)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return fmt.Errorf("envmerge: create parent dir for %s: %w", path, err)
			}
			content := []byte(FormatBlock(vars, "\n"))
			if err := fsutil.WriteFileAtomic(path, content, 0o600); err != nil {
				return fmt.Errorf("envmerge: %w", err)
			}
			return nil
		}
		defer f.Close()

		info, err := f.Stat()
		if err != nil {
			return fmt.Errorf("envmerge: stat %s: %w", path, err)
		}
		if info.IsDir() {
			return fmt.Errorf("envmerge: %s is a directory", path)
		}

		perm := info.Mode().Perm()
		data, err := io.ReadAll(f)
		if err != nil {
			return fmt.Errorf("envmerge: read %s: %w", path, err)
		}

		eol := detectEOL(data)
		lines := scanLines(data)
		beginIdx, endIdx, found, err := locateManagedBlock(data, lines)
		if err != nil {
			return fmt.Errorf("envmerge: %s: %w", path, err)
		}

		block := FormatBlock(vars, eol)
		var out []byte
		if found {
			prefix := data[:lines[beginIdx].start]
			suffix := data[lines[endIdx].end:]
			out = make([]byte, 0, len(prefix)+len(block)+len(suffix))
			out = append(out, prefix...)
			out = append(out, block...)
			out = append(out, suffix...)
		} else {
			sep := appendSeparator(data, lines, eol)
			out = make([]byte, 0, len(data)+len(sep)+len(block))
			out = append(out, data...)
			out = append(out, sep...)
			out = append(out, block...)
		}

		if err := fsutil.WriteFileAtomic(path, out, perm); err != nil {
			return fmt.Errorf("envmerge: %w", err)
		}
		return nil
	})
}

// RemoveBlock atomically removes only the treelane-managed block (and the
// single empty separator line preceding it, when present after earlier content)
// from path. It returns (false, nil) if path does not exist or contains no
// managed block. Corrupted markers return an error without modifying path.
func RemoveBlock(path string) (bool, error) {
	if path == "" {
		return false, errors.New("envmerge: path cannot be empty")
	}

	canonicalPath, err := fsutil.CanonicalPath(path)
	if err != nil {
		return false, fmt.Errorf("envmerge: canonicalize %s: %w", path, err)
	}

	var removed bool
	err = fsutil.WithFileLock(context.Background(), fsutil.TempLockPath("treelane-env", canonicalPath), 15*time.Second, func() error {
		f, err := os.Open(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("envmerge: open %s: %w", path, err)
		}
		defer f.Close()

		info, err := f.Stat()
		if err != nil {
			return fmt.Errorf("envmerge: stat %s: %w", path, err)
		}
		if info.IsDir() {
			return fmt.Errorf("envmerge: %s is a directory", path)
		}

		perm := info.Mode().Perm()
		data, err := io.ReadAll(f)
		if err != nil {
			return fmt.Errorf("envmerge: read %s: %w", path, err)
		}

		lines := scanLines(data)
		beginIdx, endIdx, found, err := locateManagedBlock(data, lines)
		if err != nil {
			return fmt.Errorf("envmerge: %s: %w", path, err)
		}
		if !found {
			return nil
		}

		cutStart := lines[beginIdx].start
		if beginIdx > 1 {
			prev := lines[beginIdx-1]
			// Only remove a truly empty blank line added as a separator before the block.
			if prev.start == prev.textEnd {
				cutStart = prev.start
			}
		}
		cutEnd := lines[endIdx].end

		out := make([]byte, 0, cutStart+(len(data)-cutEnd))
		out = append(out, data[:cutStart]...)
		out = append(out, data[cutEnd:]...)

		if err := fsutil.WriteFileAtomic(path, out, perm); err != nil {
			return fmt.Errorf("envmerge: %w", err)
		}
		removed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return removed, nil
}

func scanLines(data []byte) []lineSpan {
	if len(data) == 0 {
		return nil
	}
	var lines []lineSpan
	start := 0
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' {
			textEnd := i
			if i > start && data[i-1] == '\r' {
				textEnd = i - 1
			}
			lines = append(lines, lineSpan{
				start:   start,
				textEnd: textEnd,
				end:     i + 1,
			})
			start = i + 1
		}
	}
	if start < len(data) {
		lines = append(lines, lineSpan{
			start:   start,
			textEnd: len(data),
			end:     len(data),
		})
	}
	return lines
}

func detectEOL(data []byte) string {
	crlf := bytes.Count(data, []byte("\r\n"))
	if crlf == 0 {
		return "\n"
	}
	lf := bytes.Count(data, []byte("\n")) - crlf
	if crlf >= lf {
		return "\r\n"
	}
	return "\n"
}

func locateManagedBlock(data []byte, lines []lineSpan) (beginIdx, endIdx int, found bool, err error) {
	var begins, ends []int
	beginBytes := []byte(BeginMarker)
	endBytes := []byte(EndMarker)
	for i, l := range lines {
		content := data[l.start:l.textEnd]
		switch {
		case bytes.Equal(content, beginBytes):
			begins = append(begins, i)
		case bytes.Equal(content, endBytes):
			ends = append(ends, i)
		}
	}

	if len(begins) == 0 && len(ends) == 0 {
		return 0, 0, false, nil
	}
	if len(begins) > 1 || len(ends) > 1 {
		return 0, 0, false, fmt.Errorf(
			"corrupted managed block: found %d begin marker(s) and %d end marker(s)",
			len(begins), len(ends),
		)
	}
	if len(begins) == 1 && len(ends) == 0 {
		return 0, 0, false, fmt.Errorf(
			"corrupted managed block: unclosed begin marker at line %d (missing end marker)",
			begins[0]+1,
		)
	}
	if len(begins) == 0 && len(ends) == 1 {
		return 0, 0, false, fmt.Errorf(
			"corrupted managed block: orphan end marker at line %d (missing begin marker)",
			ends[0]+1,
		)
	}
	if ends[0] < begins[0] {
		return 0, 0, false, fmt.Errorf(
			"corrupted managed block: end marker at line %d precedes begin marker at line %d",
			ends[0]+1, begins[0]+1,
		)
	}
	return begins[0], ends[0], true, nil
}

func appendSeparator(data []byte, lines []lineSpan, eol string) string {
	if len(data) == 0 {
		return ""
	}
	last := lines[len(lines)-1]
	// Last line lacks a trailing newline: terminate it, then emit a blank separator line.
	if last.end == last.textEnd {
		return eol + eol
	}
	// File already ends with an empty line: avoid doubling blank lines.
	if last.start == last.textEnd {
		return ""
	}
	return eol
}

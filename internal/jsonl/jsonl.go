// Package jsonl reads JSON-lines files that another process is still appending to: complete lines
// only (a file being written can end in a partial line), from where the previous read stopped.
package jsonl

import (
	"bytes"
	"errors"
	"io"
	"os"
)

// maxLine caps one buffered line; a longer one is skipped rather than held in memory.
const maxLine = 64 << 20

// Tailer returns the complete lines appended to a file since the previous call.
type Tailer struct {
	Path string
	// Limit, when above the offset, makes the next Next stop at that file position (a line boundary
	// the caller knows), then it is cleared.
	Limit int64
	// OnReset, when set, is called when reading starts over (before the first line of the new file),
	// so a caller folding the lines can drop what it folded.
	OnReset func()
	offset  int64
	partial []byte
	skip    bool // inside an over-long line, dropping bytes until its newline
	size    int64
	modTime int64
	file    os.FileInfo // identity of the file read so far
}

// Offset is the file position up to which lines were returned or buffered.
func (t *Tailer) Offset() int64 { return t.offset }

// Next reads what was appended and returns the complete lines (without "\n"). A file that shrank was
// replaced or truncated: reading starts over and reset is true.
func (t *Tailer) Next() (lines [][]byte, reset bool, err error) {
	reset, err = t.Each(func(line []byte) { lines = append(lines, line) })
	return lines, reset, err
}

// Each is Next without collecting: fn gets each complete line as it is read, so a large file is
// scanned in constant memory. fn must not keep the slice past the call unless it copies it.
func (t *Tailer) Each(fn func(line []byte)) (reset bool, err error) {
	fi, err := os.Stat(t.Path)
	if err != nil {
		return false, err
	}
	// A file that shrank, or another file under the same name (replaced by a rename), starts over.
	if fi.Size() < t.offset || (t.file != nil && !os.SameFile(fi, t.file)) {
		t.offset, t.partial, t.skip, reset = 0, nil, false, true
		if t.OnReset != nil {
			t.OnReset()
		}
	}
	t.file = fi
	if fi.Size() == t.offset && fi.ModTime().UnixNano() == t.modTime {
		return reset, nil
	}
	t.size, t.modTime = fi.Size(), fi.ModTime().UnixNano()
	f, err := os.Open(t.Path)
	if err != nil {
		return reset, err
	}
	defer f.Close()
	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		return reset, err
	}
	buf := make([]byte, 256<<10)
	for {
		chunk := buf
		if t.Limit > t.offset && t.Limit-t.offset < int64(len(chunk)) {
			chunk = buf[:t.Limit-t.offset]
		}
		n, rerr := f.Read(chunk)
		if n > 0 {
			t.offset += int64(n)
			t.split(chunk[:n], fn)
		}
		if t.Limit > 0 && t.offset >= t.Limit {
			t.Limit = 0
			break
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return reset, rerr
		}
	}
	return reset, nil
}

func (t *Tailer) split(chunk []byte, fn func([]byte)) {
	for len(chunk) > 0 {
		i := bytes.IndexByte(chunk, '\n')
		if i < 0 {
			if !t.skip {
				t.partial = append(t.partial, chunk...)
				if len(t.partial) > maxLine {
					t.partial, t.skip = nil, true
				}
			}
			return
		}
		if t.skip {
			t.skip = false
		} else {
			line := append(t.partial, chunk[:i]...)
			t.partial = nil
			if line = bytes.TrimSpace(line); len(line) > 0 {
				fn(line)
			}
		}
		chunk = chunk[i+1:]
	}
}

// ReadHead returns up to max bytes from the start of a file, cut after the last complete line.
func ReadHead(path string, n int) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	got, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	buf = buf[:got]
	if got == n {
		if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
			buf = buf[:i]
		}
	}
	return splitLines(buf), nil
}

// ReadTail returns the complete lines in the last max bytes of a file (the first, cut line is dropped
// unless the whole file fits).
func ReadTail(path string, n int64) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	start := max(0, fi.Size()-n)
	buf := make([]byte, fi.Size()-start)
	if _, err := f.ReadAt(buf, start); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if start > 0 {
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			buf = buf[i+1:]
		}
	}
	// A partial last line (still being written) is not a record yet.
	if i := bytes.LastIndexByte(buf, '\n'); i >= 0 && i < len(buf)-1 {
		buf = buf[:i]
	}
	return splitLines(buf), nil
}

func splitLines(buf []byte) [][]byte {
	var out [][]byte
	for line := range bytes.SplitSeq(buf, []byte{'\n'}) {
		if line = bytes.TrimSpace(line); len(line) > 0 {
			out = append(out, line)
		}
	}
	return out
}

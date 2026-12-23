package runtime

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// SegmentWriter writes a logical byte stream into rotating segment files.
// Segment 0 is basePath, segment N>0 is basePath + ".N". Every closed segment
// is exactly segmentSize bytes, which lets readers map logical byte offsets to
// (segment, offset) deterministically. Once maxSize bytes have been written,
// further output is discarded and the writer reports Truncated() == true.
type SegmentWriter struct {
	mu          sync.Mutex
	basePath    string
	segmentSize int64
	maxSize     int64
	written     int64
	segIndex    int
	cur         *os.File
	curSize     int64
	truncated   bool
	closed      bool
}

// NewSegmentWriter creates a writer. Existing segment files are truncated.
func NewSegmentWriter(basePath string, segmentSize, maxSize int64) (*SegmentWriter, error) {
	if segmentSize <= 0 {
		segmentSize = 1 << 20
	}
	if maxSize <= 0 {
		maxSize = 10 << 20
	}
	if err := os.MkdirAll(filepath.Dir(basePath), 0o700); err != nil {
		return nil, err
	}
	w := &SegmentWriter{basePath: basePath, segmentSize: segmentSize, maxSize: maxSize}
	if err := w.openSegment(0); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *SegmentWriter) segmentPath(index int) string {
	if index == 0 {
		return w.basePath
	}
	return fmt.Sprintf("%s.%d", w.basePath, index)
}

func (w *SegmentWriter) openSegment(index int) error {
	f, err := os.OpenFile(w.segmentPath(index), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	w.cur = f
	w.segIndex = index
	w.curSize = 0
	return nil
}

// Write appends p, rotating segments and enforcing the max size cap. It always
// reports len(p) so callers such as io.Copy do not treat truncation as an I/O
// error.
func (w *SegmentWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	total := len(p)
	if total == 0 {
		return 0, nil
	}
	remaining := w.maxSize - w.written
	if remaining <= 0 {
		w.truncated = true
		return total, nil
	}
	toWrite := int64(total)
	if toWrite > remaining {
		toWrite = remaining
		w.truncated = true
	}
	data := p[:toWrite]
	for len(data) > 0 {
		if w.cur == nil || w.curSize >= w.segmentSize {
			if w.cur != nil {
				if err := w.cur.Close(); err != nil {
					return total, err
				}
				w.cur = nil
			}
			if err := w.openSegment(w.segIndex + 1); err != nil {
				return total, err
			}
		}
		space := w.segmentSize - w.curSize
		chunk := data
		if int64(len(chunk)) > space {
			chunk = chunk[:space]
		}
		n, err := w.cur.Write(chunk)
		w.curSize += int64(n)
		w.written += int64(n)
		data = data[n:]
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// Truncated reports whether output was dropped because of the size cap.
func (w *SegmentWriter) Truncated() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.truncated
}

// Size returns the number of bytes retained.
func (w *SegmentWriter) Size() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.written
}

// Close closes the active segment file.
func (w *SegmentWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if w.cur != nil {
		err := w.cur.Close()
		w.cur = nil
		return err
	}
	return nil
}

// OutputReader reads a logical stream from rotating segment files.
type OutputReader struct {
	basePath    string
	segmentSize int64
}

// NewOutputReader creates a reader for the given base file.
func NewOutputReader(basePath string, segmentSize int64) *OutputReader {
	if segmentSize <= 0 {
		segmentSize = 1 << 20
	}
	return &OutputReader{basePath: basePath, segmentSize: segmentSize}
}

func (r *OutputReader) segmentPath(index int) string {
	if index == 0 {
		return r.basePath
	}
	return fmt.Sprintf("%s.%d", r.basePath, index)
}

// Size returns the total retained bytes across all segments.
func (r *OutputReader) Size() (int64, error) {
	var total int64
	for i := 0; ; i++ {
		info, err := os.Stat(r.segmentPath(i))
		if err != nil {
			if os.IsNotExist(err) {
				break
			}
			return total, err
		}
		total += info.Size()
		if info.Size() < r.segmentSize {
			break
		}
	}
	return total, nil
}

// Read returns up to limit bytes starting at the logical byte offset, the next
// offset, and the total stream size. Offsets beyond the current size are
// clamped to the size.
func (r *OutputReader) Read(offset, limit int64) (data []byte, next int64, total int64, err error) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 64 << 10
	}
	total, err = r.Size()
	if err != nil {
		return nil, offset, 0, err
	}
	if offset > total {
		offset = total
	}
	pos := offset
	var buf []byte
	remaining := limit
	for remaining > 0 && pos < total {
		idx := int(pos / r.segmentSize)
		within := pos % r.segmentSize
		f, err := os.Open(r.segmentPath(idx))
		if err != nil {
			if os.IsNotExist(err) {
				break
			}
			return nil, pos, total, err
		}
		if _, err := f.Seek(within, io.SeekStart); err != nil {
			f.Close()
			return nil, pos, total, err
		}
		want := remaining
		if avail := r.segmentSize - within; want > avail {
			want = avail
		}
		if avail := total - pos; want > avail {
			want = avail
		}
		chunk := make([]byte, want)
		n, readErr := io.ReadFull(f, chunk)
		f.Close()
		if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
			return nil, pos, total, readErr
		}
		if n == 0 {
			break
		}
		buf = append(buf, chunk[:n]...)
		pos += int64(n)
		remaining -= int64(n)
	}
	return buf, pos, total, nil
}

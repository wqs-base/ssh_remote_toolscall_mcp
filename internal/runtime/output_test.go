package runtime

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSegmentWriterRotatesAndCaps(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "stdout.log")
	w, err := NewSegmentWriter(base, 1000, 5000)
	require.NoError(t, err)

	data := bytes.Repeat([]byte("0123456789"), 350) // 3500 bytes
	n, err := w.Write(data)
	require.NoError(t, err)
	require.Equal(t, len(data), n)
	require.False(t, w.Truncated())
	require.Equal(t, int64(3500), w.Size())
	require.NoError(t, w.Close())

	// 3 full segments + one partial segment.
	for _, tc := range []struct {
		name string
		size int64
	}{
		{"stdout.log", 1000},
		{"stdout.log.1", 1000},
		{"stdout.log.2", 1000},
		{"stdout.log.3", 500},
	} {
		info, err := os.Stat(filepath.Join(dir, tc.name))
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.size, info.Size(), tc.name)
	}
	_, err = os.Stat(filepath.Join(dir, "stdout.log.4"))
	require.True(t, os.IsNotExist(err))

	reader := NewOutputReader(base, 1000)
	total, err := reader.Size()
	require.NoError(t, err)
	require.Equal(t, int64(3500), total)

	// Read across the first segment boundary.
	got, next, total, err := reader.Read(950, 100)
	require.NoError(t, err)
	require.Equal(t, int64(1050), next)
	require.Equal(t, int64(3500), total)
	require.Len(t, got, 100)
	expected := strings.Repeat("0123456789", 350)[950:1050]
	require.Equal(t, expected, string(got))

	// Read near the end.
	got, next, _, err = reader.Read(3400, 1000)
	require.NoError(t, err)
	require.Equal(t, int64(3500), next)
	require.Len(t, got, 100)

	// Offset beyond the end is clamped.
	got, next, _, err = reader.Read(99999, 10)
	require.NoError(t, err)
	require.Empty(t, got)
	require.Equal(t, int64(3500), next)
}

func TestSegmentWriterTruncatesAtMaxSize(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "stderr.log")
	w, err := NewSegmentWriter(base, 1000, 2200)
	require.NoError(t, err)
	chunk := bytes.Repeat([]byte("a"), 800)
	for i := 0; i < 5; i++ {
		n, err := w.Write(chunk)
		require.NoError(t, err)
		require.Equal(t, 800, n)
	}
	require.True(t, w.Truncated())
	require.Equal(t, int64(2200), w.Size())
	require.NoError(t, w.Close())

	info0, err := os.Stat(base)
	require.NoError(t, err)
	require.Equal(t, int64(1000), info0.Size())
	info1, err := os.Stat(base + ".1")
	require.NoError(t, err)
	require.Equal(t, int64(1000), info1.Size())
	info2, err := os.Stat(base + ".2")
	require.NoError(t, err)
	require.Equal(t, int64(200), info2.Size())

	reader := NewOutputReader(base, 1000)
	got, next, total, err := reader.Read(0, 5000)
	require.NoError(t, err)
	require.Equal(t, int64(2200), total)
	require.Equal(t, int64(2200), next)
	require.Len(t, got, 2200)
	require.Equal(t, strings.Repeat("a", 2200), string(got))
}

func TestOutputReaderMissingFile(t *testing.T) {
	reader := NewOutputReader(filepath.Join(t.TempDir(), "missing.log"), 100)
	size, err := reader.Size()
	require.NoError(t, err)
	require.Equal(t, int64(0), size)
	data, next, total, err := reader.Read(0, 10)
	require.NoError(t, err)
	require.Empty(t, data)
	require.Equal(t, int64(0), next)
	require.Equal(t, int64(0), total)
}

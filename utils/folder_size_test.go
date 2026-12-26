package utils

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMeasureFolderCountsWhatZipToWriterReads(t *testing.T) {
	t.Parallel()
	outside := filepath.Join(t.TempDir(), "linked.txt")
	require.NoError(t, os.WriteFile(outside, []byte("0123456789"), 0600))
	folder := filepath.Join(t.TempDir(), "site")
	require.NoError(t, os.MkdirAll(filepath.Join(folder, "sub", "empty"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(folder, "a.txt"), []byte("abc"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(folder, "sub", "b.txt"), []byte("defg"), 0600))
	if err := os.Symlink(outside, filepath.Join(folder, "link.txt")); err != nil {
		t.Skipf("cannot create a link: %v", err)
	}

	got, err := MeasureFolder(folder, func(FolderSize) bool { return false })
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, ZipToWriter(folder, &buf))
	archive, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	require.NoError(t, err)
	var want FolderSize
	for _, entry := range archive.File {
		want.Entries++
		if entry.FileInfo().IsDir() {
			continue
		}
		r, err := entry.Open()
		require.NoError(t, err)
		n, err := io.Copy(io.Discard, r)
		require.NoError(t, err)
		want.Bytes += n
	}
	assert.Equal(t, want, got)
	assert.Equal(t, FolderSize{Bytes: 17, Entries: 5}, got)
}

func TestMeasureFolderStopsOnceTooBig(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	for _, name := range []string{"a", "b", "c", "d"} {
		require.NoError(t, os.WriteFile(filepath.Join(folder, name), []byte("x"), 0600))
	}

	got, err := MeasureFolder(folder, func(s FolderSize) bool { return s.Entries > 1 })

	require.NoError(t, err)
	assert.Equal(t, FolderSize{Bytes: 2, Entries: 2}, got)
}

func TestFreeDiskSpace(t *testing.T) {
	t.Parallel()
	free, err := FreeDiskSpace(t.TempDir())
	require.NoError(t, err)
	assert.Positive(t, free)

	_, err = FreeDiskSpace(filepath.Join(t.TempDir(), "none"))
	assert.Error(t, err)
}

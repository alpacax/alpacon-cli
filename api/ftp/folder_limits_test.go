package ftp

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/require"
)

func TestCheckFolderLimits(t *testing.T) {
	t.Parallel()
	sparse := func(t *testing.T, size int64) string {
		t.Helper()
		dir := t.TempDir()
		f, err := os.Create(filepath.Join(dir, "data.bin"))
		require.NoError(t, err)
		require.NoError(t, f.Truncate(size))
		require.NoError(t, f.Close())
		return dir
	}
	free := func(n uint64, err error) func(string) (uint64, error) {
		return func(string) (uint64, error) { return n, err }
	}
	small, medium, over, crowded := sparse(t, 10), sparse(t, 60<<20), sparse(t, 70<<20+1), sparse(t, 1)
	for _, name := range []string{"a", "b", "c"} {
		require.NoError(t, os.WriteFile(filepath.Join(crowded, name), nil, 0600))
	}
	limit := utils.FolderSize{Bytes: 70 << 20, Entries: 3}
	for _, tc := range []struct {
		name    string
		folders []string
		free    func(string) (uint64, error)
		message string
	}{
		{"small folder ignores free space", []string{small}, free(0, nil), ""},
		{"room left", []string{medium, medium}, free(120<<20, nil), ""},
		{"archives of a batch add up", []string{medium, medium}, free(120<<20-1, nil), "has 125829119 bytes free"},
		{"free space unreadable", []string{medium, medium}, free(0, errors.New("unsupported")), ""},
		{"more bytes than the server extracts", []string{over}, free(1<<40, nil), "holds more than 0 GiB (73400320 bytes)"},
		{"more entries than the server extracts", []string{crowded}, free(1<<40, nil), "holds more than 3 files and folders"},
		{"missing folder is left to archiving", []string{filepath.Join(small, "none")}, free(0, nil), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := checkFolderLimits(tc.folders, limit, tc.free)
			if tc.message == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.message)
		})
	}
}

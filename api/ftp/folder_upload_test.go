package ftp

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A single create needs the archive digest. A bulk create only needs names.
func TestUploadFolder_OnlySingleUploadsZipBeforeCreate(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder this process cannot read")
	}
	// Listable at the top, so the up-front check passes, but not below it.
	folder := t.TempDir()
	inner := filepath.Join(folder, "inner")
	require.NoError(t, os.Mkdir(inner, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(inner, "f"), []byte("x"), 0o600))
	require.NoError(t, os.Chmod(inner, 0o000))
	t.Cleanup(func() { _ = os.Chmod(inner, 0o700) })

	for name, src := range map[string][]string{"single": {folder}, "bulk": {folder, folder}} {
		t.Run(name, func(t *testing.T) {
			ac := &client.AlpaconClient{
				BaseURL:       testutil.StubBaseURL,
				WorkspaceName: "my-workspace",
				HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
					if r.Method == http.MethodPost {
						if len(src) == 1 {
							t.Error("created an upload before preparing its ZIP")
						}
						return http.StatusForbidden, mfaRefusal
					}
					return http.StatusOK, `{"count": 1, "results": [{"id": "srv-id", "name": "my-server"}]}`
				}),
			}

			_, err := UploadFolder(ac, src, "my-server:/tmp/", "", "", false, "")

			require.Error(t, err)
			if len(src) == 1 {
				assert.ErrorIs(t, err, os.ErrPermission)
				return
			}
			assert.Equal(t, utils.AuthMFARequired, utils.StructuredErrorCode(err), "the refusal, not a zip failure: %v", err)
		})
	}
}

func TestUploadFolder_UnavailableFolderSendsNoCreate(t *testing.T) {
	tests := []struct {
		name   string
		folder func(*testing.T) string
		want   string
	}{
		{
			name: "missing folder",
			folder: func(t *testing.T) string {
				t.Helper()
				return filepath.Join(t.TempDir(), "nope")
			},
			want: "no such file or directory",
		},
		{
			name:   "unreadable folder",
			folder: unreadableUploadFolder,
			want:   "permission denied",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			folder := tt.folder(t)
			var posts atomic.Int32
			ac := &client.AlpaconClient{
				BaseURL:       testutil.StubBaseURL,
				WorkspaceName: "my-workspace",
				HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
					if r.Method == http.MethodPost {
						posts.Add(1)
					}
					return http.StatusOK, `{"count": 1, "results": [{"id": "srv-id", "name": "my-server"}]}`
				}),
			}

			_, err := UploadFolder(ac, []string{folder}, "my-server:/tmp/", "", "", false, "")

			require.ErrorContains(t, err, tt.want)
			assert.Zero(t, posts.Load())
		})
	}
}

func unreadableUploadFolder(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder this process cannot read")
	}
	folder := filepath.Join(t.TempDir(), "locked")
	require.NoError(t, os.Mkdir(folder, 0o700))
	require.NoError(t, os.Chmod(folder, 0o000))
	t.Cleanup(func() { _ = os.Chmod(folder, 0o700) })
	return folder
}

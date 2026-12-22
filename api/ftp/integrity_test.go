package ftp

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDownloadIntegrity(t *testing.T) {
	t.Parallel()
	f := readDownloads(t)
	const abc = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	for _, tc := range []struct {
		name, status, body string
		mismatch           bool
	}{
		{"verified empty", string(f.Statuses[1]), "", false},
		{"verified match", `{"success":true,"integrity":"verified","size":3,"sha256":"` + abc + `"}`, "abc", false},
		{"size only", `{"success":true,"integrity":"verified","size":0,"sha256":null}`, "abc", true},
		{"short body", `{"success":true,"integrity":"verified","size":4}`, "abc", true},
		{"digest only", `{"success":true,"integrity":"verified","size":null,"sha256":"` + abc + `"}`, "abd", true},
		{"wrong size with matching digest", `{"success":true,"integrity":"verified","size":2,"sha256":"` + abc + `"}`, "abc", true},
		{"wrong digest with matching size", `{"success":true,"integrity":"verified","size":3,"sha256":"` + abc + `"}`, "abd", true},
		{"no evidence", `{"success":true,"integrity":"verified","size":null,"sha256":null}`, "abc", false},
		{"unverified", `{"success":true,"integrity":"unverified","size":0,"sha256":"` + abc + `"}`, "abd", false},
		{"old status", string(f.Released.Status), "abc", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "file")
			original := []byte("original\x00\xff")
			require.NoError(t, os.WriteFile(path, original, 0600))
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
				switch r.URL.Path {
				case downloadAPIURL + fixtureID + "/status/":
					return 200, tc.status
				case f.Mint.Request.Path:
					return 200, string(f.Mint.Response.Body)
				case "/bucket/fixture/abc.txt":
					return 200, tc.body
				default:
					t.Error("unexpected request")
					return 400, ""
				}
			})}
			create := fmt.Appendf(nil, `{"id":%q,%s`, fixtureID, f.Download[1:])
			_, result, err := completeSingleDownload(ac, "srv", create, remoteFile{name: "file"}, path, false)
			data, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			if tc.mismatch {
				assert.Equal(t, original, data)
				assert.Equal(t, TransferFailed, result.Status)
				assert.NotContains(t, result.Message, "failed to write file")
				require.ErrorContains(t, err, fixtureID)
				assert.Contains(t, err.Error(), "alpacon cp")
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.body, string(data))
			}
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Len(t, files, 1)
		})
	}
}

func TestArchiveIntegrityBeforeExtraction(t *testing.T) {
	t.Parallel()
	archive := createTestZip(t, map[string]string{"existing": "replacement", "new": "added"})
	for _, tc := range []struct {
		name           string
		bulk, mismatch bool
	}{
		{"folder mismatch", false, true}, {"bulk mismatch", true, true},
		{"folder match", false, false}, {"bulk match", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "existing")
			require.NoError(t, os.WriteFile(path, []byte("original"), 0600))
			digest := sha256.Sum256(archive)
			if tc.mismatch {
				digest[0] ^= 1
			}
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
				switch r.URL.Path {
				case downloadAPIURL + "zip-id/status/":
					return 200, fmt.Sprintf(`{"success":true,"integrity":"verified","size":%d,"sha256":"%x"}`, len(archive), digest)
				case "/archive":
					return 200, string(archive)
				default:
					t.Error("unexpected request")
					return 400, ""
				}
			})}
			create := []byte(`{"id":"zip-id","download_url":"https://files.example/archive"}`)
			var err error
			if tc.bulk {
				_, err = completeBulkDownload(ac, "srv", create, dir)
			} else {
				_, _, err = completeSingleDownload(ac, "srv", create, remoteFile{name: "folder"}, dir, true)
			}
			data, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			if tc.mismatch {
				assert.Equal(t, "original", string(data))
				files, readErr := os.ReadDir(dir)
				require.NoError(t, readErr)
				assert.Len(t, files, 1)
				require.ErrorContains(t, err, "zip-id")
				assert.Contains(t, err.Error(), "alpacon cp")
			} else {
				require.NoError(t, err)
				assert.Equal(t, "replacement", string(data))
				assert.FileExists(t, filepath.Join(dir, "new"))
			}
		})
	}
}

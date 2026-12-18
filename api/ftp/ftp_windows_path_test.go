package ftp

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	unsupportedTransferPath = regexp.MustCompile(`^[A-Za-z]:|^/[A-Za-z]:[^/]`)
	refusedTransferPath     = regexp.MustCompile(`\\|^//|.//|(^|/)\.\.?(/|$)|[\x00-\x1f\x7f-\x{9f}]`)
)

func uploadCaptureServer(t *testing.T, platform string, got *UploadRequest, creates *atomic.Int32) *client.AlpaconClient {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/api/servers/servers"):
			_ = json.NewEncoder(w).Encode(api.ListResponse[server.ServerDetails]{
				Count:   1,
				Results: []server.ServerDetails{{ID: "srv-123", Name: "win-server", Platform: platform}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/uploads/":
			creates.Add(1)
			_ = json.NewDecoder(r.Body).Decode(got)
			if refusedTransferPath.MatchString(got.Path) || unsupportedTransferPath.MatchString(got.Path) || refusedTransferPath.MatchString(got.Name) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":"webftp_invalid_path"}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(UploadResponse{ID: "upload-1", Name: got.Name, UploadURL: "http://" + testutil.StorageHost(r.Host) + "/s3/file"})
		case r.Method == http.MethodPut && r.URL.Path == "/s3/file":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/status/"):
			_ = json.NewEncoder(w).Encode(TransferStatusResponse{Success: new(true)})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/upload"):
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(ts.Close)
	return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
}

func writeLocalFile(t *testing.T, name string) string {
	t.Helper()
	localFile := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(localFile, []byte("edited"), 0600))
	return localFile
}

func TestUploadLocalFileAsSplitsTheRemotePathByTheServerRules(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		platform   string
		remotePath string
		wantName   string
		wantPath   string
		refused    bool
	}{
		{name: "windows drive backslash path", platform: "windows", remotePath: `C:\Users\alice\report.txt`, wantName: "report.txt", wantPath: "/C:/Users/alice/"},
		{name: "windows drive forward slash path", platform: "windows", remotePath: "C:/Users/alice/report.txt", wantName: "report.txt", wantPath: "/C:/Users/alice/"},
		{name: "windows drive root file", platform: "windows", remotePath: `C:\report.txt`, wantName: "report.txt", wantPath: "/C:/"},
		{name: "windows rooted path without a drive", platform: "windows", remotePath: "/opt/run.sh", wantName: "run.sh", wantPath: "/opt/"},
		{name: "windows root file without a drive", platform: "windows", remotePath: `\report.txt`, wantName: "report.txt", wantPath: "/"},
		{name: "windows relative path", platform: "windows", remotePath: `Documents\report.txt`, wantName: "report.txt", wantPath: "Documents/"},
		{name: "windows current directory", platform: "windows", remotePath: `.\report.txt`, wantName: "report.txt", wantPath: ""},
		{name: "windows bare name", platform: "windows", remotePath: "report.txt", wantName: "report.txt", wantPath: ""},
		{name: "windows home path", platform: "windows", remotePath: `~\Documents\report.txt`, wantName: "report.txt", wantPath: "~/Documents/"},
		{name: "windows unc path", platform: "windows", remotePath: `\\fileserver\share\docs\report.txt`, wantName: "report.txt", wantPath: "//fileserver/share/docs/", refused: true},
		{name: "linux path", platform: "debian", remotePath: "/etc/app.conf", wantName: "app.conf", wantPath: "/etc/"},
		{name: "linux current directory", platform: "debian", remotePath: "./app.conf", wantName: "app.conf", wantPath: ""},
		{name: "windows parent of the home", platform: "windows", remotePath: `~\..\report.txt`, wantName: "report.txt", wantPath: "~/../", refused: true},
		{name: "windows drive path in wire form", platform: "windows", remotePath: "/C:/Users/report.txt", wantName: "report.txt", wantPath: "/C:/Users/"},
		{name: "linux parent of the home", platform: "debian", remotePath: "~/../app.conf", wantName: "app.conf", wantPath: "~/../", refused: true},
		{name: "linux directory that cancels out", platform: "debian", remotePath: "etc/../app.conf", wantName: "app.conf", wantPath: ""},
		{name: "linux absolute directory holding a parent element", platform: "debian", remotePath: "/srv/../etc/app.conf", wantName: "app.conf", wantPath: "/etc/"},
		{name: "windows drive directory holding a parent element", platform: "windows", remotePath: `C:\Users\..\Public\report.txt`, wantName: "report.txt", wantPath: "/C:/Public/"},
		{name: "windows parent element at a drive root", platform: "windows", remotePath: `/D:\..\report.ps1`, wantName: "report.ps1", wantPath: "/D:/"},
		{name: "windows drive behind a backslash", platform: "windows", remotePath: `\C:\Users\report.txt`, wantName: "report.txt", wantPath: "/C:/Users/"},
		{name: "linux directory holding a current element", platform: "debian", remotePath: "/srv/./scripts/report.sh", wantName: "report.sh", wantPath: "/srv/scripts/"},
		{name: "linux directory behind a doubled leading slash", platform: "debian", remotePath: "//srv/scripts/report.sh", wantName: "report.sh", wantPath: "/srv/scripts/"},
		{name: "windows directory holding a current element", platform: "windows", remotePath: `C:\srv\.\scripts\report.ps1`, wantName: "report.ps1", wantPath: "/C:/srv/scripts/"},
		{name: "linux sibling of the home", platform: "debian", remotePath: "~/../shared/app.conf", wantName: "app.conf", wantPath: "~/../shared/", refused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got UploadRequest
			var creates atomic.Int32
			ac := uploadCaptureServer(t, tt.platform, &got, &creates)

			err := UploadLocalFileAs(ac, writeLocalFile(t, ".alpacon-edit-random"), "win-server", tt.remotePath, "alice", "", "")

			if tt.refused {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantName, got.Name)
			assert.Equal(t, tt.wantPath, got.Path)
		})
	}
}

func TestUploadLocalFileAsRefusesARemotePathThatNamesNoFile(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		platform   string
		remotePath string
		wantErr    string
	}{
		{name: "linux empty path", platform: "debian", remotePath: "", wantErr: "file name"},
		{name: "linux parent element", platform: "debian", remotePath: "/tmp/..", wantErr: "file name"},
		{name: "linux trailing slash", platform: "debian", remotePath: "/tmp/app.conf/", wantErr: "file name"},
		{name: "linux name holding a backslash", platform: "debian", remotePath: `/tmp/..\saved`, wantErr: "file name"},
		{name: "windows empty path", platform: "windows", remotePath: "", wantErr: "file name"},
		{name: "windows parent element", platform: "windows", remotePath: `C:\Users\..`, wantErr: "file name"},
		{name: "windows current element", platform: "windows", remotePath: `C:\Users\.`, wantErr: "file name"},
		{name: "windows trailing backslash", platform: "windows", remotePath: `C:\Users\alice\`, wantErr: "file name"},
		{name: "windows drive root", platform: "windows", remotePath: `C:\`, wantErr: "file name"},
		{name: "windows unc share root", platform: "windows", remotePath: `\\fileserver\share`, wantErr: "file name"},
		{name: "windows drive relative path", platform: "windows", remotePath: "C:report.txt", wantErr: "drive"},
		{name: "windows drive relative path in wire form", platform: "windows", remotePath: "/C:report.txt", wantErr: "drive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got UploadRequest
			var creates atomic.Int32
			ac := uploadCaptureServer(t, tt.platform, &got, &creates)

			err := UploadLocalFileAs(ac, filepath.Join(t.TempDir(), "missing"), "win-server", tt.remotePath, "", "", "")

			require.ErrorContains(t, err, tt.wantErr)
			assert.Zero(t, creates.Load())
		})
	}
}

func TestUploadFileSendsOneFileIntoADirectoryEndingWithASeparator(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		platform string
		dest     string
		wantPath string
		refused  bool
	}{
		{name: "windows trailing backslash", platform: "windows", dest: `win-server:C:\Users\alice\`, wantPath: "/C:/Users/alice/"},
		{name: "windows root without a drive", platform: "windows", dest: `win-server:\`, wantPath: "/"},
		{name: "windows home directory", platform: "windows", dest: `win-server:~\Documents\`, wantPath: "~/Documents/"},
		{name: "windows trailing slash", platform: "windows", dest: "win-server:C:/Users/alice/", wantPath: "/C:/Users/alice/"},
		{name: "windows home file", platform: "windows", dest: `win-server:~\report.txt`, wantPath: "~/report.txt"},
		{name: "windows unc trailing backslash", platform: "windows", dest: `win-server:\\fileserver\share\docs\`, wantPath: "//fileserver/share/docs/", refused: true},
		{name: "linux trailing slash", platform: "debian", dest: "win-server:/tmp/", wantPath: "/tmp/"},
		{name: "linux name ending with a backslash", platform: "debian", dest: `win-server:/tmp/report\`, wantPath: `/tmp/report\`, refused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got UploadRequest
			var creates atomic.Int32
			ac := uploadCaptureServer(t, tt.platform, &got, &creates)

			_, err := UploadFile(ac, []string{writeLocalFile(t, "report.txt")}, tt.dest, "alice", "", false, "")

			if tt.refused {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, "report.txt", got.Name)
			assert.Equal(t, tt.wantPath, got.Path)
		})
	}
}

func TestUploadFileSendsSeveralFilesIntoADirectoryEndingWithASeparator(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		platform string
		dest     string
		wantPath string
	}{
		{name: "windows trailing backslash", platform: "windows", dest: `win-server:C:\Users\alice\`, wantPath: "/C:/Users/alice/"},
		{name: "windows root without a drive", platform: "windows", dest: `win-server:\`, wantPath: "/"},
		{name: "windows home directory", platform: "windows", dest: `win-server:~\Documents\`, wantPath: "~/Documents/"},
		{name: "windows no trailing separator", platform: "windows", dest: `win-server:C:\Users\alice`, wantPath: "/C:/Users/alice/"},
		{name: "linux trailing slash", platform: "debian", dest: "win-server:/tmp/", wantPath: "/tmp/"},
		{name: "linux name ending with a backslash", platform: "debian", dest: `win-server:/tmp/report\`, wantPath: `/tmp/report\` + "/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got BulkUploadRequest
			ac := bulkCaptureServer(t, tt.platform, &got)

			_, err := UploadFile(ac, []string{writeLocalFile(t, "a.txt"), writeLocalFile(t, "b.txt")}, tt.dest, "alice", "", false, "")

			require.Error(t, err)
			assert.Equal(t, tt.wantPath, got.Path)
		})
	}
}

func TestUploadRefusesAWindowsDriveWithoutItsRoot(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		dest   string
		files  []string
		folder bool
	}{
		{name: "one file into a bare drive", dest: "win-server:C:", files: []string{"report.txt"}},
		{name: "one file into a drive relative directory", dest: "win-server:C:docs", files: []string{"report.txt"}},
		{name: "several files into a bare drive in wire form", dest: "win-server:/C:", files: []string{"a.txt", "b.txt"}},
		{name: "folder into a bare drive", dest: "win-server:D:", folder: true},
		{name: "one file into a bare drive behind a backslash", dest: `win-server:\C:`, files: []string{"report.txt"}},
		{name: "one file into a drive relative directory behind a backslash", dest: `win-server:\C:docs`, files: []string{"report.txt"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got UploadRequest
			var creates atomic.Int32
			ac := uploadCaptureServer(t, "windows", &got, &creates)
			var local []string
			for _, name := range tt.files {
				local = append(local, writeLocalFile(t, name))
			}

			var err error
			if tt.folder {
				_, err = UploadFolder(ac, []string{t.TempDir()}, tt.dest, "alice", "", false, "")
			} else {
				_, err = UploadFile(ac, local, tt.dest, "alice", "", false, "")
			}

			require.ErrorContains(t, err, "drive's root")
			assert.True(t, utils.IsUsageError(err), "error must exit 2: %v", err)
			assert.Zero(t, creates.Load())
		})
	}
}

func TestUploadFolderSendsADirectoryEndingWithTheServersSeparator(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		platform string
		dest     string
		wantPath string
		refused  bool
	}{
		{name: "windows trailing backslash", platform: "windows", dest: `win-server:C:\Users\alice\`, wantPath: "/C:/Users/alice/"},
		{name: "windows root without a drive", platform: "windows", dest: `win-server:\`, wantPath: "/"},
		{name: "windows home directory", platform: "windows", dest: `win-server:~\Documents\`, wantPath: "~/Documents/"},
		{name: "linux name ending with a backslash", platform: "debian", dest: `win-server:/tmp/report\`, wantPath: `/tmp/report\` + "/", refused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got UploadRequest
			var creates atomic.Int32
			ac := uploadCaptureServer(t, tt.platform, &got, &creates)
			folder := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(folder, "a.txt"), []byte("a"), 0600))

			_, err := UploadFolder(ac, []string{folder}, tt.dest, "alice", "", false, "")

			if tt.refused {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantPath, got.Path)
		})
	}
}

func bulkCaptureServer(t *testing.T, platform string, got *BulkUploadRequest) *client.AlpaconClient {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/api/servers/servers"):
			_ = json.NewEncoder(w).Encode(api.ListResponse[server.ServerDetails]{
				Count:   1,
				Results: []server.ServerDetails{{ID: "srv-123", Name: "win-server", Platform: platform}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/uploads/bulk/":
			_ = json.NewDecoder(r.Body).Decode(got)
			w.WriteHeader(http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)
	return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
}

func downloadCaptureServer(t *testing.T, got *[]string) *client.AlpaconClient {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/api/servers/servers"):
			_ = json.NewEncoder(w).Encode(api.ListResponse[server.ServerDetails]{
				Count:   1,
				Results: []server.ServerDetails{{ID: "srv-123", Name: "win-server", Platform: "windows"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/downloads/":
			var body DownloadRequest
			_ = json.NewDecoder(r.Body).Decode(&body)
			*got = []string{body.Path}
			w.WriteHeader(http.StatusBadRequest)
		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/downloads/bulk/":
			var body BulkDownloadRequest
			_ = json.NewDecoder(r.Body).Decode(&body)
			*got = body.Path
			w.WriteHeader(http.StatusBadRequest)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(ts.Close)
	return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
}

func TestDownloadFileSendsWindowsPathsInTheTransferSpelling(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		sources []string
		want    []string
	}{
		{name: "one drive path", sources: []string{`win-server:C:\Users\alice\report.txt`}, want: []string{"/C:/Users/alice/report.txt"}},
		{name: "one home path", sources: []string{`win-server:~\report.txt`}, want: []string{"~/report.txt"}},
		{name: "several paths in one directory", sources: []string{`win-server:C:\logs\a.txt`, `win-server:C:\logs\b.txt`}, want: []string{"/C:/logs/a.txt", "/C:/logs/b.txt"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got []string
			ac := downloadCaptureServer(t, &got)

			_, err := DownloadFile(ac, tt.sources, t.TempDir(), "alice", "", false, "")

			require.Error(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDownloadFileRefusesAWindowsDriveWithoutItsRoot(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		sources []string
	}{
		{name: "bare drive", sources: []string{"win-server:C:"}},
		{name: "drive relative file", sources: []string{`win-server:C:logs\a.txt`}},
		{name: "drive relative among several", sources: []string{`win-server:C:\logs\a.txt`, `win-server:C:b.txt`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got []string
			ac := downloadCaptureServer(t, &got)

			_, err := DownloadFile(ac, tt.sources, t.TempDir(), "alice", "", true, "")

			require.ErrorContains(t, err, "drive's root")
			assert.True(t, utils.IsUsageError(err), "error must exit 2: %v", err)
			assert.Empty(t, got)
		})
	}
}

func TestNewRemoteFileNamesTheTransferAfterThePathItSends(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		remotePath string
		wantPath   string
		wantName   string
	}{
		{name: "drive file", remotePath: `C:\logs\app.log`, wantPath: "/C:/logs/app.log", wantName: "app.log"},
		{name: "folder ending with a backslash", remotePath: `C:\logs\`, wantPath: "/C:/logs/", wantName: "logs"},
		{name: "home", remotePath: `~\`, wantPath: "~/", wantName: "~"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := newRemoteFile(tt.remotePath, server.ServerRef{ID: "srv-123", Platform: "windows"})

			assert.Equal(t, tt.wantPath, got.path)
			assert.Equal(t, tt.wantName, got.name)
		})
	}
}

func TestUploadContentAsSplitsAWindowsPathByTheServerRules(t *testing.T) {
	t.Parallel()
	var got UploadRequest
	var creates atomic.Int32
	ac := uploadCaptureServer(t, "windows", &got, &creates)

	_, err := UploadContentAs(ac, "win-server", `/C:\scripts\run.ps1`, []byte("Write-Output 1"), "alice", "", "", false)

	require.NoError(t, err)
	assert.Equal(t, "run.ps1", got.Name)
	assert.Equal(t, "/C:/scripts/", got.Path)
}

func TestReadingOneWindowsFileRefusesADriveWithoutItsRoot(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		read func(ac *client.AlpaconClient) error
	}{
		{name: "into memory", read: func(ac *client.AlpaconClient) error {
			_, err := DownloadFileContent(ac, "win-server", "/C:x.ps1", "alice", "", "", 1024)
			return err
		}},
		{name: "to a path", read: func(ac *client.AlpaconClient) error {
			_, err := DownloadFileToPath(ac, "win-server", `C:x.ps1`, filepath.Join(t.TempDir(), "x.ps1"), "alice", "", "")
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got []string
			ac := downloadCaptureServer(t, &got)

			err := tt.read(ac)

			require.ErrorContains(t, err, "drive's root")
			assert.True(t, utils.IsUsageError(err), "error must exit 2: %v", err)
			assert.Empty(t, got)
		})
	}
}

func TestDownloadFolderSendsAnArchiveNameForARoot(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		platform string
		source   string
		wantPath string
		wantName string
	}{
		{name: "windows drive root", platform: "windows", source: "/C:/", wantPath: "/C:/", wantName: "root"},
		{name: "windows drive root with a backslash", platform: "windows", source: `C:\`, wantPath: "/C:/", wantName: "root"},
		{name: "linux root", platform: "debian", source: "/", wantPath: "/", wantName: "root"},
		{name: "windows folder", platform: "windows", source: `C:\logs`, wantPath: "/C:/logs", wantName: "logs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var archive bytes.Buffer
			zw := zip.NewWriter(&archive)
			f, err := zw.Create("a.txt")
			require.NoError(t, err)
			_, err = f.Write([]byte("hello"))
			require.NoError(t, err)
			require.NoError(t, zw.Close())
			var got DownloadRequest
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.Contains(r.URL.Path, "/api/servers/servers"):
					_ = json.NewEncoder(w).Encode(api.ListResponse[server.ServerDetails]{
						Count:   1,
						Results: []server.ServerDetails{{ID: "srv-123", Name: "my-server", Platform: tt.platform}},
					})
				case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/downloads/":
					_ = json.NewDecoder(r.Body).Decode(&got)
					if strings.Contains(got.Name, "/") || refusedTransferPath.MatchString(got.Path) || unsupportedTransferPath.MatchString(got.Path) {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"code":"webftp_invalid_path"}`))
						return
					}
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(DownloadResponse{ID: "download-1", Command: "command-1", Name: got.Name, DownloadURL: "http://" + r.Host + "/s3/archive"})
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/api/events/commands/"):
					_ = json.NewEncoder(w).Encode(event.EventDetails{ID: "command-1", Status: "completed", Success: new(true)})
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/status/"):
					_ = json.NewEncoder(w).Encode(TransferStatusResponse{Success: new(true)})
				case r.Method == http.MethodGet && r.URL.Path == "/s3/archive":
					_, _ = w.Write(archive.Bytes())
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			t.Cleanup(ts.Close)
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			dest := t.TempDir()

			_, err = DownloadFile(ac, []string{"my-server:" + tt.source}, dest, "alice", "", true, "")

			require.NoError(t, err)
			assert.Equal(t, tt.wantPath, got.Path)
			assert.Equal(t, tt.wantName, got.Name)
			assert.Equal(t, "folder", got.ResourceType)
			assert.FileExists(t, filepath.Join(dest, "a.txt"))
		})
	}
}

func TestUploadReportsTheDestinationAsTypedWhenTheServerNamesNoPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		dest   string
		folder bool
		want   string
	}{
		{name: "file into a backslash directory", dest: `win-server:C:\Users\alice\`, want: `win-server:C:\Users\alice\report.txt`},
		{name: "file into a forward slash directory", dest: "win-server:C:/Users/alice/", want: "win-server:C:/Users/alice/report.txt"},
		{name: "file at a full path", dest: `win-server:C:\Users\alice\renamed.txt`, want: `win-server:C:\Users\alice\renamed.txt`},
		{name: "folder into a directory without a trailing separator", dest: `win-server:C:\inetpub`, folder: true, want: `win-server:C:\inetpub\site`},
		{name: "folder into a backslash directory", dest: `win-server:C:\inetpub\`, folder: true, want: `win-server:C:\inetpub\site`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got UploadRequest
			var creates atomic.Int32
			ac := uploadCaptureServer(t, "windows", &got, &creates)

			var results []TransferResult
			var err error
			if tt.folder {
				dir := filepath.Join(t.TempDir(), "site")
				require.NoError(t, os.Mkdir(dir, 0o700))
				results, err = UploadFolder(ac, []string{dir}, tt.dest, "alice", "", false, "")
			} else {
				results, err = UploadFile(ac, []string{writeLocalFile(t, "report.txt")}, tt.dest, "alice", "", false, "")
			}

			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, tt.want, results[0].Destination)
		})
	}
}

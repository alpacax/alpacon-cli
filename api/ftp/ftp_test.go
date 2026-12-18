package ftp

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// swapDownloadRetryDelays keeps the retry assertions off the production backoff,
// which sleeps ~8s per exhausted budget.
func swapDownloadRetryDelays(initial, max time.Duration) func() {
	oi, om := initialDownloadRetryDelay, maxDownloadRetryDelay
	initialDownloadRetryDelay, maxDownloadRetryDelay = initial, max
	return func() { initialDownloadRetryDelay, maxDownloadRetryDelay = oi, om }
}

const testPollTick = 5 * time.Millisecond

func createTestZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, content := range files {
		f, err := w.Create(name)
		require.NoError(t, err)
		_, err = f.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func testPathID(t *testing.T, id string) api.PathID {
	t.Helper()
	pathID, err := api.RequireID(id, "transfer")
	require.NoError(t, err)
	return pathID
}

func TestPollTransferStatus(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		response    TransferStatusResponse
		wantSuccess bool
		wantMessage string
		wantErr     bool
	}{
		{
			name:        "immediate success",
			response:    TransferStatusResponse{Success: new(true), Message: "completed"},
			wantSuccess: true,
			wantMessage: "completed",
		},
		{
			name:        "immediate failure",
			response:    TransferStatusResponse{Success: new(false), Message: "permission denied"},
			wantSuccess: false,
			wantMessage: "permission denied",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(tt.response)
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{
				HTTPClient: ts.Client(),
				BaseURL:    ts.URL,
			}

			success, message, err := pollTransferStatus(ac, uploadTransfer, testPathID(t, "test-id"), 30*time.Second, testPollTick, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.wantSuccess, success)
			assert.Equal(t, tt.wantMessage, message)
		})
	}
}

func TestUploadToS3(t *testing.T) {
	t.Parallel()
	var receivedBody []byte
	var receivedMethod string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMethod = r.Method
		receivedBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	content := []byte("test file content")
	err := uploadToS3(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: testutil.StubBaseURL}, ts.URL, bytes.NewReader(content), int64(len(content)), nil)

	require.NoError(t, err)
	assert.Equal(t, http.MethodPut, receivedMethod)
	assert.Equal(t, content, receivedBody)
}

func TestUploadToS3_Failure(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer ts.Close()

	err := uploadToS3(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: testutil.StubBaseURL}, ts.URL, bytes.NewReader([]byte("data")), int64(len("data")), nil)
	require.ErrorContains(t, err, "403")
}

func TestExecuteBulkUpload(t *testing.T) {
	t.Parallel()
	var bulkReq BulkUploadRequest
	var triggerReq BulkUploadTriggerRequest
	var s3Uploads atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/uploads/bulk/":
			_ = json.NewDecoder(r.Body).Decode(&bulkReq)
			responses := []UploadResponse{
				{ID: "id-1", Name: "file1.txt", UploadURL: "http://" + testutil.StorageHost(r.Host) + "/s3/file1"},
				{ID: "id-2", Name: "file2.txt", UploadURL: "http://" + testutil.StorageHost(r.Host) + "/s3/file2"},
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(responses)

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/s3/"):
			s3Uploads.Add(1)
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/uploads/bulk-upload/":
			_ = json.NewDecoder(r.Body).Decode(&triggerReq)
			w.WriteHeader(http.StatusCreated)

		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/status/"):
			_ = json.NewEncoder(w).Encode(TransferStatusResponse{
				Success: new(true),
				Message: "completed",
			})
		}
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{
		HTTPClient: ts.Client(),
		BaseURL:    ts.URL,
	}

	request := &BulkUploadRequest{
		Names:          []string{"file1.txt", "file2.txt"},
		Path:           "/remote/path",
		Server:         "server-id",
		Username:       "admin",
		Groupname:      "developers",
		AllowOverwrite: true,
	}
	files := []io.Reader{bytes.NewReader([]byte("content1")), bytes.NewReader([]byte("content2"))}
	sizes := []int64{int64(len("content1")), int64(len("content2"))}

	_, err := executeBulkUpload(ac, request, files, sizes)
	require.NoError(t, err)

	assert.Equal(t, []string{"file1.txt", "file2.txt"}, bulkReq.Names)
	assert.Equal(t, "/remote/path", bulkReq.Path)
	assert.Equal(t, "server-id", bulkReq.Server)
	assert.Equal(t, "admin", bulkReq.Username)
	assert.Equal(t, "developers", bulkReq.Groupname)
	assert.True(t, bulkReq.AllowOverwrite)
	assert.False(t, bulkReq.AllowUnzip)

	assert.Equal(t, int32(2), s3Uploads.Load())
	assert.Equal(t, []string{"id-1", "id-2"}, triggerReq.IDs)
}

func TestExecuteBulkUpload_UploadsConcurrently(t *testing.T) {
	t.Parallel()
	uploadsEntered := make(chan struct{}, 2)
	releaseUploads := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseUploads) }) }
	defer release()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/uploads/bulk/":
			responses := []UploadResponse{
				{ID: "id-1", Name: "file1.txt", UploadURL: "http://" + testutil.StorageHost(r.Host) + "/s3/file1"},
				{ID: "id-2", Name: "file2.txt", UploadURL: "http://" + testutil.StorageHost(r.Host) + "/s3/file2"},
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(responses)

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/s3/"):
			uploadsEntered <- struct{}{}
			<-releaseUploads
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/uploads/bulk-upload/":
			w.WriteHeader(http.StatusCreated)

		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/status/"):
			_ = json.NewEncoder(w).Encode(TransferStatusResponse{Success: new(true)})
		}
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{
		HTTPClient: ts.Client(),
		BaseURL:    ts.URL,
	}

	request := &BulkUploadRequest{
		Names:  []string{"file1.txt", "file2.txt"},
		Path:   "/remote/path",
		Server: "server-id",
	}
	files := []io.Reader{bytes.NewReader([]byte("content1")), bytes.NewReader([]byte("content2"))}
	sizes := []int64{int64(len("content1")), int64(len("content2"))}

	awaitConcurrentBulkRequests(t, uploadsEntered, release, "uploads", func() error {
		_, err := executeBulkUpload(ac, request, files, sizes)
		return err
	})
}

func TestExecuteBulkUpload_PollsConcurrently(t *testing.T) {
	t.Parallel()
	pollsEntered := make(chan struct{}, 2)
	releasePolls := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releasePolls) }) }
	defer release()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/uploads/bulk/":
			responses := []UploadResponse{
				{ID: "id-1", Name: "file1.txt", UploadURL: "http://" + testutil.StorageHost(r.Host) + "/s3/file1"},
				{ID: "id-2", Name: "file2.txt", UploadURL: "http://" + testutil.StorageHost(r.Host) + "/s3/file2"},
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(responses)

		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/uploads/bulk-upload/":
			w.WriteHeader(http.StatusCreated)

		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/status/"):
			pollsEntered <- struct{}{}
			<-releasePolls
			_ = json.NewEncoder(w).Encode(TransferStatusResponse{Success: new(true)})
		}
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{
		HTTPClient: ts.Client(),
		BaseURL:    ts.URL,
	}

	request := &BulkUploadRequest{
		Names:  []string{"file1.txt", "file2.txt"},
		Path:   "/remote/path",
		Server: "server-id",
	}
	files := []io.Reader{bytes.NewReader([]byte("content1")), bytes.NewReader([]byte("content2"))}
	sizes := []int64{int64(len("content1")), int64(len("content2"))}

	awaitConcurrentBulkRequests(t, pollsEntered, release, "polls", func() error {
		_, err := executeBulkUpload(ac, request, files, sizes)
		return err
	})
}

func awaitConcurrentBulkRequests(t *testing.T, entered <-chan struct{}, release func(), stage string, execute func() error) {
	t.Helper()
	errCh := make(chan error, 1)
	go func() { errCh <- execute() }()
	for range 2 {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			release()
			t.Fatalf("timed out waiting for concurrent %s to enter handler", stage)
		}
	}
	release()
	require.NoError(t, <-errCh)
}

func TestExecuteBulkUpload_SendsOverwriteAndUnzipOptions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, file, storagePath, content string
		overwrite, unzip                 bool
	}{
		{name: "without overwrite", file: "file1.txt", storagePath: "/s3/file1", content: "content"},
		{name: "with unzip", file: "folder.zip", storagePath: "/s3/folder", content: "zipdata", overwrite: true, unzip: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var body map[string]any
			ac := newUploadTestClient(t, "/api/webftp/uploads/bulk/", func(host string) any {
				return []UploadResponse{{ID: "id-1", Name: tt.file, UploadURL: "http://" + testutil.StorageHost(host) + tt.storagePath}}
			}, TransferStatusResponse{Success: new(true)}, &body)
			request := &BulkUploadRequest{
				Names:          []string{tt.file},
				Path:           "/remote/path",
				Server:         "server-id",
				AllowOverwrite: tt.overwrite,
				AllowUnzip:     tt.unzip,
			}
			files := []io.Reader{strings.NewReader(tt.content)}
			sizes := []int64{int64(len(tt.content))}

			_, err := executeBulkUpload(ac, request, files, sizes)

			require.NoError(t, err)
			assert.Equal(t, tt.overwrite, body["allow_overwrite"])
			if tt.unzip {
				assert.Equal(t, true, body["allow_unzip"])
			}
		})
	}
}

func newUploadTestClient(t *testing.T, createPath string, response func(string) any, status TransferStatusResponse, body *map[string]any) *client.AlpaconClient {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == createPath:
			if body != nil && !assert.NoError(t, json.NewDecoder(r.Body).Decode(body)) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(response(r.Host))
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/s3/"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/status/"):
			_ = json.NewEncoder(w).Encode(status)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/upload/"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/uploads/bulk-upload/":
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
}

func TestDownloadBulk(t *testing.T) {
	t.Parallel()
	var bulkReq BulkDownloadRequest

	zipContent := createTestZip(t, map[string]string{
		"file1.txt": "hello",
		"file2.txt": "world",
	})

	ac := newBulkDownloadTestClient(t, zipContent, "completed", &bulkReq)
	dest := t.TempDir()

	var err error
	synctest.Test(t, func(t *testing.T) {
		_, err = downloadBulk(ac, []string{"/path/file1.txt", "/path/file2.txt"}, dest, "server-id", "admin", "developers", "")
	})
	require.NoError(t, err)

	assert.Equal(t, []string{"/path/file1.txt", "/path/file2.txt"}, bulkReq.Path)
	assert.Equal(t, "server-id", bulkReq.Server)
	assert.Equal(t, "admin", bulkReq.Username)
	assert.Equal(t, "developers", bulkReq.Groupname)

	content1, err := os.ReadFile(filepath.Join(dest, "file1.txt"))
	require.NoError(t, err)
	assert.Equal(t, "hello", string(content1))

	content2, err := os.ReadFile(filepath.Join(dest, "file2.txt"))
	require.NoError(t, err)
	assert.Equal(t, "world", string(content2))

	_, err = os.Stat(filepath.Join(dest, "archive.zip"))
	assert.True(t, os.IsNotExist(err))
}

func TestDownloadBulk_PreservesExistingArchiveName(t *testing.T) {
	t.Parallel()
	zipContent := createTestZip(t, map[string]string{
		"file.txt": "downloaded",
	})

	ac := newBulkDownloadTestClient(t, zipContent, "", nil)

	dest := t.TempDir()
	archivePath := filepath.Join(dest, "archive.zip")
	require.NoError(t, os.WriteFile(archivePath, []byte("existing-archive"), 0644))

	var err error
	synctest.Test(t, func(t *testing.T) {
		_, err = downloadBulk(ac, []string{"/path/file.txt"}, dest, "server-id", "admin", "developers", "")
	})
	require.NoError(t, err)

	content, readErr := os.ReadFile(archivePath)
	require.NoError(t, readErr)
	assert.Equal(t, "existing-archive", string(content))

	matches, globErr := filepath.Glob(filepath.Join(dest, ".alpacon-download-*.zip"))
	require.NoError(t, globErr)
	assert.Empty(t, matches)
}

func newBulkDownloadTestClient(t *testing.T, zipContent []byte, statusMessage string, body *BulkDownloadRequest) *client.AlpaconClient {
	t.Helper()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/downloads/bulk/":
			if body != nil && !assert.NoError(t, json.NewDecoder(r.Body).Decode(body)) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(BulkDownloadResponse{
				ID:          "dl-1",
				Name:        "archive.zip",
				Command:     "cmd-1",
				DownloadURL: "http://" + r.Host + "/download/archive.zip",
			})

		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/commands/"):
			_ = json.NewEncoder(w).Encode(map[string]string{
				"id":     "cmd-1",
				"status": "completed",
				"result": "done",
			})

		case r.Method == http.MethodGet && r.URL.Path == "/download/archive.zip":
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(zipContent)

		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/status/"):
			_ = json.NewEncoder(w).Encode(TransferStatusResponse{
				Success: new(true),
				Message: statusMessage,
			})
		default:
			http.NotFound(w, r)
		}
	})
	return &client.AlpaconClient{HTTPClient: testutil.HandlerClient(handler), BaseURL: testutil.StubBaseURL}
}

func TestExecuteSingleUpload(t *testing.T) {
	t.Parallel()
	var uploadReq UploadRequest
	var s3Uploaded bool
	var triggerCalled bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/uploads/":
			_ = json.NewDecoder(r.Body).Decode(&uploadReq)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(UploadResponse{
				ID:        "single-id-1",
				Name:      "file1.txt",
				UploadURL: "http://" + testutil.StorageHost(r.Host) + "/s3/file1",
			})

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/s3/"):
			s3Uploaded = true
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/status/"):
			_ = json.NewEncoder(w).Encode(TransferStatusResponse{
				Success: new(true),
				Message: "completed",
			})

		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/upload"):
			triggerCalled = true
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{
		HTTPClient: ts.Client(),
		BaseURL:    ts.URL,
	}

	request := &UploadRequest{
		Name:           "file1.txt",
		Path:           "/remote/path",
		Server:         "server-id",
		Username:       "admin",
		Groupname:      "developers",
		AllowOverwrite: true,
	}

	_, err := executeSingleUpload(ac, request, bytes.NewReader([]byte("content1")))
	require.NoError(t, err)

	assert.Equal(t, "file1.txt", uploadReq.Name)
	assert.Equal(t, "/remote/path", uploadReq.Path)
	assert.Equal(t, "server-id", uploadReq.Server)
	assert.Equal(t, "admin", uploadReq.Username)
	assert.Equal(t, "developers", uploadReq.Groupname)
	assert.True(t, uploadReq.AllowOverwrite)
	assert.False(t, uploadReq.AllowUnzip)
	assert.True(t, s3Uploaded)
	assert.True(t, triggerCalled)
}

func TestExecuteSingleUpload_TransferFailure(t *testing.T) {
	t.Parallel()
	ac := newUploadTestClient(t, "/api/webftp/uploads/", func(host string) any {
		return UploadResponse{ID: "single-id-1", Name: "file1.txt", UploadURL: "http://" + testutil.StorageHost(host) + "/s3/file1"}
	}, TransferStatusResponse{Success: new(false), Message: "permission denied"}, nil)

	request := &UploadRequest{
		Name:   "file1.txt",
		Path:   "/remote/path",
		Server: "server-id",
	}

	_, err := executeSingleUpload(ac, request, bytes.NewReader([]byte("content")))
	require.ErrorContains(t, err, "permission denied")
}

func TestExecuteSingleUpload_WithUnzip(t *testing.T) {
	t.Parallel()
	var uploadReq map[string]any

	ac := newUploadTestClient(t, "/api/webftp/uploads/", func(host string) any {
		return UploadResponse{ID: "single-id-1", Name: "folder.zip", UploadURL: "http://" + testutil.StorageHost(host) + "/s3/folder"}
	}, TransferStatusResponse{Success: new(true)}, &uploadReq)

	request := &UploadRequest{
		Name:           "folder.zip",
		Path:           "/remote/path",
		Server:         "server-id",
		AllowOverwrite: true,
		AllowUnzip:     true,
	}

	_, err := executeSingleUpload(ac, request, bytes.NewReader([]byte("zipdata")))
	require.NoError(t, err)
	assert.Equal(t, true, uploadReq["allow_unzip"])
	assert.Equal(t, true, uploadReq["allow_overwrite"])
}

func TestExecuteBulkUpload_TransferFailure(t *testing.T) {
	t.Parallel()
	ac := newUploadTestClient(t, "/api/webftp/uploads/bulk/", func(host string) any {
		return []UploadResponse{{ID: "id-1", Name: "file1.txt", UploadURL: "http://" + testutil.StorageHost(host) + "/s3/file1"}}
	}, TransferStatusResponse{Success: new(false), Message: "disk full"}, nil)

	request := &BulkUploadRequest{
		Names:  []string{"file1.txt"},
		Path:   "/remote/path",
		Server: "server-id",
	}

	files := []io.Reader{bytes.NewReader([]byte("content"))}
	sizes := []int64{int64(len("content"))}
	_, err := executeBulkUpload(ac, request, files, sizes)
	require.ErrorContains(t, err, "disk full")
}

func TestExecuteBulkUpload_MismatchedResponseCount(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/uploads/bulk/":
			// Return 1 response for 2 files
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode([]UploadResponse{
				{ID: "id-1", Name: "file1.txt", UploadURL: "http://" + testutil.StorageHost(r.Host) + "/s3/file1"},
			})
		}
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{
		HTTPClient: ts.Client(),
		BaseURL:    ts.URL,
	}

	request := &BulkUploadRequest{
		Names:  []string{"file1.txt", "file2.txt"},
		Path:   "/remote/path",
		Server: "server-id",
	}

	files := []io.Reader{bytes.NewReader([]byte("content1")), bytes.NewReader([]byte("content2"))}
	sizes := []int64{int64(len("content1")), int64(len("content2"))}
	_, err := executeBulkUpload(ac, request, files, sizes)
	require.ErrorContains(t, err, "1 upload slots but 2 files")
}

func TestPollTransferStatus_Timeout(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(TransferStatusResponse{Success: nil, Message: "pending"})
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{
		HTTPClient: ts.Client(),
		BaseURL:    ts.URL,
	}

	success, _, err := pollTransferStatus(ac, uploadTransfer, testPathID(t, "test-id"), 50*time.Millisecond, testPollTick, nil)
	require.Error(t, err)
	assert.False(t, success)
	assert.Contains(t, err.Error(), "timed out")
}

func TestFetchFromURL_ClientErrorNoRetry(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		status  int
		wantErr string
	}{
		{name: "forbidden", status: http.StatusForbidden, wantErr: "client error: 403"},
		{name: "not found", status: http.StatusNotFound, wantErr: "client error: 404"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requestCount atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requestCount.Add(1)
				w.WriteHeader(tt.status)
				if tt.status == http.StatusForbidden {
					_, _ = w.Write([]byte(`{"code":"refused","gate":"risk","console_url":"https://console.example/transfers/1"}`))
				}
			}))
			defer ts.Close()

			dest := filepath.Join(t.TempDir(), "download.bin")
			_, err := fetchFromURLToFile(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, downloadSource{legacyURL: ts.URL}, dest, 10)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			if tt.status == http.StatusForbidden {
				var refusal fetchStatusError
				require.ErrorAs(t, err, &refusal)
				assert.Equal(t, "risk", refusal.ErrorGate())
				assert.Equal(t, "https://console.example/transfers/1", refusal.ErrorFields()["console_url"])
			}
			assert.Equal(t, int32(1), requestCount.Load(), "a fatal client error fails the same way on retry")
			_, statErr := os.Stat(dest)
			assert.True(t, os.IsNotExist(statErr))
		})
	}
}

func TestFetchFromURLToFile_ReadErrorKeepsExistingFile(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("partial"))
	}))
	defer ts.Close()

	dest := filepath.Join(t.TempDir(), "download.bin")
	require.NoError(t, os.WriteFile(dest, []byte("existing"), 0644))

	written, err := fetchFromURLToFile(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, downloadSource{legacyURL: ts.URL}, dest, 1)
	require.Error(t, err)
	assert.Equal(t, int64(len("partial")), written)

	content, readErr := os.ReadFile(dest)
	require.NoError(t, readErr)
	assert.Equal(t, "existing", string(content))

	matches, globErr := filepath.Glob(filepath.Join(filepath.Dir(dest), ".alpacon-*.tmp"))
	require.NoError(t, globErr)
	assert.Empty(t, matches)
}

func TestFetchFromURLToFile_CreatesOwnerOnlyFile(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Unix file modes are not enforced on Windows")
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("private key material"))
	}))
	defer ts.Close()

	dest := filepath.Join(t.TempDir(), "id_rsa")
	written, err := fetchFromURLToFile(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, downloadSource{legacyURL: ts.URL}, dest, 1)
	require.NoError(t, err)
	assert.Equal(t, int64(len("private key material")), written)

	content, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, "private key material", string(content))

	// The umask can narrow 0600 further, so pin the guarantee that holds: no
	// group or other bits. The successful read above covers the owner side.
	info, err := os.Stat(dest)
	require.NoError(t, err)
	assert.Zero(t, info.Mode().Perm()&0077)
}

func TestSaveDownloadedURL_RecursiveUsesTempArchive(t *testing.T) {
	t.Parallel()
	zipContent := createTestZip(t, map[string]string{
		"folder/file.txt": "downloaded",
	})

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(zipContent)
	}))
	defer ts.Close()

	dest := t.TempDir()
	existingArchive := filepath.Join(dest, "folder.zip")
	require.NoError(t, os.WriteFile(existingArchive, []byte("existing-archive"), 0644))

	savedPath, written, err := saveDownloadedURL(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, downloadSource{legacyURL: ts.URL}, dest, remoteFile{path: "/remote/folder", name: "folder"}, true, 1)
	require.NoError(t, err)
	assert.Equal(t, dest, savedPath)
	assert.Equal(t, int64(len(zipContent)), written)

	content, readErr := os.ReadFile(existingArchive)
	require.NoError(t, readErr)
	assert.Equal(t, "existing-archive", string(content))

	extracted, readErr := os.ReadFile(filepath.Join(dest, "folder", "file.txt"))
	require.NoError(t, readErr)
	assert.Equal(t, "downloaded", string(extracted))

	matches, globErr := filepath.Glob(filepath.Join(dest, ".alpacon-download-*.zip"))
	require.NoError(t, globErr)
	assert.Empty(t, matches)
}

func TestSaveDownloadedURL_NamesTheFileAfterTheLastRemoteElement(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		remotePath string
		platform   string
		wantName   string
		unixOnly   bool // a Windows client splits a backslash and a drive in any name
	}{
		{name: "windows backslash path", remotePath: `C:\Users\alice\report.txt`, platform: "windows", wantName: "report.txt"},
		{name: "windows forward slash path", remotePath: "C:/Users/alice/report.txt", platform: "windows", wantName: "report.txt"},
		{name: "windows lowercase drive", remotePath: `d:\logs\app.log`, platform: "windows", wantName: "app.log"},
		{name: "windows unc path", remotePath: `\\fileserver\share\docs\report.txt`, platform: "windows", wantName: "report.txt"},
		{name: "windows drive relative path", remotePath: "C:report.txt", platform: "windows", wantName: "report.txt"},
		{name: "windows rooted path without a drive", remotePath: `\Users\alice\report.txt`, platform: "windows", wantName: "report.txt"},
		{name: "windows relative path", remotePath: `Documents\report.txt`, platform: "windows", wantName: "report.txt"},
		{name: "linux path", remotePath: "/home/alice/report.txt", platform: "debian", wantName: "report.txt"},
		{name: "linux file name holding a backslash", remotePath: `/home/alice/a\b.txt`, platform: "debian", wantName: `a\b.txt`, unixOnly: true},
		{name: "linux file name with a drive-like colon", remotePath: "a:notes.txt", platform: "debian", wantName: "a:notes.txt", unixOnly: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.unixOnly && runtime.GOOS == "windows" {
				t.Skip("a Windows client cannot keep a backslash or a drive in a file name")
			}
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("downloaded"))
			}))
			defer ts.Close()
			dest := t.TempDir()
			src := newRemoteFile(tt.remotePath, server.ServerRef{Platform: tt.platform})

			savedPath, _, err := saveDownloadedURL(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, downloadSource{legacyURL: ts.URL}, dest, src, false, 1)

			require.NoError(t, err)
			assert.Equal(t, filepath.Join(dest, tt.wantName), savedPath)
			content, readErr := os.ReadFile(filepath.Join(dest, tt.wantName))
			require.NoError(t, readErr)
			assert.Equal(t, "downloaded", string(content))
		})
	}
}

func TestSaveDownloadedURL_RefusesARemoteNameThatLeavesDest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		remotePath string
		platform   string
	}{
		{name: "linux parent element", remotePath: "/home/alice/..", platform: "debian"},
		{name: "linux root", remotePath: "/", platform: "debian"},
		{name: "windows parent element", remotePath: `C:\Users\..`, platform: "windows"},
		{name: "windows drive root", remotePath: `C:\`, platform: "windows"},
		{name: "windows unc share root", remotePath: `\\fileserver\share`, platform: "windows"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("downloaded"))
			}))
			defer ts.Close()
			parent := t.TempDir()
			dest := filepath.Join(parent, "missing", "dl") + string(filepath.Separator)
			src := newRemoteFile(tt.remotePath, server.ServerRef{Platform: tt.platform})

			_, _, err := saveDownloadedURL(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, downloadSource{legacyURL: ts.URL}, dest, src, false, 1)

			require.ErrorContains(t, err, "names no file to save")
			assert.True(t, utils.IsUsageError(err), "want a usage error, got %v", err)
			entries, readErr := os.ReadDir(parent)
			require.NoError(t, readErr)
			assert.Empty(t, entries)
		})
	}
}

func newDownloadLookupTestClient(t *testing.T, platform string, download http.HandlerFunc) *client.AlpaconClient {
	t.Helper()
	serverResp := api.ListResponse[server.ServerDetails]{
		Count:   1,
		Results: []server.ServerDetails{{ID: "srv-123", Name: "my-server", Platform: platform}},
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/api/servers/servers") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(serverResp)
			return
		}
		download(w, r)
	}))
	t.Cleanup(ts.Close)
	return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
}

func TestDownloadFile_SendsTheLastRemoteElementByTheServersRules(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		platform   string
		remotePath string
		wantName   string
		unixOnly   bool // a Windows client splits a backslash and a drive in any name
	}{
		{name: "windows drive path", platform: "windows", remotePath: `C:\Users\alice\report.txt`, wantName: "report.txt"},
		{name: "windows rooted path without a drive", platform: "windows", remotePath: `\Users\alice\report.txt`, wantName: "report.txt"},
		{name: "linux file name with a drive-like colon", platform: "debian", remotePath: "a:notes.txt", wantName: "a:notes.txt", unixOnly: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.unixOnly && runtime.GOOS == "windows" {
				t.Skip("a Windows client cannot keep a backslash or a drive in a file name")
			}
			var gotName atomic.Value
			ac := newDownloadLookupTestClient(t, tt.platform, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/webftp/downloads/" && r.Method == http.MethodPost:
					var req DownloadRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Errorf("decode download request: %v", err)
					}
					gotName.Store(req.Name)
					w.WriteHeader(http.StatusBadRequest)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})

			_, _ = DownloadFile(ac, []string{"my-server:" + tt.remotePath}, t.TempDir(), "", "", false, "") // the mock refuses the create

			assert.Equal(t, tt.wantName, gotName.Load())
		})
	}
}

func TestDownloadFile_RefusesANameThatLeavesDestBeforeAskingTheServer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		platform   string
		remotePath string
	}{
		{name: "windows drive root", platform: "windows", remotePath: `C:\`},
		{name: "windows parent element", platform: "windows", remotePath: `C:\Users\alice\..`},
		{name: "linux parent element", platform: "debian", remotePath: "/home/alice/.."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var downloads atomic.Int32
			ac := newDownloadLookupTestClient(t, tt.platform, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasPrefix(r.URL.Path, "/api/webftp/downloads/"):
					downloads.Add(1)
					w.WriteHeader(http.StatusBadRequest)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})

			_, err := DownloadFile(ac, []string{"my-server:" + tt.remotePath}, t.TempDir(), "", "", false, "")

			require.ErrorContains(t, err, "names no file to save")
			assert.True(t, utils.IsUsageError(err), "want a usage error, got %v", err)
			assert.Zero(t, downloads.Load())
		})
	}
}

func TestDownloadFile_InputValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		sources []string
		wantErr string
	}{
		{"empty sources", []string{}, "no source paths provided"},
		{"mixed servers", []string{"server-a:/path/file1.txt", "server-b:/path/file2.txt"}, "all sources must be on the same server"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DownloadFile(&client.AlpaconClient{}, tt.sources, "/tmp/dest", "", "", false, "")
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestDownloadFile_SpaceInPath(t *testing.T) {
	t.Parallel()
	// A path with spaces stays one path, not split on whitespace.

	ac := newDownloadLookupTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/webftp/downloads/" && r.Method == http.MethodPost:
			var req DownloadRequest
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &req)
			assert.Equal(t, "/path/my file.txt", req.Path)
			w.WriteHeader(http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	sources := []string{"my-server:/path/my file.txt"}
	// The mock ends the flow early, so the error is expected.
	_, _ = DownloadFile(ac, sources, "/tmp/dest", "", "", false, "")
}

func TestDownloadFile_SingleVsBulkRouting(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		sources    []string
		expectBulk bool
	}{
		{
			name:       "single source routes to single download",
			sources:    []string{"my-server:/path/file.txt"},
			expectBulk: false,
		},
		{
			name:       "multiple sources route to bulk download",
			sources:    []string{"my-server:/path/file1.txt", "my-server:/path/file2.txt"},
			expectBulk: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var hitSingle, hitBulk bool

			ac := newDownloadLookupTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/webftp/downloads/bulk/" && r.Method == http.MethodPost:
					hitBulk = true
					w.WriteHeader(http.StatusBadRequest)
				case r.URL.Path == "/api/webftp/downloads/" && r.Method == http.MethodPost:
					hitSingle = true
					w.WriteHeader(http.StatusBadRequest)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})

			// Error expected since mock doesn't complete the flow
			_, _ = DownloadFile(ac, tt.sources, "/tmp/dest", "", "", false, "")

			if tt.expectBulk {
				assert.True(t, hitBulk, "expected bulk download API to be called")
				assert.False(t, hitSingle, "single download API should not be called")
			} else {
				assert.True(t, hitSingle, "expected single download API to be called")
				assert.False(t, hitBulk, "bulk download API should not be called")
			}
		})
	}
}

func TestExecuteUpload_SendsWorkSessionWhenSet(t *testing.T) {
	t.Parallel()
	uploads := []struct {
		name, path, sessionID string
		response              func(string) any
		execute               func(*client.AlpaconClient, string) error
	}{
		{
			name: "single upload", path: "/api/webftp/uploads/", sessionID: "ws-uuid-123",
			response: func(host string) any {
				return UploadResponse{ID: "single-id-1", Name: "file1.txt", UploadURL: "http://" + testutil.StorageHost(host) + "/s3/file1"}
			},
			execute: func(ac *client.AlpaconClient, sessionID string) error {
				request := &UploadRequest{Name: "file1.txt", Path: "/remote/path", Server: "server-id", WorkSession: sessionID}
				_, err := executeSingleUpload(ac, request, strings.NewReader("content"))
				return err
			},
		},
		{
			name: "bulk upload", path: "/api/webftp/uploads/bulk/", sessionID: "ws-uuid-789",
			response: func(host string) any {
				return []UploadResponse{{ID: "id-1", Name: "file1.txt", UploadURL: "http://" + testutil.StorageHost(host) + "/s3/file1"}}
			},
			execute: func(ac *client.AlpaconClient, sessionID string) error {
				request := &BulkUploadRequest{Names: []string{"file1.txt"}, Path: "/remote/path", Server: "server-id", WorkSession: sessionID}
				_, err := executeBulkUpload(ac, request, []io.Reader{strings.NewReader("content")}, []int64{int64(len("content"))})
				return err
			},
		},
	}
	for _, upload := range uploads {
		t.Run(upload.name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name, sessionID string
			}{
				{name: "empty work session"},
				{name: "explicit work session", sessionID: upload.sessionID},
			} {
				t.Run(tt.name, func(t *testing.T) {
					var body map[string]any
					ac := newUploadTestClient(t, upload.path, upload.response, TransferStatusResponse{Success: new(true)}, &body)

					err := upload.execute(ac, tt.sessionID)

					require.NoError(t, err)
					assertWorkSessionField(t, body, tt.sessionID != "", tt.sessionID)
				})
			}
		})
	}
}

func assertWorkSessionField(t *testing.T, body map[string]any, wantPresent bool, want string) {
	t.Helper()
	value, present := body["work_session"]
	assert.Equal(t, wantPresent, present)
	if wantPresent {
		assert.Equal(t, want, value)
	}
}

func TestUploadLocalFileAsUsesRemoteBasenameAndDirectory(t *testing.T) {
	t.Parallel()
	var uploadReq UploadRequest

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/api/servers/servers"):
			_ = json.NewEncoder(w).Encode(api.ListResponse[server.ServerDetails]{
				Count:   1,
				Results: []server.ServerDetails{{ID: "srv-123", Name: "prod"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/uploads/":
			_ = json.NewDecoder(r.Body).Decode(&uploadReq)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(UploadResponse{
				ID:        "upload-1",
				Name:      "app.conf",
				UploadURL: "http://" + testutil.StorageHost(r.Host) + "/s3/app.conf",
			})
		case r.Method == http.MethodPut && r.URL.Path == "/s3/app.conf":
			body, _ := io.ReadAll(r.Body)
			assert.Equal(t, "edited", string(body))
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/status/"):
			_ = json.NewEncoder(w).Encode(TransferStatusResponse{Success: new(true)})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/upload"):
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	localFile := filepath.Join(t.TempDir(), ".alpacon-edit-random")
	require.NoError(t, os.WriteFile(localFile, []byte("edited"), 0600))

	err := UploadLocalFileAs(ac, localFile, "prod", "/etc/app.conf", "root", "ops", "ws-1")
	require.NoError(t, err)
	assert.Equal(t, "app.conf", uploadReq.Name)
	assert.Equal(t, "/etc/", uploadReq.Path)
	assert.Equal(t, "srv-123", uploadReq.Server)
	assert.Equal(t, "root", uploadReq.Username)
	assert.Equal(t, "ops", uploadReq.Groupname)
	assert.True(t, uploadReq.AllowOverwrite)
	assert.Equal(t, "ws-1", uploadReq.WorkSession)
}

// TestDownloadFile_WorkSession verifies the WorkSession field is sent on single and bulk
// download create requests when set, and omitted when empty.
func TestDownloadFile_WorkSession(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		sources         []string
		downloadPath    string
		workSessionID   string
		wantKeyPresent  bool
		wantWorkSession string
	}{
		{
			name:           "single download omits work_session when empty",
			sources:        []string{"my-server:/path/file.txt"},
			downloadPath:   "/api/webftp/downloads/",
			workSessionID:  "",
			wantKeyPresent: false,
		},
		{
			name:            "single download sends work_session when set",
			sources:         []string{"my-server:/path/file.txt"},
			downloadPath:    "/api/webftp/downloads/",
			workSessionID:   "ws-uuid-single",
			wantKeyPresent:  true,
			wantWorkSession: "ws-uuid-single",
		},
		{
			name:           "bulk download omits work_session when empty",
			sources:        []string{"my-server:/path/file1.txt", "my-server:/path/file2.txt"},
			downloadPath:   "/api/webftp/downloads/bulk/",
			workSessionID:  "",
			wantKeyPresent: false,
		},
		{
			name:            "bulk download sends work_session when set",
			sources:         []string{"my-server:/path/file1.txt", "my-server:/path/file2.txt"},
			downloadPath:    "/api/webftp/downloads/bulk/",
			workSessionID:   "ws-uuid-bulk",
			wantKeyPresent:  true,
			wantWorkSession: "ws-uuid-bulk",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var rawBody map[string]any

			ac := newDownloadLookupTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == tt.downloadPath && r.Method == http.MethodPost:
					body, _ := io.ReadAll(r.Body)
					_ = json.Unmarshal(body, &rawBody)
					// Stop the flow after capturing the body.
					w.WriteHeader(http.StatusBadRequest)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})

			_, _ = DownloadFile(ac, tt.sources, "/tmp/dest", "", "", false, tt.workSessionID)

			assertWorkSessionField(t, rawBody, tt.wantKeyPresent, tt.wantWorkSession)
		})
	}
}

func TestPollTransferStatus_BacksOffThenSucceeds(t *testing.T) {
	t.Parallel()
	// Success=null twice, then success: two tick gaps.
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n < 3 {
			_ = json.NewEncoder(w).Encode(TransferStatusResponse{Success: nil})
			return
		}
		_ = json.NewEncoder(w).Encode(TransferStatusResponse{Success: new(true), Message: "done"})
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	start := time.Now()
	success, message, err := pollTransferStatus(ac, uploadTransfer, testPathID(t, "test-id"), 30*time.Second, testPollTick, nil)
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.True(t, success)
	assert.Equal(t, "done", message)
	assert.Equal(t, int32(3), calls.Load())
	assert.GreaterOrEqual(t, elapsed, 2*testPollTick, "two waits should sum to at least two ticks")
}

func TestPollTransferStatus_PollsWhileSuccessIsNull(t *testing.T) {
	t.Parallel()
	// The server answers a running transfer with HTTP 200 and the literal body
	// {"success": null, "message": null}; only true/false is terminal. Written
	// as raw JSON so the test pins the wire shape, not what our own struct
	// encodes to.
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n < 3 {
			_, _ = w.Write([]byte(`{"success": null, "message": null}`))
			return
		}
		_, _ = w.Write([]byte(`{"success": false, "message": "Permission denied"}`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	success, message, err := pollTransferStatus(ac, uploadTransfer, testPathID(t, "test-id"), 30*time.Second, testPollTick, nil)

	require.NoError(t, err)
	assert.False(t, success)
	assert.Equal(t, "Permission denied", message)
	assert.Equal(t, int32(3), calls.Load(), "a null success must be polled again, not read as a result")
}

func TestPollTransferStatus_FatalErrorNoRetry(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"detail": "permission denied"})
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	success, _, err := pollTransferStatus(ac, uploadTransfer, testPathID(t, "test-id"), 30*time.Second, testPollTick, nil)

	require.Error(t, err)
	assert.False(t, success)
	assert.Equal(t, int32(1), calls.Load(), "fatal error must not be retried")
}

func TestPollTransferStatus_ThrottleMidTransferDoesNotEndWait(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch calls.Add(1) {
		case 1:
			_, _ = w.Write([]byte(`{"success": null, "message": null}`))
		case 2:
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]string{"detail": "throttled"})
		default:
			_, _ = w.Write([]byte(`{"success": true, "message": "done"}`))
		}
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	success, message, err := pollTransferStatus(ac, uploadTransfer, testPathID(t, "test-id"), 30*time.Second, testPollTick, nil)

	require.NoError(t, err)
	assert.True(t, success)
	assert.Equal(t, "done", message)
	assert.Equal(t, int32(3), calls.Load())
}

func TestPollTransferStatus_ThrottleBudgetIsBounded(t *testing.T) {
	const (
		timeout = 200 * time.Millisecond
		tick    = 5 * time.Millisecond
		// Far past what the budget allows, so an unbounded budget fails on the
		// 403 here instead of hanging the test.
		maxCalls = 50
	)
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > maxCalls {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]string{"detail": "throttled"})
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	start := time.Now()
	success, _, err := pollTransferStatus(ac, uploadTransfer, testPathID(t, "test-id"), timeout, tick, nil)
	elapsed := time.Since(start)

	require.ErrorContains(t, err, "timed out")
	assert.False(t, success)
	assert.Greater(t, elapsed, timeout, "a 429 must extend the deadline")
	assert.Less(t, elapsed, utils.ThrottleCeiling(timeout, tick))
}

func TestPollTransferStatus_ConsecutiveFailuresEndWait(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	success, _, err := pollTransferStatus(ac, uploadTransfer, testPathID(t, "test-id"), 30*time.Second, time.Millisecond, nil)

	require.ErrorContains(t, err, "failed to check transfer status")
	assert.False(t, success)
	assert.Equal(t, int32(utils.MaxConsecutivePollFailures), calls.Load())
}

func TestPollTransferStatus_SuccessfulPollResetsFailureCount(t *testing.T) {
	t.Parallel()
	failuresBeforeCap := utils.MaxConsecutivePollFailures - 1
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case n == failuresBeforeCap+1:
			_, _ = w.Write([]byte(`{"success": null, "message": null}`))
		case n <= 2*failuresBeforeCap+1:
			w.WriteHeader(http.StatusBadGateway)
		default:
			_, _ = w.Write([]byte(`{"success": true, "message": "done"}`))
		}
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	success, message, err := pollTransferStatus(ac, uploadTransfer, testPathID(t, "test-id"), 30*time.Second, time.Millisecond, nil)

	require.NoError(t, err)
	assert.True(t, success)
	assert.Equal(t, "done", message)
	assert.Equal(t, int32(2*failuresBeforeCap+2), calls.Load())
}

func TestPollTransferStatus_ThrottlesDoNotCountAsFailures(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) <= utils.MaxConsecutivePollFailures {
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]string{"detail": "throttled"})
			return
		}
		_, _ = w.Write([]byte(`{"success": true, "message": "done"}`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	success, message, err := pollTransferStatus(ac, uploadTransfer, testPathID(t, "test-id"), 30*time.Second, time.Millisecond, nil)

	require.NoError(t, err)
	assert.True(t, success)
	assert.Equal(t, "done", message)
}

func TestPollTransferStatus_ThrottleDoesNotResetFailureCount(t *testing.T) {
	t.Parallel()
	failuresBeforeCap := utils.MaxConsecutivePollFailures - 1
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if int(calls.Add(1)) == failuresBeforeCap+1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]string{"detail": "throttled"})
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	success, _, err := pollTransferStatus(ac, uploadTransfer, testPathID(t, "test-id"), 30*time.Second, time.Millisecond, nil)

	require.ErrorContains(t, err, "failed to check transfer status")
	assert.False(t, success)
	assert.Equal(t, int32(utils.MaxConsecutivePollFailures+1), calls.Load())
}

func TestPollTransferStatus_ParseFailureReturnsEmptyMessage(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// message decodes before success hits the *bool type error, so a
		// partially filled struct would still carry "stale".
		_, _ = w.Write([]byte(`{"message": "stale", "success": {}}`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	success, message, err := pollTransferStatus(ac, uploadTransfer, testPathID(t, "test-id"), 30*time.Second, testPollTick, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to parse transfer status response")
	assert.False(t, success)
	assert.Empty(t, message)
}

func TestPollTransferStatus_TimesOut(t *testing.T) {
	t.Parallel()
	// Server never completes (success=null). With a timeout below the initial
	// poll interval, the deadline check breaks before the first sleep, so a
	// single poll happens and the timeout error is returned.
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(TransferStatusResponse{Success: nil})
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	success, _, err := pollTransferStatus(ac, uploadTransfer, testPathID(t, "test-id"), 50*time.Millisecond, pollTick, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "timed out")
	assert.False(t, success)
	assert.Equal(t, int32(1), calls.Load())
}

func TestFetchFromURLToFile_RetriesRetryableStatuses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		firstStatus int
	}{
		{name: "request timeout", firstStatus: http.StatusRequestTimeout},
		{name: "too many requests", firstStatus: http.StatusTooManyRequests},
		{name: "bad gateway", firstStatus: http.StatusBadGateway},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			httpClient := testutil.HandlerClient(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 {
					w.WriteHeader(tt.firstStatus)
					return
				}
				_, _ = w.Write([]byte("payload"))
			}))

			path := filepath.Join(t.TempDir(), "out")
			var written int64
			var err error
			synctest.Test(t, func(t *testing.T) {
				written, err = fetchFromURLToFile(&client.AlpaconClient{HTTPClient: httpClient, BaseURL: testutil.StubBaseURL}, downloadSource{legacyURL: testutil.StubBaseURL}, path, 3)
			})

			require.NoError(t, err)
			assert.Equal(t, int64(len("payload")), written)
			assert.Equal(t, int32(2), calls.Load(), "the status is retryable")
		})
	}
}

func TestFetchFromURLToFile_StopsAtTheAttemptBudget(t *testing.T) {
	defer swapDownloadRetryDelays(time.Millisecond, 2*time.Millisecond)()

	tests := []struct {
		name        string
		maxAttempts int
		statusFor   func(call int32) int
		wantCalls   int32
		wantErr     string
	}{
		{
			name:        "caller budget",
			maxAttempts: 2,
			statusFor:   func(int32) int { return http.StatusTooManyRequests },
			wantCalls:   2,
			wantErr:     "download failed after 2 attempts (last status: 429)",
		},
		{
			name:        "throttle budget",
			maxAttempts: downloadMaxAttempts,
			statusFor:   func(int32) int { return http.StatusTooManyRequests },
			wantCalls:   throttledMaxAttempts,
			wantErr:     "download failed after 10 attempts (last status: 429)",
		},
		{
			// The throttle budget collapses below the attempts already spent, so the
			// loop has to stop on the first 429 and count what it made, not the budget.
			name:        "throttle budget after other failures",
			maxAttempts: downloadMaxAttempts,
			statusFor: func(call int32) int {
				if call <= throttledMaxAttempts {
					return http.StatusBadGateway
				}
				return http.StatusTooManyRequests
			},
			wantCalls: throttledMaxAttempts + 1,
			wantErr:   "download failed after 11 attempts (last status: 429)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.statusFor(calls.Add(1)))
			}))
			defer ts.Close()

			path := filepath.Join(t.TempDir(), "out")
			_, err := fetchFromURLToFile(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, downloadSource{legacyURL: ts.URL}, path, tt.maxAttempts)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Equal(t, tt.wantCalls, calls.Load(), "the budget is spent, not exceeded")
			_, statErr := os.Stat(path)
			assert.True(t, os.IsNotExist(statErr))
		})
	}
}

func TestFetchFromURLToFile_StopsDrainingAStalledErrorBody(t *testing.T) {
	t.Parallel()
	stall := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(stall) }) }

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write(make([]byte, maxDrainedErrorBody+1))
		w.(http.Flusher).Flush()
		<-stall
	}))
	defer ts.Close()
	defer release() // the handler holds the server open, so it has to run first

	path := filepath.Join(t.TempDir(), "out")
	errCh := make(chan error, 1)
	go func() {
		_, err := fetchFromURLToFile(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, downloadSource{legacyURL: ts.URL}, path, 1)
		errCh <- err
	}()

	select {
	case err := <-errCh:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "client error: 404")
	case <-time.After(5 * time.Second):
		release()
		t.Fatal("the drain read past maxDrainedErrorBody and blocked on the stalled body")
	}
}

func TestBackoffDelay(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		attempt int
		want    time.Duration
	}{
		{name: "no doubling yet", attempt: 0, want: 250 * time.Millisecond},
		{name: "one double", attempt: 1, want: 500 * time.Millisecond},
		{name: "reaches the cap", attempt: 2, want: time.Second},
		{name: "past the cap", attempt: 3, want: time.Second},
		{name: "far past the cap", attempt: 50, want: time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, backoffDelay(tt.attempt, 250*time.Millisecond, time.Second))
		})
	}
}

func TestBackoffDelay_CapsAnInitialAlreadyOverTheLimit(t *testing.T) {
	t.Parallel()
	assert.Equal(t, time.Second, backoffDelay(0, 5*time.Second, time.Second))
	assert.Equal(t, time.Second, backoffDelay(3, 5*time.Second, time.Second))
}

func TestCompleteSingleUpload_RefusesAnUploadIDThatIsNotOneSegment(t *testing.T) {
	t.Parallel()
	ts := testutil.NewNoRequestServer(t)
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	file := strings.NewReader("unread")
	_, err := completeSingleUpload(ac, "server-1", []byte(`{"id":"../x"}`), file, 6)
	require.ErrorIs(t, err, api.ErrUnusableID)
	assert.Equal(t, 6, file.Len())
}

func TestCompleteSingleUpload_TriggersAndPollsTheTrimmedUploadID(t *testing.T) {
	t.Parallel()
	var paths sync.Map
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths.Store(r.URL.Path, true)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(TransferStatusResponse{Success: new(true), Message: "completed"})
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	_, err := completeSingleUpload(ac, "server-1", []byte(`{"id":" id-1 ","upload_url":"`+testutil.StorageHost(ts.URL)+`/put"}`), strings.NewReader(""), 0)
	require.NoError(t, err)
	for _, path := range []string{"/api/webftp/uploads/id-1/upload/", "/api/webftp/uploads/id-1/status/"} {
		_, sent := paths.Load(path)
		assert.True(t, sent, "no request reached %s", path)
	}
}

func TestCompleteBulkUpload_RefusesAnUploadIDThatIsNotOneSegment(t *testing.T) {
	t.Parallel()
	ts := testutil.NewNoRequestServer(t)
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	opened := false
	open := func() ([]io.Reader, []int64, func(), error) {
		opened = true
		return []io.Reader{strings.NewReader(""), strings.NewReader("")}, []int64{0, 0}, func() {}, nil
	}

	results, err := completeBulkUpload(ac, "server-1", []byte(`[{"id":"id-1"},{"id":"../x"}]`), open)

	require.ErrorIs(t, err, api.ErrUnusableID)
	assert.False(t, opened, "the files must not be read for an upload that is refused")
	require.Len(t, results, 2)
	assert.Equal(t, "id-1", results[0].FileID)
	assert.Equal(t, TransferFailed, results[0].Status)
	assert.Equal(t, "not started: the server returned an unusable ID for another file in the batch", results[0].Message)
	assert.Empty(t, results[1].FileID)
}

func TestCompleteBulkUpload_RefusesABadUploadIDAndNamesTheUsableOnes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
	}{
		{name: "bad id after a usable one", body: `[{"id":"id-1"},{"id":"../x"}]`},
		{name: "bad id before a usable one", body: `[{"id":"../x"},{"id":"id-1"}]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := testutil.NewNoRequestServer(t)
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			opened := false
			open := func() ([]io.Reader, []int64, func(), error) {
				opened = true
				return []io.Reader{strings.NewReader(""), strings.NewReader("")}, []int64{0, 0}, func() {}, nil
			}

			_, err := completeBulkUpload(ac, "server-1", []byte(tt.body), open)

			require.ErrorIs(t, err, api.ErrUnusableID)
			assert.Equal(t, []utils.CreatedStep{{Step: "upload", ID: "id-1"}}, utils.CreatedSteps(err))
			assert.False(t, opened, "the files must not be read for an upload that is refused")
		})
	}
}

func TestCompleteSingleDownload_BadCommandIDStillNamesTheDownload(t *testing.T) {
	t.Parallel()
	ts := testutil.NewNoRequestServer(t)
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, result, err := completeSingleDownloadWith(ac, "server-1", []byte(`{"id":"id-1","command":"../x"}`), nil)

	require.ErrorIs(t, err, api.ErrUnusableID)
	assert.Equal(t, []utils.CreatedStep{{Step: "download", ID: "id-1"}}, utils.CreatedSteps(err))
	assert.Equal(t, "id-1", result.FileID)
}

func TestCompleteBulkUpload_TriggersAndPollsTheTrimmedUploadIDs(t *testing.T) {
	t.Parallel()
	var triggerReq BulkUploadTriggerRequest
	var statusPaths sync.Map
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&triggerReq)
			w.WriteHeader(http.StatusCreated)
			return
		}
		statusPaths.Store(r.URL.Path, true)
		_ = json.NewEncoder(w).Encode(TransferStatusResponse{Success: new(true), Message: "completed"})
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	open := func() ([]io.Reader, []int64, func(), error) {
		return []io.Reader{strings.NewReader("")}, []int64{0}, func() {}, nil
	}

	_, err := completeBulkUpload(ac, "server-1", []byte(`[{"id":" id-1 ","upload_url":"`+testutil.StorageHost(ts.URL)+`/put"}]`), open)

	require.NoError(t, err)
	assert.Equal(t, []string{"id-1"}, triggerReq.IDs)
	_, polled := statusPaths.Load("/api/webftp/uploads/id-1/status/")
	assert.True(t, polled, "status must be polled at the trimmed ID")
}

// noDownloadRequestClient fails the test on any request and answers it with a
// finished command, so a missed check ends the download instead of polling on.
func noDownloadRequestClient(t *testing.T) *client.AlpaconClient {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"error"}`))
	}))
	t.Cleanup(ts.Close)
	return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
}

func TestCompleteDownloads_DoNotFetchARefusedCommand(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"rejected", "denied"} {
		for _, mode := range []downloadMode{singleDownload, bulkDownload} {
			t.Run(string(mode)+" "+status, func(t *testing.T) {
				t.Parallel()

				dest := t.TempDir()

				fetched, err := runCompleteDownload(t, mode, refusedOutcome(status), dest)

				var rejected *event.CommandRejectedError
				require.ErrorAs(t, err, &rejected)
				assert.False(t, fetched, "a refused command must not fetch the file")
				entries, readErr := os.ReadDir(dest)
				require.NoError(t, readErr)
				assert.Empty(t, entries, "a refused download leaves nothing in dest")
			})
		}
	}
}

func TestCompleteDownloads_StopOnAFailedCommandWithItsResult(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		outcome map[string]any
		want    string
	}{
		{
			name:    "completed with success false",
			outcome: map[string]any{"id": "cmd-1", "status": "completed", "success": false, "result": "there is no corresponding alice groupname in this server\n"},
			want:    "there is no corresponding alice groupname in this server",
		},
		{
			name:    "completed with success false and no result",
			outcome: map[string]any{"id": "cmd-1", "status": "completed", "success": false, "result": ""},
			want:    "download command failed on the server",
		},
		{
			name:    "completed with success false and a blank result",
			outcome: map[string]any{"id": "cmd-1", "status": "completed", "success": false, "result": " \n"},
			want:    "download command failed on the server",
		},
		{
			name:    "success status with success false",
			outcome: map[string]any{"id": "cmd-1", "status": "success", "success": false, "result": "permission denied"},
			want:    "permission denied",
		},
		{
			name:    "failed without success",
			outcome: map[string]any{"id": "cmd-1", "status": "failed", "result": "/a: No such file or directory"},
			want:    "/a: No such file or directory",
		},
		{
			name:    "a result naming the presigned URL",
			outcome: map[string]any{"id": "cmd-1", "status": "completed", "success": false, "result": `Put "` + presignedURL + `": dial tcp: connection refused`},
			want:    "download command failed on the server; its output is not shown because it names a URL that may carry credentials",
		},
		{
			name:    "a result naming credentials without a scheme",
			outcome: map[string]any{"id": "cmd-1", "status": "completed", "success": false, "result": `redirect to "//alice:secret@host/a": invalid URL escape`},
			want:    "download command failed on the server; its output is not shown because it names a URL that may carry credentials",
		},
		{
			name:    "stuck",
			outcome: map[string]any{"id": "cmd-1", "status": "stuck", "result": ""},
			want:    "command failed with status: stuck",
		},
		{
			name:    "error",
			outcome: map[string]any{"id": "cmd-1", "status": "error", "result": ""},
			want:    "command failed with status: error",
		},
		{
			name:    "cancelled",
			outcome: map[string]any{"id": "cmd-1", "status": "cancelled", "result": ""},
			want:    "command failed with status: cancelled",
		},
		{
			name:    "stuck with a phase",
			outcome: map[string]any{"id": "cmd-1", "status": "stuck", "error_phase": "agent_disconnected", "result": ""},
			want:    "command failed: [agent_disconnected] agent never acknowledged the command (likely disconnected) (status=stuck)",
		},
		{
			name:    "a status the CLI does not know",
			outcome: map[string]any{"id": "cmd-1", "status": "awaiting_approval", "result": ""},
			want:    "unexpected download command status: awaiting_approval",
		},
	}
	for _, tt := range tests {
		for _, mode := range []downloadMode{singleDownload, bulkDownload} {
			t.Run(string(mode)+" "+tt.name, func(t *testing.T) {
				t.Parallel()

				dest := t.TempDir()

				fetched, err := runCompleteDownload(t, mode, tt.outcome, dest)

				require.EqualError(t, err, tt.want)
				assert.False(t, fetched, "a failed command produced nothing to fetch")
				entries, readErr := os.ReadDir(dest)
				require.NoError(t, readErr)
				assert.Empty(t, entries, "a failed download leaves nothing in dest")
			})
		}
	}
}

func TestCompleteDownloads_FetchAfterASuccessfulCommand(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		outcome map[string]any
	}{
		{name: "completed with success true", outcome: map[string]any{"id": "cmd-1", "status": "completed", "success": true}},
		{name: "completed without a success field", outcome: map[string]any{"id": "cmd-1", "status": "completed", "result": "done"}},
		{name: "success status", outcome: map[string]any{"id": "cmd-1", "status": "success", "success": true}},
	}
	for _, tt := range tests {
		for _, mode := range []downloadMode{singleDownload, bulkDownload} {
			t.Run(string(mode)+" "+tt.name, func(t *testing.T) {
				t.Parallel()

				dest := t.TempDir()

				fetched, err := runCompleteDownload(t, mode, tt.outcome, dest)

				require.NoError(t, err)
				assert.True(t, fetched, "a successful command's file must be fetched")
				assert.FileExists(t, filepath.Join(dest, "a"))
			})
		}
	}
}

type downloadMode string

const (
	singleDownload downloadMode = "single"
	bulkDownload   downloadMode = "bulk"
)

func runCompleteDownload(t *testing.T, mode downloadMode, outcome map[string]any, dest string) (fetched bool, err error) {
	t.Helper()
	var hit atomic.Bool
	ac := commandOutcomeClient(t, outcome, func() { hit.Store(true) })
	postBody := []byte(`{"id":"download-1","command":"cmd-1","download_url":"` + ac.BaseURL + `/download"}`)
	synctest.Test(t, func(t *testing.T) {
		if mode == singleDownload {
			_, _, err = completeSingleDownload(ac, "server-1", postBody, remoteFile{path: "/a", name: "a"}, dest, false)
			return
		}
		_, err = completeBulkDownload(ac, "server-1", postBody, dest)
	})
	return hit.Load(), err
}

func refusedOutcome(status string) map[string]any {
	outcome := map[string]any{"id": "cmd-1", "status": status, "result": "account denied"}
	if status == "denied" {
		outcome["denial_code"] = "account_not_resolved"
	} else {
		outcome["rejection_cause"] = "risk_denied"
	}
	return outcome
}

func commandOutcomeClient(t *testing.T, outcome map[string]any, fetched func()) *client.AlpaconClient {
	t.Helper()
	zipBody := createTestZip(t, map[string]string{"a": "content"})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/events/commands/cmd-1/":
			_ = json.NewEncoder(w).Encode(outcome)
		case "/download":
			fetched()
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(zipBody)
		default:
			success := (outcome["status"] == "completed" || outcome["status"] == "success") && outcome["success"] != false
			_ = json.NewEncoder(w).Encode(TransferStatusResponse{Success: &success})
		}
	})
	// In memory, so the poll's first tick runs on the synctest clock.
	return &client.AlpaconClient{HTTPClient: testutil.HandlerClient(handler), BaseURL: testutil.StubBaseURL}
}

func TestCompleteDownload_RefusesAServerIDThatIsNotOneSegment(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
	}{
		{name: "transfer ID", body: `{"id":"../x","command":"cmd-1"}`},
		{name: "command ID", body: `{"id":"dl-1","command":"../x"}`},
	}
	for _, tc := range tests {
		t.Run("single "+tc.name, func(t *testing.T) {
			t.Parallel()
			ac := noDownloadRequestClient(t)

			_, _, err := completeSingleDownload(ac, "server-1", []byte(tc.body), remoteFile{path: "/remote/file", name: "file"}, t.TempDir(), false)

			require.ErrorIs(t, err, api.ErrUnusableID)
			assert.NotErrorIs(t, err, utils.ErrInvalidID)
		})
		t.Run("bulk "+tc.name, func(t *testing.T) {
			t.Parallel()
			ac := noDownloadRequestClient(t)

			_, err := completeBulkDownload(ac, "server-1", []byte(tc.body), t.TempDir())

			require.ErrorIs(t, err, api.ErrUnusableID)
			assert.NotErrorIs(t, err, utils.ErrInvalidID)
		})
	}
}

// TestUploadContentAsSendsTheGivenBytesToTheExactPath pins what the one-step
// --file upload relies on: the bytes PUT are the bytes passed in, the remote
// path splits into basename and directory, and allow_overwrite follows the
// caller rather than defaulting to true as edit's upload does.
func TestUploadContentAsSendsTheGivenBytesToTheExactPath(t *testing.T) {
	t.Parallel()
	for name, overwrite := range map[string]bool{"keep_existing": false, "overwrite": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var (
				mu        sync.Mutex
				uploadReq UploadRequest
				putBody   []byte
			)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.Contains(r.URL.Path, "/api/servers/servers"):
					_ = json.NewEncoder(w).Encode(api.ListResponse[server.ServerDetails]{
						Count:   1,
						Results: []server.ServerDetails{{ID: "srv-123", Name: "prod"}},
					})
				case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/uploads/":
					mu.Lock()
					_ = json.NewDecoder(r.Body).Decode(&uploadReq)
					mu.Unlock()
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(UploadResponse{
						ID:        "upload-1",
						UploadURL: "http://" + testutil.StorageHost(r.Host) + "/s3/deploy.sh",
					})
				case r.Method == http.MethodPut && r.URL.Path == "/s3/deploy.sh":
					body, _ := io.ReadAll(r.Body)
					mu.Lock()
					putBody = body
					mu.Unlock()
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/status/"):
					_ = json.NewEncoder(w).Encode(TransferStatusResponse{Success: new(true)})
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/upload"):
					w.WriteHeader(http.StatusOK)
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			content := []byte("#!/bin/bash\necho deploy\n")
			created, err := UploadContentAs(ac, "prod", "/opt/app/deploy.sh", content, "root", "ops", "ws-1", overwrite)
			require.NoError(t, err)
			assert.Equal(t, utils.CreatedStep{Step: "upload", ID: "upload-1"}, created)

			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, content, putBody)
			assert.Equal(t, int64(len(content)), uploadReq.DeclaredSize)
			assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256(content)), uploadReq.ExpectedSHA256)
			assert.Equal(t, "deploy.sh", uploadReq.Name)
			assert.Equal(t, "/opt/app/", uploadReq.Path)
			assert.Equal(t, "srv-123", uploadReq.Server)
			assert.Equal(t, "root", uploadReq.Username)
			assert.Equal(t, "ops", uploadReq.Groupname)
			assert.Equal(t, overwrite, uploadReq.AllowOverwrite)
			assert.False(t, uploadReq.AllowUnzip)
			assert.Equal(t, "ws-1", uploadReq.WorkSession)
		})
	}
}

func TestSettledResultClassifiesTransferErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		kind        transferKind
		err         error
		status      string
		wantMessage bool
	}{
		{
			name: "download command timeout", kind: downloadTransfer, err: &event.ClientTimeoutError{},
			status: TransferFailed, wantMessage: true,
		},
		{
			name: "upload status wait timeout", kind: uploadTransfer,
			err:    fmt.Errorf("upload transfer status check failed: %w", &transferPendingError{errors.New("timed out")}),
			status: TransferPending,
		},
		{
			name: "unread upload status", kind: uploadTransfer,
			err:    fmt.Errorf("upload transfer status check failed: %w", &unconfirmedError{errors.New("failed to check transfer status: 404")}),
			status: TransferPending,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := settledResult(tt.kind, "t-1", tt.err)

			assert.Equal(t, tt.status, result.Status)
			if tt.wantMessage {
				assert.NotEmpty(t, result.Message)
			} else {
				assert.Empty(t, result.Message)
			}
		})
	}
}

func TestUploadResultsKeepsSlotsThatDoNotPairWithTheSources(t *testing.T) {
	t.Parallel()
	results := []TransferResult{{FileID: "t-1", Status: TransferFailed}, {FileID: "t-2", Status: TransferFailed}, {FileID: "t-3", Status: TransferFailed}}

	named := uploadResults(results, []string{"/a.sh", "/b.sh"}, "my-server", "/tmp/", []string{"a.sh", "b.sh"})

	assert.Equal(t, []TransferResult{
		{Destination: "my-server:/tmp/", FileID: "t-1", Status: TransferFailed},
		{Destination: "my-server:/tmp/", FileID: "t-2", Status: TransferFailed},
		{Destination: "my-server:/tmp/", FileID: "t-3", Status: TransferFailed},
	}, named)
}

type statusErr int

func (e statusErr) Error() string       { return "response body cut short" }
func (e statusErr) HTTPStatusCode() int { return int(e) }

func TestUnconfirmedIfAcceptedLeavesPendingAnAnswerTheServerMayHaveActedOn(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		err       error
		connected bool
		status    string
	}{
		{name: "ok whose body was lost", err: statusErr(http.StatusOK), status: TransferPending},
		{name: "accepted whose body was lost", err: statusErr(http.StatusAccepted), status: TransferPending},
		{name: "gateway timeout", err: statusErr(http.StatusGatewayTimeout), status: TransferPending},
		{name: "bad gateway", err: statusErr(http.StatusBadGateway), status: TransferPending},
		{name: "redirect the client refused to follow", err: statusErr(http.StatusSeeOther), status: TransferPending},
		{name: "unavailable never processed", err: statusErr(http.StatusServiceUnavailable), status: TransferFailed},
		{name: "refused", err: statusErr(http.StatusForbidden), status: TransferFailed},
		{name: "no connection", err: errors.New("connection refused"), status: TransferFailed},
		{name: "connection lost before the answer", err: errors.New("wsarecv: connection reset"), connected: true, status: TransferPending},
		{name: "refused over a connection", err: statusErr(http.StatusForbidden), connected: true, status: TransferFailed},
		{name: "accepted", connected: true, status: TransferCompleted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := settledResult(uploadTransfer, "t-1", unconfirmedIfAccepted(tt.err, tt.connected))

			assert.Equal(t, tt.status, result.Status)
		})
	}
}

func TestUploadTriggerIsPendingOnlyOnceItCouldHaveLeft(t *testing.T) {
	t.Parallel()
	hangUp := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	})
	answerLost := httptest.NewServer(hangUp)
	t.Cleanup(answerLost.Close)

	silent, err := net.Listen("tcp", "127.0.0.1:0") // accepts in the backlog and never answers the handshake
	require.NoError(t, err)
	t.Cleanup(func() { _ = silent.Close() })

	tests := []struct {
		name   string
		url    string
		status string
	}{
		{name: "answer lost after the request", url: answerLost.URL, status: TransferPending},
		{name: "TLS handshake timeout", url: "https://" + silent.Addr().String(), status: TransferFailed},
	}
	sends := map[string]func(context.Context, *client.AlpaconClient) ([]byte, error){
		"single": func(ctx context.Context, ac *client.AlpaconClient) ([]byte, error) {
			return ac.SendGetRequestWithContext(ctx, uploadAPIURL)
		},
		"bulk": func(ctx context.Context, ac *client.AlpaconClient) ([]byte, error) {
			return ac.SendPostRequestWithContext(ctx, uploadBulkTriggerURL, &BulkUploadTriggerRequest{})
		},
	}
	for _, tt := range tests {
		for kind, send := range sends {
			t.Run(tt.name+" "+kind, func(t *testing.T) {
				t.Parallel()
				ac := &client.AlpaconClient{HTTPClient: &http.Client{Transport: &http.Transport{TLSHandshakeTimeout: 50 * time.Millisecond}}, BaseURL: tt.url}

				err := sendTrigger(func(ctx context.Context) ([]byte, error) { return send(ctx, ac) })

				require.Error(t, err)
				assert.Equal(t, tt.status, settledResult(uploadTransfer, "t-1", err).Status)
			})
		}
	}
}

func TestUploadTriggerForgetsAnAttemptTheServerAnswered(t *testing.T) {
	t.Parallel()
	errDial := errors.New("dial refused")
	tests := []struct {
		name   string
		status int // the first attempt's answer, 0 when it was lost
		want   string
	}{
		{name: "rejected and renewed before the replay failed to connect", status: http.StatusUnauthorized, want: TransferFailed},
		{name: "unanswered before the replay failed to connect", want: TransferPending},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.status != 0 {
					w.WriteHeader(tt.status)
					return
				}
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Errorf("hijack: %v", err)
					return
				}
				_ = conn.Close()
			}))
			t.Cleanup(ts.Close)
			post := func(ctx context.Context, transport *http.Transport) error {
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL, strings.NewReader("{}"))
				if err != nil {
					return err
				}
				resp, err := transport.RoundTrip(req)
				if err == nil {
					_ = resp.Body.Close()
				}
				return err
			}

			err := sendTrigger(func(ctx context.Context) ([]byte, error) {
				_ = post(ctx, &http.Transport{DisableKeepAlives: true})
				if tt.status == http.StatusUnauthorized {
					client.NotifyRenewal(ctx) // as the client does before it replays a rejected token
				}
				return nil, post(ctx, &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, errDial }})
			})

			require.ErrorIs(t, err, errDial)
			assert.Equal(t, tt.want, settledResult(uploadTransfer, "t-1", err).Status)
		})
	}
}

func TestUploadTriggerStaysPendingWhenARedirectAfterItFailsToConnect(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/upload/" {
			w.Header().Set("Connection", "close") // the redirect's hop dials again
			http.Redirect(w, r, "/status/", http.StatusSeeOther)
		}
	}))
	t.Cleanup(ts.Close)
	errDial := errors.New("dial refused")
	var dials atomic.Int32
	dialer := &net.Dialer{}
	httpClient := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dials.Add(1) > 1 {
			return nil, errDial
		}
		return dialer.DialContext(ctx, network, addr)
	}}}

	err := sendTrigger(func(ctx context.Context) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/upload/", nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer token")
		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
		return nil, nil
	})

	require.ErrorIs(t, err, errDial)
	assert.Equal(t, TransferPending, settledResult(uploadTransfer, "t-1", err).Status)
}

func TestUploadTriggerStaysPendingWhenAReplayFollowsAnUnansweredAttempt(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch hits.Add(1) {
		case 1: // warms the connection the trigger reuses
		case 2:
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
		default:
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	t.Cleanup(ts.Close)
	httpClient := &http.Client{Transport: &http.Transport{}}
	get := func(ctx context.Context) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
		if err != nil {
			return nil, err
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= http.StatusBadRequest {
			return nil, statusErr(resp.StatusCode)
		}
		return nil, nil
	}
	_, err := get(context.Background())
	require.NoError(t, err)

	err = sendTrigger(get)

	require.Equal(t, int32(3), hits.Load(), "the transport must replay the unanswered GET")
	assert.Equal(t, TransferPending, settledResult(uploadTransfer, "t-1", err).Status)
}

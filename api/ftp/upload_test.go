package ftp

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type uploadFixtures struct {
	Create, Bulk struct {
		Path string
		Body map[string]any
	}
	Fields map[string]json.RawMessage
	Legacy json.RawMessage
}

func readUploads(t *testing.T) uploadFixtures {
	t.Helper()
	b, err := os.ReadFile("testdata/uploads.json")
	require.NoError(t, err)
	var f uploadFixtures
	require.NoError(t, json.Unmarshal(b, &f))
	return f
}

func TestUploadDeclaredBody(t *testing.T) {
	t.Parallel()
	f := readUploads(t)
	for _, tc := range []struct {
		name     string
		response json.RawMessage
		checksum string
	}{
		{"released", f.Legacy, ""},
		{"unsigned", f.Fields["unsignedS3Upload"], ""},
		{"null headers", f.Fields["legacyNullUpload"], ""},
		{"signed", f.Fields["upload"], "ungWv48Bz+pBQUDeXa4iI7ADYaOWF3qctBD/YfIAFa0="},
		{"extra fields", json.RawMessage(`{"upload_url":"https://files.example/fixture/abc.txt","upload_headers":{"Authorization":"ignore","Cookie":"ignore","Content-Type":"ignore","x-amz-checksum-sha256":"server-value"}}`), "server-value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := filepath.Join(t.TempDir(), "abc.txt")
			require.NoError(t, os.WriteFile(src, []byte("abc"), 0600))
			var puts int
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, Token: "test", HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
				switch r.URL.Path {
				case "/api/servers/servers/":
					return 200, `{"count":1,"results":[{"id":"10000000-0000-4000-8000-000000000001","name":"my-server"}]}`
				case f.Create.Path:
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode create: %v", err)
						return 500, ""
					}
					for k, v := range f.Create.Body {
						assert.Equal(t, v, body[k], k)
					}
					if err := os.WriteFile(src, []byte("xyz"), 0600); err != nil {
						t.Errorf("change source: %v", err)
						return 500, ""
					}
					return 201, fmt.Sprintf(`{"id":"id",%s`, tc.response[1:])
				case "/fixture/abc.txt":
					puts++
					assert.Equal(t, "PUT", r.Method)
					assert.Equal(t, int64(3), r.ContentLength)
					data, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read upload: %v", err)
						return 500, ""
					}
					assert.Equal(t, "abc", string(data))
					want := http.Header{}
					if tc.checksum != "" {
						want.Set("x-amz-checksum-sha256", tc.checksum)
					}
					assert.Equal(t, want, r.Header)
					return 200, ""
				case uploadAPIURL + "id/upload/":
					return 200, `{}`
				case uploadAPIURL + "id/status/":
					return 200, `{"success":true,"message":null}`
				default:
					t.Error("unexpected request")
					return 400, ""
				}
			})}
			_, err := UploadFile(ac, []string{src}, "my-server:/srv/incoming", "", "", false, "")
			require.NoError(t, err)
			assert.Equal(t, 1, puts)
		})
	}
}

func TestUploadTransportDiscovery(t *testing.T) {
	t.Parallel()
	f := readUploads(t)
	for name, fields := range map[string]string{
		"local":      string(f.Fields["nonS3Upload"]),
		"workspace":  `{"upload_url":"http://stub.invalid/api/webftp/uploads/id/upload/"}`,
		"no grant":   `{"upload_url":null}`,
		"other host": `{"upload_url":"https://other.example/api/webftp/uploads/id/upload/?key=marker"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
				if r.URL.Path == uploadAPIURL {
					return 201, `{"id":"id",` + fields[1:]
				}
				t.Error("unexpected PUT, trigger or status")
				return 403, ""
			})}
			result, err := executeSingleUpload(ac, &UploadRequest{Name: "abc.txt"}, strings.NewReader("abc"))
			require.Error(t, err)
			assert.Equal(t, "id", result.FileID)
			assert.Equal(t, TransferFailed, result.Status)
			if name == "no grant" {
				assert.ErrorContains(t, err, "Check the upload permission")
			} else {
				assert.ErrorContains(t, err, "unsupported")
			}
		})
	}
}

func TestUploadEmptyAndArchive(t *testing.T) {
	t.Parallel()
	for _, folder := range []bool{false, true} {
		t.Run(map[bool]string{true: "archive", false: "empty"}[folder], func(t *testing.T) {
			t.Parallel()
			var create, put []byte
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/servers/servers/":
					_, _ = io.WriteString(w, `{"count":1,"results":[{"id":"srv","name":"my-server"}]}`)
				case uploadAPIURL:
					create, _ = io.ReadAll(r.Body)
					w.WriteHeader(201)
					_, _ = fmt.Fprintf(w, `{"id":"id","upload_url":"http://%s/store"}`, r.Host)
				case "/store":
					if !folder {
						assert.Equal(t, "0", r.Header.Get("Content-Length"))
					}
					assert.Empty(t, r.TransferEncoding)
					put, _ = io.ReadAll(r.Body)
					assert.Equal(t, fmt.Sprint(len(put)), r.Header.Get("Content-Length"))
				case uploadAPIURL + "id/upload/":
					_, _ = io.WriteString(w, `{}`)
				case uploadAPIURL + "id/status/":
					_, _ = io.WriteString(w, `{"success":true}`)
				default:
					t.Error("unexpected request")
					w.WriteHeader(400)
				}
			}))
			ac := &client.AlpaconClient{BaseURL: ts.URL, HTTPClient: ts.Client()}
			dir := t.TempDir()
			file := filepath.Join(dir, "empty")
			require.NoError(t, os.WriteFile(file, nil, 0600))
			var err error
			if folder {
				_, err = UploadFolder(ac, []string{dir}, "my-server:/tmp/", "", "", false, "")
			} else {
				_, err = UploadFile(ac, []string{file}, "my-server:/tmp/", "", "", false, "")
			}
			ts.Close()
			require.NoError(t, err)
			var body struct {
				Size   *int64 `json:"declared_size"`
				Digest string `json:"expected_sha256"`
			}
			require.NoError(t, json.Unmarshal(create, &body))
			require.NotNil(t, body.Size)
			require.NotNil(t, put)
			if folder {
				assert.True(t, bytes.HasPrefix(put, []byte("PK")), "zip length %d", len(put))
			} else {
				assert.Empty(t, put)
				assert.Equal(t, int64(0), *body.Size)
				assert.Equal(t, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", body.Digest)
			}
			assert.Equal(t, int64(len(put)), *body.Size)
			assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256(put)), body.Digest)
		})
	}
}

func TestBulkUploadCompatibility(t *testing.T) {
	t.Parallel()
	f := readUploads(t)
	ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
		assert.Equal(t, f.Bulk.Path, r.URL.Path)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode create: %v", err)
			return 500, ""
		}
		for k, v := range f.Bulk.Body {
			assert.Equal(t, v, body[k], k)
		}
		assert.NotContains(t, body, "files")
		assert.NotContains(t, body, "declared_size")
		assert.NotContains(t, body, "expected_sha256")
		return 403, "{}"
	})}
	_, err := executeBulkUpload(ac, &BulkUploadRequest{Server: "10000000-0000-4000-8000-000000000001", Path: "/srv/incoming", Names: []string{"abc.txt", "empty.txt"}}, nil, nil)
	require.Error(t, err)
}

func TestSingleUploadRewindsBeforeDeclaring(t *testing.T) {
	t.Parallel()
	f := readUploads(t)
	r := strings.NewReader("abc")
	_, err := r.Seek(2, io.SeekStart)
	require.NoError(t, err)
	var posted bool
	ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
		posted = true
		assert.Equal(t, "POST", r.Method)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode: %v", err)
			return 500, ""
		}
		for _, key := range []string{"declared_size", "expected_sha256"} {
			assert.Equal(t, f.Create.Body[key], body[key])
		}
		return 403, "{}"
	})}
	_, err = executeSingleUpload(ac, &UploadRequest{Name: "abc.txt"}, r)
	require.Error(t, err)
	assert.True(t, posted)
}

func TestBulkUploadSignedHeaders(t *testing.T) {
	t.Parallel()
	f := readUploads(t)
	var puts int
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		puts++
		assert.Equal(t, "PUT", r.Method)
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, "abc", string(body))
		assert.Equal(t, "ungWv48Bz+pBQUDeXa4iI7ADYaOWF3qctBD/YfIAFa0=", r.Header.Get("x-amz-checksum-sha256"))
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("Cookie"))
	}))

	var triggered bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case uploadBulkAPIURL:
			assert.NotEmpty(t, r.Header.Get("Authorization"))
			response := strings.Replace(string(f.Fields["upload"]), "https://files.example", storage.URL, 1)
			w.WriteHeader(201)
			_, _ = fmt.Fprintf(w, `[{"id":"id",%s]`, response[1:])
		case uploadBulkTriggerURL:
			triggered = true
			w.WriteHeader(201)
		case uploadAPIURL + "id/status/":
			_, _ = io.WriteString(w, `{"success":true}`)
		default:
			t.Error("unexpected request")
			w.WriteHeader(400)
		}
	}))
	ac := &client.AlpaconClient{BaseURL: ts.URL, Token: "test", HTTPClient: ts.Client()}
	_, err := executeBulkUpload(ac, &BulkUploadRequest{Names: []string{"abc.txt"}}, []io.Reader{strings.NewReader("abc")}, []int64{3})
	ts.Close()
	storage.Close()
	assert.Equal(t, 1, puts)
	require.NoError(t, err)
	assert.True(t, triggered)
}

func TestLegacyUploadWithoutPut(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"omitted":                 `{"id":"id"}`,
		"empty string":            `{"id":"id","upload_url":""}`,
		"empty with null headers": `{"id":"id","upload_url":"","upload_headers":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls []string
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
				calls = append(calls, r.Method+" "+r.URL.Path)
				switch r.URL.Path {
				case uploadAPIURL:
					return 201, body
				case uploadAPIURL + "id/upload/":
					return 200, "{}"
				case uploadAPIURL + "id/status/":
					return 200, `{"success":true}`
				default:
					t.Error("unexpected request")
					return 400, ""
				}
			})}
			_, err := executeSingleUpload(ac, &UploadRequest{Name: "file"}, strings.NewReader(""))
			require.NoError(t, err)
			assert.Equal(t, []string{"POST /api/webftp/uploads/", "GET /api/webftp/uploads/id/upload/", "GET /api/webftp/uploads/id/status/"}, calls)
		})
	}
}

func TestUploadSnapshotHasNoDirectoryEntry(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps open files named")
	}
	src := filepath.Join(t.TempDir(), "source")
	require.NoError(t, os.WriteFile(src, []byte("abc"), 0600))
	files, err := PrepareUploadFiles([]string{src})
	require.NoError(t, err)
	defer files.Close()
	f, cleanup, err := files.singleFile()
	require.NoError(t, err)
	defer cleanup()
	assert.NoFileExists(t, f.Name())
}

func TestBulkUploadRefusesTriggerOnAnotherHost(t *testing.T) {
	t.Parallel()
	ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
		t.Errorf("unexpected %s to %s", r.Method, r.Host)
		return 403, ""
	})}
	body := []byte(`[{"id":"file 1","upload_url":"https://other.example/api/webftp/uploads/file%201/upload/"}]`)
	open := func() ([]io.Reader, []int64, func(), error) {
		return []io.Reader{strings.NewReader("abc")}, []int64{3}, func() {}, nil
	}
	results, err := completeBulkUpload(ac, "srv", body, open, false)
	require.Error(t, err)
	require.Len(t, results, 1)
	assert.Contains(t, results[0].Reason(), "unsupported upload transport")
}

func TestUploadRedirectDestination(t *testing.T) {
	t.Parallel()
	for _, code := range []int{307, 308} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()
			var paths []string
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.HandlerClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				switch r.URL.Path {
				case "/start":
					http.Redirect(w, r, "/second", code)
				case "/second":
					http.Redirect(w, r, uploadAPIURL+"id/upload/?key=marker", code)
				default:
					w.WriteHeader(http.StatusForbidden)
				}
			}))}
			_, err := completeSingleUpload(ac, "srv", []byte(`{"id":"id","upload_url":"https://files.example/start"}`), strings.NewReader("abc"), 3, false)
			require.ErrorContains(t, err, "unsupported upload transport")
			assert.Equal(t, []string{"/start", "/second"}, paths)
			assert.NotContains(t, err.Error(), "marker")
		})
	}
}

func TestBulkUploadBodies(t *testing.T) {
	t.Parallel()
	var puts atomic.Int32
	ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/api/servers/servers/":
			return 200, `{"count":1,"results":[{"id":"srv","name":"my-server"}]}`
		case uploadBulkAPIURL:
			return 201, `[{"id":"a","upload_url":"https://files.example/a"},{"id":"b","upload_url":"https://files.example/b"}]`
		case "/a", "/b":
			puts.Add(1)
			want := map[string]string{"/a": "abc", "/b": ""}[r.URL.Path]
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
				return 500, ""
			}
			assert.Equal(t, want, string(data))
			assert.Equal(t, int64(len(want)), r.ContentLength)
			return 200, ""
		case uploadBulkTriggerURL:
			return 201, ""
		case uploadAPIURL + "a/status/", uploadAPIURL + "b/status/":
			return 200, `{"success":true}`
		default:
			t.Error("unexpected request")
			return 400, ""
		}
	})}
	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "a"), filepath.Join(dir, "b")}
	require.NoError(t, os.WriteFile(paths[0], []byte("abc"), 0600))
	require.NoError(t, os.WriteFile(paths[1], nil, 0600))
	files, err := prepareUploadFiles(paths, 3, func(*os.File) (int64, error) { return 0, nil })
	require.NoError(t, err)
	defer files.Close()
	_, err = files.Upload(ac, "my-server:/tmp/", "", "", false, "")
	require.NoError(t, err)
	assert.Equal(t, int32(2), puts.Load())
}

func TestUploadPreparation(t *testing.T) {
	t.Parallel()
	assert.Equal(t, int64(5368709120), uploadSizeLimit)
	for _, tc := range []struct {
		name    string
		lengths []int
	}{
		{"single", []int{9}},
		{"batch", []int{8, 64}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var paths []string
			for i, length := range tc.lengths {
				path := filepath.Join(dir, fmt.Sprint(i))
				require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte("x"), length), 0600))
				paths = append(paths, path)
			}
			var requests atomic.Int32
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
				requests.Add(1)
				return 400, ""
			})}
			files, err := prepareUploadFiles(paths, 8, func(*os.File) (int64, error) { return 0, nil })
			if err == nil {
				defer files.Close()
				_, err = files.Upload(ac, "my-server:/tmp/", "", "", false, "")
			}
			assert.Zero(t, requests.Load())
			require.EqualError(t, err, "This file exceeds the 5,368,709,120-byte transfer limit.")
		})
	}
}

func TestUploadBoundary(t *testing.T) {
	t.Parallel()
	src := bytes.NewReader(bytes.Repeat([]byte("x"), 64))
	_, err := snapshotLimited(src, 8)
	require.ErrorIs(t, err, errUploadTooLarge)
	assert.Equal(t, int64(9), src.Size()-int64(src.Len()))
}

func TestSingleUploadSource(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		size int64
		body string
	}{
		{"empty", 0, ""},
		{"measured", 0, "abc"},
		{"known", 4, "abcd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "a")
			require.NoError(t, os.WriteFile(path, []byte(tc.body), 0600))
			files, err := prepareUploadFiles([]string{path}, 3, func(*os.File) (int64, error) { return tc.size, nil })
			require.NoError(t, err)
			defer files.Close()
			var calls int
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
				switch r.URL.Path {
				case "/api/servers/servers/":
					return 200, `{"count":1,"results":[{"id":"srv","name":"my-server"}]}`
				case uploadAPIURL:
					var req UploadRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
						return 400, ""
					}
					assert.Equal(t, int64(len(tc.body)), req.DeclaredSize)
					assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(tc.body))), req.ExpectedSHA256)
					calls++
					return 403, "{}"
				default:
					t.Error("unexpected request")
					return 400, ""
				}
			})}
			for range 2 {
				_, err := files.Upload(ac, "my-server:/tmp/", "", "", false, "")
				require.Error(t, err)
			}
			assert.Equal(t, 2, calls)
		})
	}
}

func TestUploadOfAFileOverTheSinglePutLimit(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("a file this size is not sparse by default")
	}
	path := filepath.Join(t.TempDir(), "large.bin")
	f, err := os.Create(path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	require.NoError(t, f.Truncate(uploadSizeLimit+1))

	t.Run("goes without a digest and is refused with the reason", func(t *testing.T) {
		var body map[string]any
		ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			return 413, `{"code":"webftp_file_too_large"}`
		})}
		_, err := executeSingleUpload(ac, &UploadRequest{Name: "large.bin", Server: "server-id", Multipart: true}, f)
		require.ErrorContains(t, err, "the server refused a file of 5368709121 bytes")
		assert.InDelta(t, uploadSizeLimit+1, body["declared_size"], 0)
		assert.NotContains(t, body, "expected_sha256")
	})
	t.Run("a command that cannot send parts asks nothing", func(t *testing.T) {
		ac := &client.AlpaconClient{HTTPClient: testutil.NewNoRequestServer(t).Client(), BaseURL: testutil.StubBaseURL}
		_, err := executeSingleUpload(ac, &UploadRequest{Name: "large.bin", Server: "server-id"}, f)
		assert.ErrorIs(t, err, errUploadTooLarge)
	})
	t.Run("is not copied first", func(t *testing.T) {
		files, err := PrepareUploadFiles([]string{path})
		require.NoError(t, err)
		defer files.Close()
		source, cleanup, err := files.singleFile()
		require.NoError(t, err)
		defer cleanup()
		assert.Equal(t, path, source.Name())
	})
}

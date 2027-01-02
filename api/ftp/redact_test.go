package ftp

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/httpclient"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const presignedURL = "https://bucket.example.com/obj/file.bin?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=cred&X-Amz-Signature=secret123"

type failingTransport struct{ err error }

func (f failingTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

func assertRedacted(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "X-Amz-Signature")
	assert.NotContains(t, err.Error(), "secret123")
	assert.NotContains(t, err.Error(), "X-Amz-Credential")
	assert.Contains(t, err.Error(), "bucket.example.com")
	assert.NotContains(t, err.Error(), "/obj/file.bin")
}

// A transport error from a fetch or upload of a presigned URL must not print the
// URL's signed query, and its cause must stay matchable.
func TestObjectStorageTransferErrorsOmitTheSignedQuery(t *testing.T) {
	t.Parallel()
	causes := map[string]error{
		"deadline":   context.DeadlineExceeded,
		"connection": &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
	}
	for name, cause := range causes {
		httpClient := &http.Client{Transport: failingTransport{err: cause}}
		match := func(t *testing.T, err error) {
			t.Helper()
			if name == "deadline" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				return
			}
			var opErr *net.OpError
			require.ErrorAs(t, err, &opErr)
		}

		t.Run("download fetch "+name, func(t *testing.T) {
			t.Parallel()
			_, err := fetchFromURLToFile(&client.AlpaconClient{HTTPClient: httpClient, BaseURL: testutil.StubBaseURL}, downloadSource{legacyURL: presignedURL}, filepath.Join(t.TempDir(), "out"), 1)
			assertRedacted(t, err)
			match(t, err)
		})
		t.Run("upload put "+name, func(t *testing.T) {
			t.Parallel()
			err := uploadToS3(t.Context(), &client.AlpaconClient{HTTPClient: httpClient, BaseURL: testutil.StubBaseURL}, presignedURL, strings.NewReader("data"), 4, nil, "/api/webftp/uploads/id/upload/")
			assertRedacted(t, err)
			match(t, err)
		})
	}
}

// A redirect the client refuses keeps its status on the error, behind the redaction.
func TestObjectStorageTransferErrorsKeepARefusedRedirectStatus(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(presignedURL, "://", "://alice@", 1), http.StatusTemporaryRedirect)
	}))
	t.Cleanup(ts.Close)

	tests := []struct {
		name     string
		transfer func(*http.Client) error
	}{
		{"download fetch", func(c *http.Client) error {
			_, err := fetchFromURLToFile(&client.AlpaconClient{HTTPClient: c, BaseURL: ts.URL}, downloadSource{legacyURL: ts.URL}, filepath.Join(t.TempDir(), "out"), 1)
			return err
		}},
		{"upload put", func(c *http.Client) error {
			return uploadToS3(t.Context(), &client.AlpaconClient{HTTPClient: c, BaseURL: testutil.StubBaseURL}, ts.URL, strings.NewReader("data"), 4, nil, "/api/webftp/uploads/id/upload/")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.transfer(httpclient.New(false))

			assertRedacted(t, err)
			assert.Equal(t, http.StatusTemporaryRedirect, utils.HTTPStatusCode(err))
		})
	}
}

func TestObjectStorageUploadURLThatDoesNotParseOmitsTheSignature(t *testing.T) {
	t.Parallel()

	err := uploadToS3(t.Context(), &client.AlpaconClient{HTTPClient: &http.Client{}, BaseURL: testutil.StubBaseURL}, presignedURL+"\n", strings.NewReader("x"), 1, nil, "/api/webftp/uploads/id/upload/")

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret123")
	assert.NotContains(t, err.Error(), "X-Amz-Credential")
}

func TestSignedTransferRedirects(t *testing.T) {
	t.Parallel()
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				assert.Equal(t, method, r.Method)
				for _, key := range []string{"Cookie", "Authorization", "Referer"} {
					assert.Empty(t, r.Header.Values(key), key)
				}
				if r.URL.Path == "/object" {
					http.SetCookie(w, &http.Cookie{Name: "extra", Value: "test"})
					http.Redirect(w, r, "/second", http.StatusTemporaryRedirect)
				}
			}))
			t.Cleanup(ts.Close)
			c := httpclient.New(false)
			jar, err := cookiejar.New(nil)
			require.NoError(t, err)
			c.Jar = jar
			u, err := url.Parse(ts.URL)
			require.NoError(t, err)
			jar.SetCookies(u, []*http.Cookie{{Name: "workspace", Value: "test"}})
			target := ts.URL + "/object?signature=test"
			if method == http.MethodGet {
				_, err = fetchFromURLLimited(&client.AlpaconClient{HTTPClient: c, BaseURL: ts.URL, Token: "test"}, downloadSource{legacyURL: target}, 10, 1)
			} else {
				err = uploadToS3(t.Context(), &client.AlpaconClient{HTTPClient: c, BaseURL: "https://workspace.example", Token: "test"}, target, strings.NewReader("abc"), 3, nil, "/api/webftp/uploads/id/upload/")
			}
			require.NoError(t, err)
			assert.Equal(t, int32(2), hits.Load())
			assert.Len(t, jar.Cookies(u), 1)
		})
	}
}

func TestSignedTransferRefusesUserinfo(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/redirect" {
			t.Error("unexpected request with URL credentials")
			return
		}
		http.Redirect(w, r, "http://alice@"+r.Host+"/object", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(ts.Close)
	for name, target := range map[string]string{
		"direct":   strings.Replace(ts.URL, "://", "://alice@", 1),
		"redirect": ts.URL + "/redirect",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := fetchFromURL(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, downloadSource{legacyURL: target}, 1)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "alice")
		})
	}
}

func TestSignedTransferReflectedURL(t *testing.T) {
	t.Parallel()
	ac := refusedBlobClient(http.StatusForbidden, `{"hint":"Cannot read `+presignedURL+`","detail":"`+presignedURL+`"}`)
	_, err := fetchFromURL(ac, downloadSource{legacyURL: "https://bucket.example.com/blob"}, 1)
	var refusal fetchStatusError
	require.ErrorAs(t, err, &refusal)
	assert.Empty(t, refusal.ErrorFields())
	assert.Empty(t, utils.RefusalHint(err))
}

func TestTransferAcceptsHTTPFromHTTPSWorkspace(t *testing.T) {
	t.Parallel()
	ac := &client.AlpaconClient{BaseURL: "https://workspace.example", Token: "test", HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
		assert.Empty(t, r.Header.Get("Authorization"))
		return 200, "abc"
	})}
	body, err := fetchFromURLLimited(ac, downloadSource{legacyURL: "http://storage.example/path"}, 10, 1)
	require.NoError(t, err)
	assert.Equal(t, "abc", string(body))
}

// Storage error bytes can be drained for connection reuse but must never
// be interpreted as a workspace refusal, even without a signed query.
func TestStorageErrorBodyIsNeverRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, method, target string }{
		{"signed", "GET", presignedURL},
		{"legacy without query", "GET", "https://store.example/file"},
		{"upload", "PUT", presignedURL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			data := `{"code":"auth_mfa_required","hint":"marker","detail":"marker"}`
			body := strings.NewReader(data + strings.Repeat(" ", maxDrainedErrorBody))
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, Token: "test", HTTPClient: testutil.StubClient(nil)}
			ac.HTTPClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				assert.Equal(t, tc.method, r.Method)
				return &http.Response{StatusCode: 403, Body: io.NopCloser(body), Request: r}, nil
			})
			var err error
			if tc.method == "GET" {
				_, err = fetchFromURL(ac, downloadSource{legacyURL: tc.target}, 1)
				var refusal fetchStatusError
				require.ErrorAs(t, err, &refusal)
				assert.Equal(t, 403, utils.HTTPStatusCode(err))
				assert.Empty(t, refusal.ErrorFields())
			} else {
				err = uploadToS3(t.Context(), ac, tc.target, strings.NewReader("abc"), 3, nil, "/api/webftp/uploads/id/upload/")
				require.ErrorContains(t, err, "403")
			}
			assert.Equal(t, len(data), body.Len())
			assert.Empty(t, utils.StructuredErrorCode(err))
			assert.Empty(t, utils.RefusalHint(err))
			assert.NotContains(t, err.Error(), "marker")
		})
	}
}

func TestStorageRefusalReturnsAfterHeaders(t *testing.T) {
	t.Parallel()
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				defer close(release)
				server := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					w.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(w, "marker")
					w.(http.Flusher).Flush()
					<-release
				}))
				ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: server.Client()}
				result := make(chan error, 1)
				go func() {
					if method == http.MethodGet {
						_, err := fetchFromURL(ac, downloadSource{legacyURL: server.URL + "/file"}, 1)
						result <- err
					} else {
						result <- uploadToS3(t.Context(), ac, server.URL+"/file", strings.NewReader("abc"), 3, nil, "/api/webftp/uploads/id/upload/")
					}
				}()
				select {
				case err := <-result:
					require.ErrorContains(t, err, "403")
					assert.NotContains(t, err.Error(), "marker")
				case <-time.After(2 * time.Second):
					t.Error("waiting for the rest of the error body")
				}
			})
		})
	}
}

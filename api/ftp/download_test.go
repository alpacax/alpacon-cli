package ftp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fixtureID = "10000000-0000-4000-8000-000000000003"

type downloadFixtures struct {
	Released struct {
		DownloadCreateResponses []json.RawMessage
		Status                  json.RawMessage
	}
	Download json.RawMessage
	Statuses []json.RawMessage
	Mint     struct {
		Request  struct{ Path string }
		Response struct{ Body json.RawMessage }
	}
}

func readDownloads(t *testing.T) downloadFixtures {
	t.Helper()
	b, err := os.ReadFile("testdata/downloads.json")
	require.NoError(t, err)
	var f downloadFixtures
	require.NoError(t, json.Unmarshal(b, &f))
	return f
}

func TestDownloadDiscovery(t *testing.T) {
	t.Parallel()
	f := readDownloads(t)
	for _, tc := range []struct {
		name   string
		create json.RawMessage
		mint   bool
	}{
		{"absent", f.Released.DownloadCreateResponses[0], false},
		{"null", f.Released.DownloadCreateResponses[1], false},
		{"mint only", f.Download, true},
		{"both", fmt.Appendf(nil, `{"command":"cmd","download_url":"https://legacy.invalid/unused",%s`, f.Download[1:]), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dest := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				var polls, mints, gets, commandReads int
				ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, Token: "test"}
				ac.HTTPClient = testutil.HandlerClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case downloadAPIURL + fixtureID + "/status/":
						assert.Equal(t, http.MethodGet, r.Method)
						polls++
						if !tc.mint {
							_, _ = w.Write(f.Released.Status)
						} else if polls == 1 {
							_, _ = w.Write(f.Statuses[0])
						} else {
							_, _ = w.Write(f.Statuses[1])
						}
					case "/api/events/commands/cmd/":
						commandReads++
						w.WriteHeader(http.StatusForbidden)
						_, _ = io.WriteString(w, `{"code":"api_token_scope_missing"}`)
					case f.Mint.Request.Path:
						assert.Equal(t, 2, polls)
						assert.Equal(t, http.MethodPost, r.Method)
						assert.NotEmpty(t, r.Header.Get("Authorization"))
						assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
						b, err := io.ReadAll(r.Body)
						assert.NoError(t, err)
						assert.JSONEq(t, "{}", string(b))
						mints++
						_, _ = w.Write(f.Mint.Response.Body)
					case "/bucket/fixture/abc.txt":
						gets++
						assert.Positive(t, polls)
						assert.Equal(t, "files.example", r.Host)
						assert.Empty(t, r.Header.Get("Authorization"))
						assert.Empty(t, r.Header.Get("Cookie"))
						if tc.mint {
							assert.Equal(t, 1, mints)
							assert.Equal(t, "120", r.URL.Query().Get("X-Amz-Expires"))
						} else {
							assert.Equal(t, "86400", r.URL.Query().Get("X-Amz-Expires"))
						}
					default:
						t.Errorf("unexpected request to %s", r.Host)
						w.WriteHeader(404)
					}
				}))
				body := fmt.Appendf(nil, `{"id":%q,%s`, fixtureID, tc.create[1:])
				file, result, err := completeSingleDownload(ac, "srv", body, remoteFile{name: "abc.txt"}, dest, false)
				require.NoError(t, err)
				assert.Equal(t, fixtureID, result.FileID)
				assert.FileExists(t, file.Path)
				assert.Equal(t, 1, gets)
				if tc.name == "both" {
					assert.Equal(t, 1, commandReads)
				}
				if !tc.mint {
					assert.Zero(t, mints)
				}
			})
		})
	}
}

func TestMintRefusal(t *testing.T) {
	t.Parallel()
	for _, status := range []int{403, 404, 409, 429} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			var calls []string
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.HandlerClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == downloadAPIURL+"id/status/" {
					_, _ = io.WriteString(w, `{"success":true,"message":null}`)
					return
				}
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"code":"permission_denied","gate":"file_acl","hint":"Check permissions."}`)
			}))}
			body := []byte(`{"id":"id","download_link_path":"/api/webftp/downloads/id/download-link/","download_url":"https://legacy.invalid/file"}`)
			result, err := completeBulkDownload(ac, "srv", body, t.TempDir())
			require.Error(t, err)
			assert.Equal(t, []string{downloadAPIURL + "id/status/", downloadAPIURL + "id/download-link/"}, calls)
			assert.Equal(t, status, utils.HTTPStatusCode(err))
			assert.Equal(t, "id", result.FileID)
			assert.Equal(t, TransferFailed, result.Status)
			if status == 429 {
				assert.Equal(t, 3*time.Second, utils.RetryAfter(err))
			}
		})
	}
}

func TestTransferFailureCodes(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/errors.json")
	require.NoError(t, err)
	var cases []struct {
		Code, Message string
		Status        int
	}
	require.NoError(t, json.Unmarshal(data, &cases))
	for _, tc := range cases {
		t.Run(tc.Code, func(t *testing.T) {
			t.Parallel()
			for _, async := range []bool{false, true} {
				ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
					if r.Method == http.MethodPost {
						if !async {
							return tc.Status, fmt.Sprintf(`{"code":%q,"detail":"generic"}`, tc.Code)
						}
						return 201, `{"id":"id","download_url":"https://legacy.invalid/file"}`
					}
					assert.Equal(t, downloadAPIURL+"id/status/", r.URL.Path)
					return 200, fmt.Sprintf(`{"success":false,"error_code":%q,"message":null}`, tc.Code)
				})}
				dest := filepath.Join(t.TempDir(), "file")
				_, result, err := downloadSingleFileWithResult(ac, remoteFile{name: "file"}, dest, "srv", "", "", "file", "", false)
				require.ErrorContains(t, err, tc.Message)
				assert.Equal(t, tc.Code, utils.StructuredErrorCode(err))
				if async {
					require.EqualError(t, err, tc.Message)
					assert.Equal(t, TransferFailed, result.Status)
				}
				assert.NoFileExists(t, dest)
			}
		})
	}
}

func TestDownloadScopeFallback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, code string
		fetch      bool
	}{
		{"scope", utils.APITokenScopeMissing, true},
		{"acl", utils.APITokenACLNotAllowed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dest := filepath.Join(t.TempDir(), "file")
			synctest.Test(t, func(t *testing.T) {
				var calls []string
				ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
					calls = append(calls, r.URL.Path)
					switch r.URL.Path {
					case "/api/events/commands/cmd/":
						return 200, `{"status":"completed","success":true}`
					case "/file":
						return 200, "abc"
					default:
						return 403, fmt.Sprintf(`{"code":%q,"gate":"token_scope","missing":"downloaded_file:status"}`, tc.code)
					}
				})}
				_, result, err := completeSingleDownload(ac, "srv", []byte(`{"id":"id","command":"cmd","download_url":"https://store.example/file"}`), remoteFile{name: "file"}, dest, false)
				require.Error(t, err)
				assert.Equal(t, tc.code, utils.StructuredErrorCode(err))
				assert.Equal(t, TransferPending, result.Status)
				want := []string{downloadAPIURL + "id/status/"}
				if tc.fetch {
					want = append(want, "/api/events/commands/cmd/", "/file")
					assert.FileExists(t, dest)
				} else {
					assert.NoFileExists(t, dest)
				}
				assert.Equal(t, want, calls)
			})
		})
	}
}

func TestDownloadFailureBeforeFetch(t *testing.T) {
	t.Parallel()
	f := readDownloads(t)
	for _, tc := range []struct {
		name   string
		status json.RawMessage
		want   string
	}{
		{"mismatch", f.Statuses[2], "File integrity verification failed."},
		{"legacy", json.RawMessage(`{"success":false,"message":"not available"}`), "not available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dest := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				var polls, commands int
				ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
					switch r.URL.Path {
					case downloadAPIURL + "id/status/":
						polls++
						if polls == 1 {
							return 200, string(f.Statuses[0])
						}
						return 200, string(tc.status)
					case "/api/events/commands/cmd/":
						commands++
						return 200, `{"status":"completed","success":true}`
					default:
						t.Error("unexpected mint or fetch")
						return 403, "{}"
					}
				})}
				body := []byte(`{"id":"id","command":"cmd","download_link_path":"/api/webftp/downloads/id/download-link/","download_url":"https://legacy.invalid/file"}`)
				_, result, err := completeSingleDownload(ac, "srv", body, remoteFile{name: "file"}, dest, false)
				require.ErrorContains(t, err, tc.want)
				assert.Equal(t, 2, polls)
				assert.Positive(t, commands)
				assert.Equal(t, TransferFailed, result.Status)
				assert.NoFileExists(t, filepath.Join(dest, "file"))
			})
		})
	}
}

func TestDownloadRejectsInvalidGrantBeforePolling(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, grant, want string }{
		{"no permission", `"download_url":null`, "downloaded_file:download"},
		{"empty path", `"download_link_path":"","download_url":"https://legacy.invalid/file"`, "invalid download link path"},
		{"absolute", `"download_link_path":"https://workspace.example/private"`, "invalid download link path"},
		{"authority", `"download_link_path":"//other.example/private"`, "invalid download link path"},
		{"other transfer", `"download_link_path":"/api/webftp/downloads/other/download-link/"`, "invalid download link path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ac := noDownloadRequestClient(t)
			_, err := completeBulkDownload(ac, "srv", fmt.Appendf(nil, `{"id":"id",%s}`, tc.grant), t.TempDir())
			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), "private")
		})
	}
}

func TestMintFreshness(t *testing.T) {
	t.Parallel()
	for _, status := range []int{403, 429, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			dest := t.TempDir()
			archive := createTestZip(t, map[string]string{"a": "ok"})
			synctest.Test(t, func(t *testing.T) {
				var mints, gets int
				started := time.Now()
				ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.HandlerClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case downloadAPIURL + "id/status/":
						_, _ = io.WriteString(w, `{"success":true}`)
					case downloadAPIURL + "id/download-link/":
						mints++
						_, _ = fmt.Fprintf(w, `{"url":"https://files.example/unique-object/%d"}`, mints)
					case "/unique-object/1", "/unique-object/2":
						gets++
						assert.Equal(t, fmt.Sprintf("/unique-object/%d", gets), r.URL.Path)
						assert.Equal(t, "files.example", r.Host)
						if gets == 1 {
							w.Header().Set("Retry-After", "5")
							w.WriteHeader(status)
							_, _ = io.WriteString(w, `{"hint":"unique-object","code":"auth_mfa_required"}`)
							return
						}
						_, _ = w.Write(archive)
					default:
						t.Error("unexpected request")
						w.WriteHeader(403)
					}
				}))}
				_, err := completeBulkDownload(ac, "srv", []byte(`{"id":"id","download_link_path":"/api/webftp/downloads/id/download-link/","download_url":"https://legacy.invalid/unused"}`), dest)
				if status == 403 {
					require.Error(t, err)
					assert.NotContains(t, err.Error(), "unique-object")
					var refusal fetchStatusError
					require.ErrorAs(t, err, &refusal)
					assert.Empty(t, refusal.ErrorFields())
					assert.Empty(t, utils.RefusalHint(err))
					assert.Equal(t, 1, mints)
				} else {
					require.NoError(t, err)
					assert.Equal(t, 2, mints)
					assert.FileExists(t, filepath.Join(dest, "a"))
					if status == 429 {
						assert.GreaterOrEqual(t, time.Since(started), 5*time.Second)
					}
				}
				assert.Equal(t, mints, gets)
			})
		})
	}
}

func TestDownloadScopeFallbackWaitsForApproval(t *testing.T) {
	t.Parallel()
	dest := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		var commands int
		ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
			switch r.URL.Path {
			case downloadAPIURL + "id/status/":
				return 403, `{"code":"api_token_scope_missing","gate":"token_scope","missing":"downloaded_file:status"}`
			case "/api/events/commands/cmd/":
				commands++
				if commands == 1 {
					return 200, `{"id":"cmd","status":"awaiting_approval"}`
				}
				return 200, `{"id":"cmd","status":"completed","success":true}`
			case downloadAPIURL + "id/download-link/":
				assert.Equal(t, 2, commands)
				return 200, `{"url":"https://store.example/file"}`
			case "/file":
				return 200, "abc"
			default:
				t.Error("unexpected request")
				return 400, ""
			}
		})}
		body := []byte(`{"id":"id","command":"cmd","download_link_path":"/api/webftp/downloads/id/download-link/","download_url":"https://legacy.invalid/unused"}`)
		_, result, err := completeSingleDownload(ac, "srv", body, remoteFile{name: "file"}, dest, false)
		require.Error(t, err)
		assert.Equal(t, utils.APITokenScopeMissing, utils.StructuredErrorCode(err))
		assert.Equal(t, TransferPending, result.Status)
		assert.FileExists(t, filepath.Join(dest, "file"))
	})
}

func TestStatusReadRetriesTransientWebFTPErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code   string
		status int
	}{
		{"webftp_storage_unavailable", 503}, {"webftp_not_ready", 409},
	} {
		t.Run(tc.code, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var calls int
				ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
					calls++
					assert.Equal(t, "GET", r.Method)
					assert.Equal(t, downloadAPIURL+"id/status/", r.URL.Path)
					if calls == 1 {
						return tc.status, fmt.Sprintf(`{"code":%q}`, tc.code)
					}
					return 200, `{"success":true}`
				})}
				status, err := pollTransferStatus(ac, downloadTransfer, testPathID(t, "id"), time.Minute, time.Second, nil)
				require.NoError(t, err)
				assert.True(t, status.succeeded())
				assert.Equal(t, 2, calls)
			})
		})
	}
}

func TestTransferFailureSanitizesUnknownErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, code, message, wantCode, want string }{
		{"unknown", "webftp_new", "copy failed", "webftp_new", "copy failed"},
		{"unrelated", "auth_mfa_required", "copy failed", "", "copy failed"},
		{"url", "webftp_new", "see https://files.example/secret", "webftp_new", failureWithoutReason},
		{"signature", "webftp_new", "X-Amz-Signature=marker", "webftp_new", failureWithoutReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			failure := transferFailure{code: tc.code, message: tc.message}
			assert.Equal(t, tc.wantCode, utils.StructuredErrorCode(failure))
			assert.Equal(t, tc.want, failure.Error())
		})
	}
}

func TestDownloadApprovalDeadline(t *testing.T) {
	// The command and the transfer wait use the same execution timeout.
	t.Setenv("ALPACON_EXEC_TIMEOUT", "30m")
	for _, tc := range []struct {
		name string
		held bool
		slow bool
	}{
		{"late approval", false, false},
		{"undecided", true, false},
		{"limited from delivery", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				const approval = 29*time.Minute + 50*time.Second
				var polls int
				var delivered time.Duration
				ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
					elapsed := time.Since(start)
					switch r.URL.Path {
					case downloadAPIURL + "id/status/":
						polls++
						if elapsed < approval+20*time.Second || tc.slow {
							return 200, `{"success":null}`
						}
						return 200, `{"success":true}`
					case "/api/events/commands/cmd/":
						if tc.held || elapsed < approval {
							return 200, `{"status":"awaiting_approval"}`
						}
						if elapsed < approval+20*time.Second {
							if delivered == 0 {
								delivered = elapsed
							}
							return 200, `{"status":"delivered"}`
						}
						return 200, `{"status":"completed","success":true}`
					default:
						t.Errorf("unexpected request %s", r.URL.Path)
						return 400, ""
					}
				})}
				var fetched bool
				_, err := downloadReadyFile(ac, "srv", testPathID(t, "id"), "cmd", nil, "https://store.example/file", func(downloadSource) (int64, error) { fetched = true; return 3, nil })
				if tc.held {
					var timeout *event.ClientTimeoutError
					require.ErrorAs(t, err, &timeout)
					assert.False(t, timeout.DuringRun())
					assert.Equal(t, 1, polls)
					assert.False(t, fetched)
					return
				}
				assert.Equal(t, approval, delivered)
				if tc.slow {
					require.Error(t, err)
					assert.True(t, isTransferPending(err), "%v", err)
					assert.InDelta(t, (approval + 30*time.Minute).Seconds(), time.Since(start).Seconds(), 3)
					assert.False(t, fetched)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, 2, polls)
				assert.True(t, fetched)
			})
		})
	}
}

func TestPendingCommandReadAfterRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		code   string
		reads  int
	}{
		{"scope", 403, "api_token_scope_missing", 1},
		{"permission", 403, "permission_denied", 1},
		{"hidden", 404, "not_found", 1},
		{"MFA", 403, "auth_mfa_required", 2},
		{"transient", 503, "service_unavailable", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var polls, reads int
				ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
					switch r.URL.Path {
					case downloadAPIURL + "id/status/":
						polls++
						if polls <= 2 {
							return 200, `{"success":null}`
						}
						return 200, `{"success":true}`
					case "/api/events/commands/cmd/":
						reads++
						if reads == 1 {
							return tc.status, fmt.Sprintf(`{"code":%q}`, tc.code)
						}
						return 200, `{"status":"completed","success":false,"result":"copy stopped"}`
					default:
						t.Error("unexpected request")
						return 400, ""
					}
				})}
				var fetched bool
				_, err := downloadReadyFile(ac, "srv", testPathID(t, "id"), "cmd", nil, "https://store.example/file", func(downloadSource) (int64, error) { fetched = true; return 3, nil })
				assert.Equal(t, tc.reads, reads)
				if tc.reads == 1 {
					require.NoError(t, err)
					assert.True(t, fetched)
				} else {
					require.EqualError(t, err, "copy stopped")
					assert.False(t, fetched)
				}
			})
		})
	}
}

func TestNotReadyStatusResetsFailures(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var polls, reads int
		ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
			switch r.URL.Path {
			case downloadAPIURL + "id/status/":
				polls++
				switch {
				case polls < utils.MaxConsecutivePollFailures:
					return 503, `{"code":"webftp_storage_unavailable"}`
				case polls <= 2*utils.MaxConsecutivePollFailures:
					return 409, `{"code":"webftp_not_ready"}`
				case polls < 3*utils.MaxConsecutivePollFailures:
					return 503, `{"code":"webftp_storage_unavailable"}`
				default:
					return 200, `{"success":true}`
				}
			case "/api/events/commands/cmd/":
				reads++
				return 200, `{"status":"running"}`
			default:
				t.Error("unexpected request")
				return 400, ""
			}
		})}
		check := pendingCommandCheck(ac, "srv", testPathID(t, "cmd"), time.Minute)
		status, err := pollTransferStatus(ac, downloadTransfer, testPathID(t, "id"), time.Minute, pollTick, check)
		require.NoError(t, err)
		assert.True(t, status.succeeded())
		assert.Equal(t, utils.MaxConsecutivePollFailures+1, reads)
	})
}

func answer(status int, body string, headers ...string) *http.Response {
	w := &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
	for i := 0; i+1 < len(headers); i += 2 {
		w.Header.Set(headers[i], headers[i+1])
	}
	return w
}

// Serial: it sets ALPACON_EXEC_TIMEOUT, where an empty value counts as unset.
func TestDownloadWaitsPastTheDefaultLimitWhileTheCommandRuns(t *testing.T) {
	for _, tc := range []struct {
		name, limit, command string
		after                time.Duration // when the transfer succeeds
		wantPending          time.Duration // when the wait ends without it, 0 when it doesn't
	}{
		{"running", "", `{"status":"running"}`, 3 * time.Hour, 0},
		{"limit set by the user", "30m", `{"status":"running"}`, 3 * time.Hour, 30 * time.Minute},
		{"limit that cannot be read", "600", `{"status":"running"}`, 3 * time.Hour, 30 * time.Minute},
		{"not delivered yet", "", `{"status":"queued"}`, 3 * time.Hour, 30 * time.Minute},
		{"never closed by the server", "", `{"status":"running"}`, 1000 * time.Hour, maxRunningWait + 30*time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ALPACON_EXEC_TIMEOUT", tc.limit)
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
					if r.URL.Path == "/api/events/commands/cmd/" {
						return 200, tc.command
					}
					if time.Since(start) >= tc.after {
						return 200, `{"success":true}`
					}
					return 200, `{"success":null}`
				})}
				check := pendingCommandCheck(ac, "srv", testPathID(t, "cmd"), 30*time.Minute)
				_, err := pollTransferStatus(ac, downloadTransfer, testPathID(t, "id"), 30*time.Minute, pollTick, check)
				if tc.wantPending == 0 {
					require.NoError(t, err)
					return
				}
				assert.True(t, isTransferPending(err), "%v", err)
				assert.InDelta(t, tc.wantPending.Minutes(), time.Since(start).Minutes(), 1)
			})
		})
	}
}

// Serial: it sets ALPACON_EXEC_TIMEOUT.
func TestLongDownloadRidesThroughALostConnection(t *testing.T) {
	const early, late, atRunLimit = 10 * time.Minute, 2 * time.Hour, 29 * time.Minute
	for _, tc := range []struct {
		name, limit string
		held        bool // for approval, in the first minute
		noStatus    bool // the token may not read the transfer status
		lost        time.Duration
		outage      time.Duration
		fetched     bool
	}{
		{"ten seconds", "", false, false, late, 10 * time.Second, true},
		{"four minutes", "", false, false, late, 4 * time.Minute, true},
		{"an hour", "", false, false, late, time.Hour, false},
		{"four minutes with a limit set by the user", "5h", false, false, late, 4 * time.Minute, true},
		{"held first", "", true, false, early, 4 * time.Minute, true},
		{"held first and an hour", "", true, false, early, time.Hour, false},
		{"held first as the first run limit passes", "", true, false, atRunLimit, 4 * time.Minute, true},
		{"no status access", "", false, true, late, 4 * time.Minute, true},
		{"no status access and an hour", "", false, true, late, time.Hour, false},
		{"held first without status access", "", true, true, early, 4 * time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ALPACON_EXEC_TIMEOUT", tc.limit)
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					elapsed := time.Since(start)
					finished := elapsed >= 4*time.Hour
					command := r.URL.Path == "/api/events/commands/cmd/"
					switch {
					case elapsed >= tc.lost && elapsed < tc.lost+tc.outage:
						return nil, errors.New("network is unreachable")
					case command && tc.held && elapsed < time.Minute:
						return answer(200, `{"status":"awaiting_approval"}`), nil
					case command && finished:
						return answer(200, `{"status":"completed","success":true}`), nil
					case command:
						return answer(200, `{"status":"running"}`), nil
					case tc.noStatus:
						return answer(403, `{"code":"api_token_scope_missing","gate":"token_scope","missing":"downloaded_file:status"}`), nil
					case finished:
						return answer(200, `{"success":true}`), nil
					}
					return answer(200, `{"success":null}`), nil
				})}}
				fetched := false
				_, err := downloadReadyFile(ac, "srv", testPathID(t, "id"), "cmd", nil, "https://store.example/file", func(downloadSource) (int64, error) {
					fetched = true
					return 3, nil
				})
				assert.Equal(t, tc.fetched, fetched, "%v", err)
				if !tc.fetched {
					require.Error(t, err)
					assert.Less(t, time.Since(start), tc.lost+7*time.Minute)
				}
			})
		})
	}
}

// Serial: it sets ALPACON_EXEC_TIMEOUT.
func TestDownloadHeldForApprovalOrWithoutStatusAccessWaitsWhileTheCommandRuns(t *testing.T) {
	for _, tc := range []struct {
		name, limit, held, status string
		want                      time.Duration // 0 when the download succeeds
	}{
		{"held first", "", "awaiting_approval", `{"success":null}`, 0},
		{"held first with a limit", "30m", "awaiting_approval", `{"success":null}`, 31 * time.Minute},
		{"no status access", "", "running", "", 0},
		{"held first without status access", "", "awaiting_approval", "", 0},
		{"held first without status access with a limit", "30m", "awaiting_approval", "", 31 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ALPACON_EXEC_TIMEOUT", tc.limit)
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
					elapsed := time.Since(start)
					switch {
					case r.URL.Path == "/api/events/commands/cmd/" && elapsed < time.Minute:
						return 200, fmt.Sprintf(`{"status":%q}`, tc.held)
					case r.URL.Path == "/api/events/commands/cmd/" && elapsed < 3*time.Hour:
						return 200, `{"status":"running"}`
					case r.URL.Path == "/api/events/commands/cmd/":
						return 200, `{"status":"completed","success":true}`
					case r.URL.Path == "/file":
						return 200, "abc"
					case tc.status == "":
						return 403, `{"code":"api_token_scope_missing","gate":"token_scope","missing":"downloaded_file:status"}`
					case elapsed < 3*time.Hour:
						return 200, tc.status
					}
					return 200, `{"success":true}`
				})}
				fetched := false
				_, err := downloadReadyFile(ac, "srv", testPathID(t, "id"), "cmd", nil, "https://store.example/file", func(downloadSource) (int64, error) {
					fetched = true
					return 3, nil
				})
				assert.Equal(t, tc.want == 0, fetched, "%v", err)
				if tc.want > 0 {
					require.Error(t, err)
					assert.InDelta(t, tc.want.Minutes(), time.Since(start).Minutes(), 1)
				}
			})
		})
	}
}

// The transfer's own failure stays in the message beside the refusal its diagnosis met.
func TestFailedDownloadReportsABlockItsDiagnosisMet(t *testing.T) {
	t.Parallel()
	for _, body := range []string{testutil.AgentBlockedBody, testutil.OtherForbiddenBodies["detail only"]} {
		ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
			if r.URL.Path == "/api/events/commands/cmd/" {
				return http.StatusForbidden, body
			}
			return http.StatusOK, `{"success":false,"message":"disk full"}`
		})}
		link := downloadAPIURL + "id/download-link/"

		_, err := downloadReadyFile(ac, "srv", testPathID(t, "id"), "cmd", &link, "", func(downloadSource) (int64, error) { return 0, errors.New("fetched") })

		require.ErrorContains(t, err, "disk full")
		assert.Equal(t, body == testutil.AgentBlockedBody, utils.IsAgentBlocked(err), "%v", err)
	}
}

// Another transfer meets the block while this one sits out its last gap.
func TestATransferPollThatTimesOutAfterABlockReportsTheBlock(t *testing.T) {
	t.Parallel()
	ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
		return http.StatusForbidden, testutil.AgentBlockedBody
	})}
	_, _ = ac.SendGetRequest("/refused/")

	_, err := pollTransferStatus(ac, downloadTransfer, testPathID(t, "id"), 0, time.Second, nil)

	assert.True(t, utils.IsAgentBlocked(err), "%v", err)
	assert.NotContains(t, err.Error(), "timed out")
}

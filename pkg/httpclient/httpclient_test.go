package httpclient

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewReusesTheConnectionsOfAConcurrentBurst(t *testing.T) {
	t.Parallel()
	var opened atomic.Int32
	var arrived sync.WaitGroup
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		arrived.Done()
		arrived.Wait() // holds the whole burst open, so each request needs its own connection
	}))
	ts.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	ts.Start()
	defer ts.Close()
	c := New(false)

	for range 2 {
		arrived.Add(maxIdleConnsPerHost)
		var burst sync.WaitGroup
		for range maxIdleConnsPerHost {
			burst.Go(func() {
				resp, err := c.Get(ts.URL)
				if assert.NoError(t, err) {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			})
		}
		burst.Wait()
	}

	assert.Equal(t, int32(maxIdleConnsPerHost), opened.Load())
}

// request builds a hop the way net/http hands it to CheckRedirect: only its
// URL is read.
func request(t *testing.T, raw string) *http.Request {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return &http.Request{Method: http.MethodGet, URL: u}
}

func TestRedirectAllowed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		from  string
		to    string
		want  string
		allow bool
	}{
		{name: "same origin", from: "https://ws.example.com/a", to: "https://ws.example.com/a/", allow: true},
		{name: "hostname differs only in case", from: "https://ws.example.com/a", to: "https://WS.Example.COM/b", allow: true},
		{name: "explicit default https port", from: "https://ws.example.com/a", to: "https://ws.example.com:443/b", allow: true},
		{name: "explicit default http port", from: "http://ws.example.com:80/a", to: "http://ws.example.com/b", allow: true},
		{name: "same explicit port", from: "https://ws.example.com:8443/a", to: "https://ws.example.com:8443/b", allow: true},
		{name: "IPv6 same origin", from: "https://[::1]:8443/a", to: "https://[::1]:8443/b", allow: true},
		{name: "http upgrades to https on the default port", from: "http://ws.example.com/a", to: "https://ws.example.com/a", allow: true},
		{name: "http on a custom port upgrades to https on the default port", from: "http://ws.example.com:8080/a", to: "https://ws.example.com/a", allow: true},
		{name: "http upgrades to https on the same explicit port", from: "http://ws.example.com:8080/a", to: "https://ws.example.com:8080/a", allow: true},
		{name: "IPv6 http upgrades to https", from: "http://[::1]/a", to: "https://[::1]/a", allow: true},

		{name: "https downgrades to http", from: "https://ws.example.com/a", to: "http://ws.example.com/a", want: "refusing redirect from https://ws.example.com to http://ws.example.com"},
		{name: "https downgrades to http on the same explicit port", from: "https://ws.example.com:8443/a", to: "http://ws.example.com:8443/a", want: "refusing redirect from https://ws.example.com:8443 to http://ws.example.com:8443"},
		{name: "http upgrades to https on another port", from: "http://ws.example.com/a", to: "https://ws.example.com:8443/a", want: "refusing redirect from http://ws.example.com to https://ws.example.com:8443"},
		{name: "same scheme on another port", from: "https://ws.example.com/a", to: "https://ws.example.com:8443/a", want: "refusing redirect from https://ws.example.com to https://ws.example.com:8443"},
		{name: "explicit port dropped", from: "https://ws.example.com:8443/a", to: "https://ws.example.com/a", want: "refusing redirect from https://ws.example.com:8443 to https://ws.example.com"},
		{name: "another host", from: "https://ws.example.com/a", to: "https://other.example.com/a", want: "refusing redirect from https://ws.example.com to https://other.example.com"},
		{name: "subdomain", from: "https://example.com/a", to: "https://ws.example.com/a", want: "refusing redirect from https://example.com to https://ws.example.com"},
		{name: "IPv6 another port", from: "https://[::1]:8443/a", to: "https://[::1]:9443/a", want: "refusing redirect from https://[::1]:8443 to https://[::1]:9443"},
		{name: "IPv4 to IPv6 loopback", from: "https://127.0.0.1/a", to: "https://[::1]/a", want: "refusing redirect from https://127.0.0.1 to https://[::1]"},
		{name: "non-http scheme", from: "https://ws.example.com/a", to: "ftp://ws.example.com/a", want: "refusing redirect from https://ws.example.com to ftp://ws.example.com"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			from := request(t, tt.from)
			to := request(t, tt.to)

			err := sameOriginRedirect(to, []*http.Request{from})

			if tt.allow {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tt.want)
			}
		})
	}
}

func TestSameOriginRedirect_ComparesWithTheFirstRequest(t *testing.T) {
	t.Parallel()
	first := request(t, "https://ws.example.com/a")
	second := request(t, "https://ws.example.com/b")
	next := request(t, "https://ws.example.com:8443/c")

	err := sameOriginRedirect(next, []*http.Request{first, second})

	assert.EqualError(t, err, "refusing redirect from https://ws.example.com to https://ws.example.com:8443")
}

func TestWorkspaceOriginRequiresTheWorkspaceToStartAnUpgrade(t *testing.T) {
	t.Parallel()
	const base = "http://workspace.example:8080"
	start := request(t, base+"/file")
	end := request(t, "https://workspace.example/file")
	assert.True(t, IsWorkspaceOrigin(base, start))
	assert.False(t, IsWorkspaceOrigin(base, end))
	end.Response = &http.Response{Request: start}
	assert.True(t, IsWorkspaceOrigin(base, end))
}

func TestSameOriginRedirect_OmitsUserinfoQueryAndFragment(t *testing.T) {
	t.Parallel()
	from := request(t, "https://ws.example.com/a?X-Amz-Signature=first")
	to := request(t, "http://user:secret@ws.example.com/b?X-Amz-Signature=second#frag")

	err := sameOriginRedirect(to, []*http.Request{from})

	assert.EqualError(t, err, "refusing redirect from https://ws.example.com to http://ws.example.com")
}

func TestSameOriginRedirect_StopsAfterTenRedirects(t *testing.T) {
	t.Parallel()
	req := request(t, "https://ws.example.com/a")
	via := make([]*http.Request, 0, maxRedirects)
	for range maxRedirects - 1 {
		via = append(via, req)
	}

	require.NoError(t, sameOriginRedirect(req, via))
	assert.EqualError(t, sameOriginRedirect(req, append(via, req)), "stopped after 10 redirects")
}

func TestNew(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		insecure bool
	}{
		{name: "verifying", insecure: false},
		{name: "insecure", insecure: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := New(tt.insecure)

			transport, ok := c.Transport.(*http.Transport)
			require.True(t, ok, "transport is %T", c.Transport)
			assert.Equal(t, uint16(tls.VersionTLS12), transport.TLSClientConfig.MinVersion)
			assert.Equal(t, tt.insecure, transport.TLSClientConfig.InsecureSkipVerify)
			// Compared by pointer: ProxyFromEnvironment reads the environment
			// once per process and never proxies a loopback host.
			require.NotNil(t, transport.Proxy)
			assert.Equal(t, reflect.ValueOf(http.ProxyFromEnvironment).Pointer(), reflect.ValueOf(transport.Proxy).Pointer())
			assert.NotNil(t, c.CheckRedirect)
			assert.Equal(t, 10*time.Second, transport.TLSHandshakeTimeout)
		})
	}
}

func TestDialer_BoundsConnectionSetup(t *testing.T) {
	t.Parallel()

	assert.Equal(t, 30*time.Second, dialer.Timeout)
}

func TestNew_DialsThroughBoundedDialer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	c := New(false)
	transport, ok := c.Transport.(*http.Transport)
	require.True(t, ok, "transport is %T", c.Transport)
	orig := dialer.Timeout
	dialer.Timeout = time.Nanosecond
	t.Cleanup(func() { dialer.Timeout = orig })

	conn, err := transport.DialContext(context.Background(), "tcp", ln.Addr().String())

	if conn != nil {
		_ = conn.Close()
	}
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	assert.True(t, netErr.Timeout(), "dial error is not a timeout: %v", err)
}

func TestStopAtCrossOrigin_FollowsSameOriginRedirect(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a" {
			http.Redirect(w, r, "/b", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ts.Close)

	resp, err := StopAtCrossOrigin(ts.Client()).Get(ts.URL + "/a")

	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, resp.Header.Get("Location"))
}

// The redirect names the same server under another hostname, so the port and
// the scheme match and only the hostname rule can stop it.
func TestStopAtCrossOrigin_ReturnsTheRedirectWhenOnlyTheHostnameDiffers(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/x" {
			hits.Add(1)
			return
		}
		http.Redirect(w, r, strings.Replace(ts.URL, "127.0.0.1", "localhost", 1)+"/x", http.StatusFound)
	}))
	t.Cleanup(ts.Close)
	want := strings.Replace(ts.URL, "127.0.0.1", "localhost", 1) + "/x"

	resp, err := StopAtCrossOrigin(ts.Client()).Get(ts.URL + "/a")

	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Equal(t, want, resp.Header.Get("Location"))
	assert.Zero(t, hits.Load())
}

func TestStopAtCrossOrigin_ReturnsTheRedirectOnAnotherPort(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	t.Cleanup(other.Close)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/x", http.StatusFound)
	}))
	t.Cleanup(ts.Close)

	resp, err := StopAtCrossOrigin(ts.Client()).Get(ts.URL + "/a")

	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Equal(t, other.URL+"/x", resp.Header.Get("Location"))
	assert.Zero(t, hits.Load())
}

func TestStopAtCrossOrigin_ReturnsTheRedirectOnAnHTTPSDowngrade(t *testing.T) {
	t.Parallel()
	err := stopAtCrossOrigin(request(t, "http://ws.example.com/a"), []*http.Request{request(t, "https://ws.example.com/a")})

	assert.ErrorIs(t, err, http.ErrUseLastResponse)
}

func TestStopAtCrossOrigin_ReturnsTheRedirectOnAnHTTPSDowngradeOnTheSamePort(t *testing.T) {
	t.Parallel()
	err := stopAtCrossOrigin(request(t, "http://ws.example.com:8443/a"), []*http.Request{request(t, "https://ws.example.com:8443/a")})

	assert.ErrorIs(t, err, http.ErrUseLastResponse)
}

func TestStopAtCrossOrigin_ErrorsPastTheRedirectCap(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(ts.Close)

	resp, err := StopAtCrossOrigin(ts.Client()).Get(ts.URL + "/loop")

	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorContains(t, err, "stopped after 10 redirects")
}

func TestStopAtCrossOrigin_ReturnsACopy(t *testing.T) {
	t.Parallel()
	original := New(false)

	got := StopAtCrossOrigin(original)

	assert.NotSame(t, original, got)
	assert.Equal(t, reflect.ValueOf(sameOriginRedirect).Pointer(), reflect.ValueOf(original.CheckRedirect).Pointer())
	assert.Equal(t, reflect.ValueOf(stopAtCrossOrigin).Pointer(), reflect.ValueOf(got.CheckRedirect).Pointer())
	assert.Same(t, original.Transport, got.Transport)
}

func TestRecordingLastHop_RecordsTheHopTheFinalResponseAnswers(t *testing.T) {
	t.Parallel()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(other.Close)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a":
			http.Redirect(w, r, "/b", http.StatusSeeOther)
		case "/b":
			http.Redirect(w, r, other.URL+"/x", http.StatusFound)
		}
	}))
	t.Cleanup(ts.Close)
	tests := []struct {
		name     string
		path     string
		wantPath string
	}{
		{name: "no redirect", path: "/c", wantPath: "/c"},
		{name: "same-origin redirects then a cross-origin stop", path: "/a", wantPath: "/b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req, err := http.NewRequest(http.MethodPost, ts.URL+tt.path, strings.NewReader("x"))
			require.NoError(t, err)
			hop := req

			resp, err := RecordingLastHop(StopAtCrossOrigin(ts.Client()), &hop).Do(req)

			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.Equal(t, tt.wantPath, hop.URL.Path)
			assert.Equal(t, resp.Request.URL.String(), hop.URL.String())
		})
	}
}

func TestRecordingLastHop_KeepsGosRedirectCapWithoutAPolicy(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(ts.Close)
	plain := ts.Client()
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/loop", nil)
	require.NoError(t, err)
	hop := req

	resp, err := RecordingLastHop(plain, &hop).Do(req)

	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorContains(t, err, "stopped after 10 redirects")
	assert.Nil(t, plain.CheckRedirect)
}

func TestTransferRedirects(t *testing.T) {
	t.Parallel()
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			var reached atomic.Bool
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/private" {
					http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
					return
				}
				assert.Equal(t, "/final", r.URL.Path)
				reached.Store(true)
				assert.Equal(t, method, r.Method)
				if method == http.MethodPut {
					body, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					assert.Equal(t, "abc", string(body))
				}
				for _, key := range []string{"Cookie", "Authorization", "Referer"} {
					assert.Empty(t, r.Header.Values(key), key)
				}
			}))
			t.Cleanup(origin.Close)
			c, err := ForTransfer(origin.Client(), origin.URL, nil)
			require.NoError(t, err)
			req, err := http.NewRequest(method, origin.URL+"/private?key=marker", strings.NewReader("abc"))
			require.NoError(t, err)
			req.Header.Set("Cookie", "session=test")
			req.Header.Set("Authorization", "Bearer test")
			req.Header.Set("Referer", "https://files.example/private")
			resp, err := c.Do(req)
			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.True(t, reached.Load(), "redirect reached storage: %v", reached.Load())

			for name, target := range map[string]string{
				"another host": "https://other.example/path",
				"downgrade":    "http://files.example/path",
			} {
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					const source = "https://files.example/start"
					stub := testutil.HandlerClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path != "/start" {
							t.Error("followed a refused storage redirect")
							return
						}
						http.Redirect(w, r, target, http.StatusTemporaryRedirect)
					}))
					transfer, err := ForTransfer(stub, source, nil)
					require.NoError(t, err)
					request, err := http.NewRequest(method, source, strings.NewReader("abc"))
					require.NoError(t, err)
					response, err := transfer.Do(request)
					if response != nil {
						_ = response.Body.Close()
					}
					require.ErrorContains(t, err, "refusing redirect")
				})
			}
		})
	}
}

func TestTransferRedirectPolicy(t *testing.T) {
	t.Parallel()
	start := request(t, "https://files.example/first")
	start.Method = http.MethodPut
	c, err := ForTransfer(New(false), start.URL.String(), nil)
	require.NoError(t, err)
	upgrade := request(t, "http://files.example/first")
	upgrade.Method = http.MethodPut
	next := request(t, "https://files.example/path")
	next.Method = http.MethodPut
	require.NoError(t, c.CheckRedirect(next, []*http.Request{upgrade}))
	for _, tc := range []struct {
		name, method, target string
		hops                 int
		refuse               bool
	}{
		{"another port", "PUT", "https://files.example:8443/path", 1, true},
		{"method change", "GET", "https://files.example/path", 1, true},
		{"userinfo", "PUT", "https://alice@files.example/path", 1, true},
		{"ninth hop", "PUT", "https://files.example/path", 9, false},
		{"tenth hop", "PUT", "https://files.example/path", 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			next := request(t, tc.target)
			next.Method = tc.method
			next.Header = http.Header{"Referer": {"secret"}, "Authorization": {"test"}, "Cookie": {"test"}}
			via := make([]*http.Request, tc.hops)
			via[0] = start
			err := c.CheckRedirect(next, via)
			if tc.refuse {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Empty(t, next.Header)
		})
	}
}

func TestVerifying(t *testing.T) {
	t.Parallel()
	insecure := New(true)

	strict := Verifying(insecure)

	transport, ok := strict.Transport.(*http.Transport)
	require.True(t, ok, "transport is %T", strict.Transport)
	assert.False(t, transport.TLSClientConfig.InsecureSkipVerify, "the copy checks the certificate")
	assert.True(t, transport.DisableKeepAlives, "a copy made per request leaves no idle connection")
	assert.NotNil(t, strict.CheckRedirect)
	original, ok := insecure.Transport.(*http.Transport)
	require.True(t, ok, "transport is %T", insecure.Transport)
	assert.True(t, original.TLSClientConfig.InsecureSkipVerify, "the workspace client is left alone")

	already := New(false)
	assert.Same(t, already, Verifying(already))
}

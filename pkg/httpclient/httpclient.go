// Package httpclient builds the HTTP client every request carrying a
// credential goes through: the workspace API, login, logout and the Auth0
// token exchanges.
//
// Go's default redirect policy re-attaches Authorization whenever the
// destination hostname matches, whatever the scheme or port, and replays a
// request body on a 307 or 308 to any host. This client follows a redirect
// only while it stays on the origin of the request that started the chain.
//
// It lives outside package client because api/auth0 needs it and package
// client imports api/auth0.
package httpclient

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// maxRedirects is the cap Go's default redirect policy applies.
	maxRedirects = 10

	// Go's default transport values, which a hand-built Transport lacks.
	// Neither caps a transfer once connected.
	dialTimeout         = 30 * time.Second
	tlsHandshakeTimeout = 10 * time.Second

	schemeHTTP  = "http"
	schemeHTTPS = "https"
)

var dialer = &net.Dialer{Timeout: dialTimeout}

type (
	sendOnceTransport struct{ base *http.Transport }

	// closeIdleOnClose closes the transport's connection along with the body, since nothing reuses it.
	closeIdleOnClose struct {
		io.ReadCloser
		transport *http.Transport
	}
)

// New returns a client with Go's default proxy and connection-setup bounds, TLS 1.2
// minimum and a same-origin redirect policy; insecure skips certificate verification.
func New(insecure bool) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: tlsHandshakeTimeout,
			TLSClientConfig: &tls.Config{
				MinVersion:         tls.VersionTLS12,
				InsecureSkipVerify: insecure, //nolint:gosec
			},
		},
		CheckRedirect: sameOriginRedirect,
	}
}

// StopAtCrossOrigin returns a copy of c that hands back a redirect leaving the
// origin as the 3xx response instead of failing, so the caller can show it.
func StopAtCrossOrigin(c *http.Client) *http.Client {
	stopped := *c
	stopped.CheckRedirect = stopAtCrossOrigin
	return &stopped
}

// RecordingLastHop returns a copy of c that also stores in *hop each redirect it follows, so the caller knows
// the request the final response answers without trusting the transport to fill Response.Request. A stored hop
// carries the context of the request that started the chain and keeps its Response, so IsWorkspaceOrigin still
// walks it back.
func RecordingLastHop(c *http.Client, hop **http.Request) *http.Client {
	recording := *c
	policy := c.CheckRedirect
	if policy == nil {
		policy = capRedirects
	}
	recording.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		err := policy(req, via)
		if err == nil {
			*hop = req
		}
		return err
	}
	return &recording
}

// SendOnce returns a copy of c that sends each request and redirect hop on a new connection, where
// net/http never resends one that dropped. Redirects are followed as c follows them. A client whose
// transport is not an *http.Transport, as New always builds, is returned unchanged.
func SendOnce(c *http.Client) *http.Client {
	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	transport, ok := base.(*http.Transport)
	if !ok {
		return c
	}
	once := *c
	once.Transport = sendOnceTransport{base: transport.Clone()}
	return &once
}

// IsWorkspaceOrigin reports whether a response came from a request started
// on the workspace's origin and followed only workspace redirects.
func IsWorkspaceOrigin(workspaceURL string, req *http.Request) bool {
	base, err := url.Parse(workspaceURL)
	if err != nil || base.Hostname() == "" || req == nil {
		return false
	}
	for hop := req; ; hop = hop.Response.Request {
		if hop.URL == nil || !redirectAllowed(base, hop.URL) {
			return false
		}
		if hop.Response == nil || hop.Response.Request == nil {
			return strings.EqualFold(base.Scheme, hop.URL.Scheme)
		}
	}
}

// RoundTrip sends req on a new connection, leaving keep-alive on so the server still reads a body it refuses.
func (t sendOnceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.base.CloseIdleConnections()
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = closeIdleOnClose{ReadCloser: resp.Body, transport: t.base}
	return resp, nil
}

func (b closeIdleOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.transport.CloseIdleConnections()
	return err
}

// sameOriginRedirect is an http.Client CheckRedirect policy. It compares each
// hop with via[0], the request that started the chain, so a chain cannot walk
// off the origin one allowed step at a time.
func sameOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	from, to := via[0].URL, req.URL
	if !redirectAllowed(from, to) {
		return fmt.Errorf("refusing redirect from %s to %s", displayURL(from), displayURL(to))
	}
	return nil
}

// capRedirects is the policy Go applies to a client with no CheckRedirect.
func capRedirects(_ *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	return nil
}

// stopAtCrossOrigin is sameOriginRedirect, but returns the 3xx instead of an error.
func stopAtCrossOrigin(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if !redirectAllowed(via[0].URL, req.URL) {
		return http.ErrUseLastResponse
	}
	return nil
}

// redirectAllowed reports whether to stays on from's origin. The only scheme
// change it accepts is http to https on the same hostname, landing on the
// default https port or on the port the original request named.
func redirectAllowed(from, to *url.URL) bool {
	fromScheme, toScheme := strings.ToLower(from.Scheme), strings.ToLower(to.Scheme)
	if !strings.EqualFold(from.Hostname(), to.Hostname()) {
		return false
	}
	switch {
	case fromScheme == toScheme && (fromScheme == schemeHTTP || fromScheme == schemeHTTPS):
		return effectivePort(from) == effectivePort(to)
	case fromScheme == schemeHTTP && toScheme == schemeHTTPS:
		return effectivePort(to) == "443" || (from.Port() != "" && to.Port() == from.Port())
	default:
		return false
	}
}

// effectivePort is the port a request to u dials, so an explicit default port
// compares equal to none.
func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case schemeHTTP:
		return "80"
	case schemeHTTPS:
		return "443"
	}
	return ""
}

// displayURL drops userinfo, query and fragment, the parts of a URL that can
// carry a credential such as a presigned signature.
func displayURL(u *url.URL) string {
	shown := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}
	return shown.String()
}

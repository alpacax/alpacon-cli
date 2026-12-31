// Package httpclient builds the HTTP client every request carrying a
// credential goes through: the workspace API, login, logout and the Auth0
// token exchanges.
//
// Go's default redirect policy re-attaches Authorization whenever the
// destination hostname matches, whatever the scheme or port, and replays a
// request body on a 307 or 308 to any host. The workspace client follows a redirect
// only while it stays on the origin of the request that started the chain.
//
// It lives outside package client because api/auth0 needs it and package
// client imports api/auth0.
package httpclient

import (
	"context"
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

	// maxIdleConnsPerHost covers the most requests a command sends at once; Go keeps only 2 by default.
	maxIdleConnsPerHost = 8

	schemeHTTP  = "http"
	schemeHTTPS = "https"
)

var dialer = &net.Dialer{Timeout: dialTimeout}

// New returns a client with Go's default proxy and connection-setup bounds, TLS 1.2
// minimum and a same-origin redirect policy; insecure skips certificate verification.
func New(insecure bool) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: tlsHandshakeTimeout,
			MaxIdleConnsPerHost: maxIdleConnsPerHost,
			TLSClientConfig: &tls.Config{
				MinVersion:         tls.VersionTLS12,
				InsecureSkipVerify: insecure, //nolint:gosec
			},
		},
		CheckRedirect: sameOriginRedirect,
	}
}

// Verifying returns a copy of c that checks the server's certificate even when c skips the check,
// and c itself when it already checks or its transport is not an *http.Transport.
func Verifying(c *http.Client) *http.Client {
	transport, ok := c.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil || !transport.TLSClientConfig.InsecureSkipVerify {
		return c
	}
	strict := transport.Clone()
	strict.TLSClientConfig.InsecureSkipVerify = false
	strict.DisableKeepAlives = true // no later request reuses this copy's connections
	verifying := *c
	verifying.Transport = strict
	return &verifying
}

// ForTransfer keeps the workspace transport and its TLS settings, but a
// storage URL is its own credential. A redirect must not disclose it in
// Referer or acquire credentials from a cookie jar or URL userinfo.
// If supplied, check applies to the initial URL and every redirect.
func ForTransfer(c *http.Client, raw string, check func(*url.URL) error) (*http.Client, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != schemeHTTP && u.Scheme != schemeHTTPS) {
		return nil, fmt.Errorf("invalid file transfer URL")
	}
	if check != nil {
		if err := check(u); err != nil {
			return nil, err
		}
	}
	transfer := *c
	transfer.Jar = nil
	if transfer.Transport == nil {
		transfer.Transport = http.DefaultTransport
	}
	transfer.Transport = transferTransport{transfer.Transport}
	transfer.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.User != nil || req.Method != via[0].Method {
			return fmt.Errorf("invalid file transfer redirect")
		}
		if err := sameOriginRedirect(req, via); err != nil {
			return err
		}
		if check != nil {
			if err := check(req.URL); err != nil {
				return err
			}
		}
		req.Header.Del("Referer")
		req.Header.Del("Authorization")
		req.Header.Del("Cookie")
		return nil
	}
	return &transfer, nil
}

type transferTransport struct{ http.RoundTripper }

type transferBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b transferBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

func (tr transferTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	resp, err := tr.RoundTripper.RoundTrip(req.WithContext(ctx))
	if err != nil || resp.Body == nil {
		cancel()
		return resp, err
	}
	resp.Body = transferBody{resp.Body, cancel}
	return resp, nil
}

// DrainTransferError discards up to limit bytes from a cancellable transfer
// body for connection reuse. A byte limit alone cannot bound a stalled read.
func DrainTransferError(body io.ReadCloser, limit int64) {
	b, ok := body.(transferBody)
	if !ok {
		return
	}
	timer := time.AfterFunc(time.Second, b.cancel)
	defer timer.Stop()
	_, _ = io.Copy(io.Discard, io.LimitReader(b, limit))
}

// StopAtCrossOrigin returns a copy of c that hands back a redirect leaving the
// origin as the 3xx response instead of failing, so the caller can show it.
func StopAtCrossOrigin(c *http.Client) *http.Client {
	stopped := *c
	stopped.CheckRedirect = stopAtCrossOrigin
	return &stopped
}

// StopBefore returns a copy of c that hands back the 3xx instead of following a redirect to a
// request stop reports, and otherwise follows redirects as c does.
func StopBefore(c *http.Client, stop func(*http.Request) bool) *http.Client {
	stopping := *c
	policy := c.CheckRedirect
	if policy == nil {
		policy = capRedirects
	}
	stopping.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if stop(req) {
			return http.ErrUseLastResponse
		}
		return policy(req, via)
	}
	return &stopping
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

// SendOnce returns a copy of c that sends each request and redirect hop on a new connection, where net/http
// never resends one that dropped. A client whose transport is not an *http.Transport is returned unchanged.
func SendOnce(c *http.Client) *http.Client {
	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	transport, ok := base.(*http.Transport)
	if !ok {
		return c
	}
	fresh := transport.Clone()
	fresh.MaxIdleConnsPerHost = -1 // keeps no connection to reuse, yet asks no server to close one as DisableKeepAlives does
	once := *c
	once.Transport = fresh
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

// displayURL omits credentials in userinfo, paths, queries and fragments.
func displayURL(u *url.URL) string {
	shown := url.URL{Scheme: u.Scheme, Host: u.Host}
	return shown.String()
}

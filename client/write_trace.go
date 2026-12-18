package client

import (
	"context"
	"net/http"
	"net/http/httptrace"
	"regexp"
	"sync/atomic"

	"github.com/alpacax/alpacon-cli/pkg/httpclient"
	"github.com/alpacax/alpacon-cli/utils"
)

type (
	stateChangeKey struct{}

	// writeTrace follows a state-changing request through its redirects and transport retries.
	writeTrace struct {
		changesState bool
		written      atomic.Bool
	}
)

// ChangesState marks requests using ctx as writes, even a GET, and keeps net/http from
// resending one that was already sent.
func ChangesState(ctx context.Context) context.Context {
	return context.WithValue(ctx, stateChangeKey{}, true)
}

// uploadTrigger is the GET that hands an uploaded file to the server; a path missing its slash is
// redirected to it, and that hop must not be treated as a read.
var uploadTrigger = regexp.MustCompile(`^/api/webftp/uploads/[^/]+/upload/?$`)

func withKnownWrites(req *http.Request) *http.Request {
	if req.Method == http.MethodGet && uploadTrigger.MatchString(req.URL.Path) {
		return req.WithContext(ChangesState(req.Context()))
	}
	return req
}

func traceWrites(req *http.Request) (*http.Request, *writeTrace) {
	t := &writeTrace{changesState: !isSafeMethod(req.Method) || req.Context().Value(stateChangeKey{}) != nil}
	if !t.changesState {
		return req, t
	}
	return req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				t.written.Store(true)
			}
		},
	})), t
}

// clientFor returns the client to send a request with: net/http resends a dropped GET, or a write
// carrying Idempotency-Key, on its own, so every request that changes state goes through httpclient.SendOnce.
func (t *writeTrace) clientFor(c *http.Client) *http.Client {
	if t.changesState {
		return httpclient.SendOnce(c)
	}
	return c
}

// markLost marks a transport or body-read err outcome-unknown when a sent write got no response,
// a truncated one below 400, or a redirect that failed or was refused.
func (t *writeTrace) markLost(err error, resp *http.Response) error {
	if t.changesState && t.written.Load() && (resp == nil || resp.StatusCode < http.StatusBadRequest) {
		return utils.MarkOutcomeUnknown(err)
	}
	return t.markUnanswered(err, resp)
}

// markUnanswered marks err outcome-unknown when resp does not answer a sent write: a redirect left
// unfollowed, or anything from the address the write was redirected to.
func (t *writeTrace) markUnanswered(err error, resp *http.Response) error {
	if !t.unfollowed(resp) && !t.answeredByHop(resp) {
		return err
	}
	return utils.MarkOutcomeUnknown(err)
}

// leftUnanswered reports whether resp, handed back as is, does not answer a sent write: a redirect
// the client did not follow, or an error from the address the write was redirected to.
func (t *writeTrace) leftUnanswered(resp *http.Response) bool {
	return t.unfollowed(resp) || t.answeredByHop(resp) && resp.StatusCode >= http.StatusBadRequest
}

func (t *writeTrace) unfollowed(resp *http.Response) bool {
	return t.changesState && t.written.Load() && resp != nil &&
		resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest
}

func (t *writeTrace) answeredByHop(resp *http.Response) bool {
	return t.changesState && t.written.Load() && resp != nil && resp.Request != nil && resp.Request.Response != nil
}

func isSafeMethod(method string) bool {
	switch method {
	case "", http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	}
	return false
}

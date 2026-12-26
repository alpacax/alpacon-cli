package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"regexp"
	"sync/atomic"

	"github.com/alpacax/alpacon-cli/pkg/httpclient"
	"github.com/alpacax/alpacon-cli/utils"
)

type (
	writeKey struct{} // set on a write's context, which its redirect hops and their replay inherit

	repeatableKey struct{} // set by WithRepeatable

	// writeTrace follows a state-changing request through its redirects and transport retries.
	writeTrace struct {
		changesState bool
		written      atomic.Bool
	}
)

// uploadTrigger is the GET that hands an uploaded file to the server; a path missing its slash is
// redirected to it, and that hop must not be treated as a read.
var uploadTrigger = regexp.MustCompile(`^/api/webftp/uploads/[^/]+/upload/?$`)

func isKnownWrite(req *http.Request) bool {
	return req.Method == http.MethodGet && uploadTrigger.MatchString(req.URL.Path)
}

// WithRepeatable marks a request under ctx as one the server answers the same way however often it
// arrives, so a lost response leaves nothing unknown and the caller may send it again. Use it only
// for a request whose repeat creates nothing, such as starting an upload in parts that is already open.
func WithRepeatable(ctx context.Context) context.Context {
	return context.WithValue(ctx, repeatableKey{}, true)
}

func traceWrites(req *http.Request) (*http.Request, *writeTrace) {
	repeatable := req.Context().Value(repeatableKey{}) != nil
	t := &writeTrace{changesState: !repeatable && (!isSafeMethod(req.Method) || isKnownWrite(req) || req.Context().Value(writeKey{}) != nil)}
	if !t.changesState {
		return req, t
	}
	return req.WithContext(httptrace.WithClientTrace(context.WithValue(req.Context(), writeKey{}, true), &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				t.written.Store(true)
			}
		},
	})), t
}

// stoppedBefore returns the path of the known write that resp redirected a read to, which clientFor
// did not follow, or "" for any other response.
func (t *writeTrace) stoppedBefore(resp *http.Response) string {
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
	default:
		return ""
	}
	target, err := resp.Location()
	if t.changesState || err != nil || target.Host != resp.Request.URL.Host ||
		!isKnownWrite(&http.Request{Method: http.MethodGet, URL: target}) {
		return ""
	}
	return target.Path
}

// clientFor returns the client to send a request with: net/http resends a dropped GET, or a write
// carrying Idempotency-Key, on its own, so every request that changes state goes through httpclient.SendOnce.
func (t *writeTrace) clientFor(c *http.Client) *http.Client {
	if t.changesState {
		return httpclient.SendOnce(c)
	}
	return httpclient.StopBefore(c, isKnownWrite) // a read would send the write on a connection net/http may resend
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
	answeredByHop := t.answeredByHop(resp)
	if !answeredByHop && !t.unfollowed(resp) {
		return err
	}
	return markUnansweredResponse(err, resp.StatusCode, answeredByHop)
}

func markUnansweredResponse(err error, status int, answeredByHop bool) error {
	if refusal, ok := errors.AsType[*apiError](err); ok {
		if answeredByHop {
			refusal.message = fmt.Sprintf("the redirect target returned HTTP %d", status)
		} else {
			refusal.message = fmt.Sprintf("the write received an unfollowed redirect (HTTP %d)", status)
		}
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

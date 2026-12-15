package client

import (
	"context"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"

	"github.com/alpacax/alpacon-cli/utils"
)

type (
	stateChangeKey struct{}

	// writeTrace follows a state-changing request through its redirects and transport retries.
	writeTrace struct {
		changesState bool
		written      atomic.Bool // any attempt counts: Go replays a GET whose first attempt may have landed
	}
)

// ChangesState marks requests using ctx as writes even for methods such as GET.
func ChangesState(ctx context.Context) context.Context {
	return context.WithValue(ctx, stateChangeKey{}, true)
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

// markLost marks err outcome-unknown when a sent write got no full answer: none at all,
// a truncated 2xx body, or a 3xx whose next hop failed or was refused.
func (t *writeTrace) markLost(err error, resp *http.Response) error {
	if !t.changesState || !t.written.Load() || (resp != nil && resp.StatusCode >= http.StatusBadRequest) {
		return err
	}
	return utils.MarkOutcomeUnknown(err)
}

func isSafeMethod(method string) bool {
	switch method {
	case "", http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	}
	return false
}

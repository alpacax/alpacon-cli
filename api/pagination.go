package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

// The server caps page_size at 100 for both its page-number and cursor pagination.
const maxPageSize = 100

const maxConcurrentPages = 4

// pageThrottleTick is the wait before re-reading a throttled page when the server names none.
// It also sets the longest wait accepted from the server, utils.PollMaxBackoffTick ticks.
const pageThrottleTick = time.Second

// cursorRestartLimit is how many extra walks FetchCursorPages may start.
const cursorRestartLimit = 2

// cursorRestartTick is the base gap before a restart: a refused point-in-time open
// is the cluster declining another reader, so the restart must not ask again at once.
var cursorRestartTick = time.Second

// copyParams returns a shallow copy so the pagination loop never mutates the caller's map.
func copyParams(params map[string]string) map[string]string {
	out := make(map[string]string, len(params)+2)
	maps.Copy(out, params)
	return out
}

// FetchAllPages walks every page. It is FetchPagesUpTo with no bound.
func FetchAllPages[T any](ac *client.AlpaconClient, endpoint string, params map[string]string) ([]T, error) {
	return FetchAllPagesWithContext[T](context.Background(), ac, endpoint, params)
}

// FetchAllPagesWithContext is FetchAllPages ended early by ctx.
func FetchAllPagesWithContext[T any](ctx context.Context, ac *client.AlpaconClient, endpoint string, params map[string]string) ([]T, error) {
	items, _, err := walkPageNumberPages[T](ctx, ac, endpoint, params, math.MaxInt)
	return items, err
}

// FetchPagesUpTo walks PageNumber pages until it has limit items, so a caller asking for
// more than one page's worth is not silently cut off at the server's page cap.
func FetchPagesUpTo[T any](ac *client.AlpaconClient, endpoint string, params map[string]string, limit int) ([]T, error) {
	items, _, err := walkPageNumberPages[T](context.Background(), ac, endpoint, params, limit)
	return items, err
}

// FetchPagesUpToWithReach is FetchPagesUpTo for an audit list whose envelope states the
// reader's reach. The reach comes from the first page; Changed says a later page disagreed.
func FetchPagesUpToWithReach[T any](ac *client.AlpaconClient, endpoint string, params map[string]string, limit int) ([]T, Reach, error) {
	return walkPageNumberPages[T](context.Background(), ac, endpoint, params, limit)
}

// pageEnvelope is one PageNumber page with the envelope keys beside results that a caller reads.
type pageEnvelope[T any] struct {
	ListResponse[T]
	Reach json.RawMessage `json:"reach"`
}

// walkPageNumberPages returns the items and the first page's reach, marked Changed when a later
// page read stated another.
func walkPageNumberPages[T any](ctx context.Context, ac *client.AlpaconClient, endpoint string, params map[string]string, limit int) ([]T, Reach, error) {
	if limit <= 0 {
		return nil, Reach{}, nil
	}

	params = copyParams(params)
	// A PageNumber offset is (page-1)*page_size, so page_size has to stay fixed for the whole
	// walk. Shrinking it on the last request would move that page back over an earlier offset.
	params["page_size"] = strconv.Itoa(min(maxPageSize, limit))

	pages := pageReader[T]{fetch: func(ctx context.Context, page int) (pageEnvelope[T], error) {
		return fetchPage[T](ctx, ac, endpoint, params, page)
	}, blocked: ac.AgentBlocked()}
	pages.ahead, pages.cancelAhead = context.WithCancel(ctx)
	defer pages.cancelAhead()
	result := make([]T, 0, min(limit, maxPageSize))
	var reach, firstReach Reach
	var count, firstLen int
	seen := make(map[itemKey]bool)
	watching := false // for a shift, while the result may hold pages read out of order
	for page := 1; len(result) < limit; {
		response, err := pages.read(ctx, page)
		if err != nil {
			return nil, Reach{}, err
		}
		if watching {
			// The list shifted: a page served before that and an earlier page served after it lose the item
			// between them. The pages before a changed count agree with each other, so only this one is reread.
			if response.Count != count {
				watching = false
				if page <= pages.last {
					pages.stopReadingAhead()
					continue
				}
			} else if repeats(seen, response.Results) {
				// An item moved, and any page after the first may be the one served too early.
				watching = false
				pages.stopReadingAhead()
				result, reach, page = result[:firstLen], firstReach, 2
				continue
			}
		}

		result = append(result, response.Results...)
		if page == 1 {
			reach = parseReach(response.Reach)
			firstReach, firstLen = reach, len(result)
		} else {
			reach.observe(parseReach(response.Reach))
		}
		if response.Next == 0 || len(response.Results) == 0 {
			break
		}
		if page == 1 {
			count = response.Count
			// The served length, not page_size, since a server may cap a page lower.
			pages.last = (min(count, limit) + len(response.Results) - 1) / len(response.Results)
			watching = pages.last > 1
			repeats(seen, response.Results)
		}
		page++
	}

	if len(result) > limit {
		result = result[:limit]
	}
	return result, reach, nil
}

// itemKey is the hash of an item's JSON, so that a long list is not held in memory twice.
type itemKey [sha256.Size]byte

// repeats reports whether an item is already in seen, then adds them all.
func repeats[T any](seen map[itemKey]bool, items []T) bool {
	known := len(seen)
	keys := make(map[itemKey]bool, len(items))
	for _, item := range items {
		if encoded, err := json.Marshal(item); err == nil {
			keys[sha256.Sum256(encoded)] = true
		}
	}
	maps.Copy(seen, keys)
	return len(seen) < known+len(keys)
}

func fetchPage[T any](ctx context.Context, ac *client.AlpaconClient, endpoint string, params map[string]string, page int) (pageEnvelope[T], error) {
	params = copyParams(params)
	params["page"] = strconv.Itoa(page)

	var response pageEnvelope[T]
	pageURL, err := utils.BuildURL(endpoint, "", params)
	if err != nil {
		return response, err
	}
	responseBody, err := ac.SendGetRequestWithContext(ctx, pageURL)
	if err != nil {
		return response, fmt.Errorf("fetching page %d from %s: %w", page, endpoint, err)
	}
	if err = json.Unmarshal(responseBody, &response); err != nil {
		return response, fmt.Errorf("decoding page %d from %s: %w", page, endpoint, err)
	}
	return response, nil
}

// pageReader hands out pages in order, requesting up to maxConcurrentPages at once as far as last.
// Past last, or while it is zero, each page is requested only when read.
type pageReader[T any] struct {
	fetch       func(ctx context.Context, page int) (pageEnvelope[T], error)
	last        int
	pending     []chan pageResult[T] // the pages after the one read last, in order
	ahead       context.Context      // carries only the pages requested before they are read
	cancelAhead context.CancelFunc
	refused     error           // the 429 that asks for the longest wait, until it is waited out
	blocked     <-chan struct{} // closed once the client's AI agent is blocked
}

type pageResult[T any] struct {
	response pageEnvelope[T]
	err      error
}

// stopReadingAhead drops the pages read ahead, but keeps a 429 among them for the next read to wait out.
func (r *pageReader[T]) stopReadingAhead() {
	r.cancelAhead()
	for _, pending := range r.pending {
		r.refuse((<-pending).err) // canceled above, so it ends without waiting for the server
	}
	r.last, r.pending = 0, nil
}

// refuse keeps err when it is a 429 that asks for a longer wait than the one kept, and reports whether it is a 429.
func (r *pageReader[T]) refuse(err error) bool {
	if utils.HTTPStatusCode(err) != http.StatusTooManyRequests {
		return false
	}
	if r.refused == nil || utils.RetryAfter(err) > utils.RetryAfter(r.refused) {
		r.refused = err
	}
	return true
}

// read returns page; the caller reads pages in order from 1. A throttled page after the first is read
// once more after the wait the server asked for, since the pages read ahead may have caused it.
func (r *pageReader[T]) read(ctx context.Context, page int) (pageEnvelope[T], error) {
	for next := page + len(r.pending); next <= r.last && len(r.pending) < maxConcurrentPages; next++ {
		result := make(chan pageResult[T], 1)
		r.pending = append(r.pending, result)
		go func() {
			response, err := r.fetch(r.ahead, next)
			result <- pageResult[T]{response, err}
		}()
	}
	for reread := false; ; reread = true {
		if err := r.waitOutRefusal(ctx); err != nil {
			return pageEnvelope[T]{}, err
		}
		var result pageResult[T]
		if len(r.pending) == 0 {
			result.response, result.err = r.fetch(ctx, page)
		} else {
			result = <-r.pending[0]
			r.pending = r.pending[1:]
		}
		if page == 1 || reread || !r.refuse(result.err) {
			return result.response, result.err
		}
		r.stopReadingAhead()
	}
}

// waitOutRefusal waits as long as the 429 kept in refused asks, or returns it when that is too long.
func (r *pageReader[T]) waitOutRefusal(ctx context.Context) error {
	refused := r.refused
	if refused == nil {
		return nil
	}
	r.refused = nil
	asked := utils.RetryAfter(refused)
	delay := utils.NextPollBackoff(pageThrottleTick, 0, asked)
	if asked > delay {
		return refused // too long to wait in silence, and a shorter wait is refused again
	}
	utils.NewThrottleBudget(delay).WarnThrottled(delay)
	select {
	case <-time.After(delay):
	case <-r.blocked: // the client then answers the next fetch with the block, unsent
	case <-ctx.Done():
	}
	return nil
}

// FetchAllCursorPages walks every cursor page. It is FetchCursorPages with no bound.
func FetchAllCursorPages[T any](ac *client.AlpaconClient, endpoint string, params map[string]string) ([]T, error) {
	return FetchCursorPages[T](ac, endpoint, params, math.MaxInt)
}

// FetchAllCursorPagesWithFirstPage walks every cursor page and lets decode read
// envelope fields from the first page. A restart calls decode with its own
// first page, so decode replaces any fields captured on an earlier attempt.
func FetchAllCursorPagesWithFirstPage[T any](ac *client.AlpaconClient, endpoint string, params map[string]string, decode func([]byte) error) ([]T, error) {
	return fetchCursorPages[T](ac, endpoint, params, math.MaxInt, decode)
}

// FetchCursorPages follows the Elasticsearch cursor contract, accumulating up to limit items.
// A walk that fails with an error accepted by isRestartableCursorError restarts from the first
// page, up to cursorRestartLimit times.
//
// On failure the items collected so far come back alongside the error. They are one
// walk's items, never spliced across restarts. Only a nil error means the walk
// finished, so a caller that shows items it got with an error must say they are partial.
func FetchCursorPages[T any](ac *client.AlpaconClient, endpoint string, params map[string]string, limit int) ([]T, error) {
	return fetchCursorPages[T](ac, endpoint, params, limit, nil)
}

func fetchCursorPages[T any](ac *client.AlpaconClient, endpoint string, params map[string]string, limit int, decodeFirstPage func([]byte) error) ([]T, error) {
	if limit <= 0 {
		return nil, nil
	}

	var longest []T
	for attempt := 0; ; attempt++ {
		items, err := walkCursorPages[T](ac, endpoint, params, limit, decodeFirstPage)
		if err == nil {
			return items, nil
		}
		// The longest walk, not the latest: a restart that dies on its own first page
		// must not cost the pages the attempt before it had already read.
		if len(items) > len(longest) {
			longest = items
		}
		if attempt >= cursorRestartLimit || !isRestartableCursorError(err) {
			return longest, err
		}
		time.Sleep(utils.NextPollBackoff(cursorRestartTick, attempt, utils.RetryAfter(err)))
	}
}

// isRestartableCursorError reports whether err is one a walk from the first page
// answers, since that walk mints a snapshot of its own and names no cursor token.
func isRestartableCursorError(err error) bool {
	code, _ := utils.ParseErrorResponse(err)
	switch code {
	case utils.APICursorExpired, utils.APIInvalidCursor, utils.APISearchUnavailable:
		return true
	default:
		return false
	}
}

// walkCursorPages follows one cursor chain from its first page, returning the items it
// reached before any failure so its caller can decide between restarting and keeping them.
func walkCursorPages[T any](ac *client.AlpaconClient, endpoint string, params map[string]string, limit int, decodeFirstPage func([]byte) error) ([]T, error) {
	params = copyParams(params)

	result := make([]T, 0, min(limit, maxPageSize))
	// Named on every request, empty on the first, because a route where paging
	// is opt-in reads the key itself as the opt-in.
	cursor := ""
	for len(result) < limit {
		params["page_size"] = strconv.Itoa(min(maxPageSize, limit-len(result)))
		params["cursor"] = cursor

		pageURL, err := utils.BuildURL(endpoint, "", params)
		if err != nil {
			return result, err
		}
		responseBody, err := ac.SendGetRequest(pageURL)
		if err != nil {
			return result, fmt.Errorf("fetching cursor page from %s: %w", endpoint, err)
		}

		var page CursorListResponse[T]
		if err = json.Unmarshal(responseBody, &page); err != nil {
			return result, fmt.Errorf("decoding cursor page from %s: %w", endpoint, err)
		}
		if cursor == "" && decodeFirstPage != nil {
			if err := decodeFirstPage(responseBody); err != nil {
				return result, fmt.Errorf("decoding first cursor page from %s: %w", endpoint, err)
			}
		}

		result = append(result, page.Results...)
		if page.Next == "" || len(page.Results) == 0 {
			break
		}
		cursor = page.Next
	}

	if len(result) > limit {
		result = result[:limit]
	}
	return result, nil
}

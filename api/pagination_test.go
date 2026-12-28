package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type cursorItem struct {
	Name string `json:"name"`
}

type pageItem struct {
	ID string `json:"id"`
}

// requestRecorder records every request's query. httptest serves each request on its own
// goroutine, so the lock is what lets a test read the record back under go test -race.
type requestRecorder struct {
	mu       sync.Mutex
	requests []url.Values
}

func (rec *requestRecorder) record(r *http.Request) {
	rec.mu.Lock()
	defer rec.mu.Unlock()

	rec.requests = append(rec.requests, r.URL.Query())
}

func (rec *requestRecorder) count() int {
	rec.mu.Lock()
	defer rec.mu.Unlock()

	return len(rec.requests)
}

// named reports, per request, whether key was on the query at all. Get cannot
// tell an absent key from an empty value, and for cursor that is the whole
// question.
func (rec *requestRecorder) named(key string) []bool {
	rec.mu.Lock()
	defer rec.mu.Unlock()

	present := make([]bool, 0, len(rec.requests))
	for _, q := range rec.requests {
		present = append(present, q.Has(key))
	}
	return present
}

func (rec *requestRecorder) queried(key string) []string {
	rec.mu.Lock()
	defer rec.mu.Unlock()

	values := make([]string, 0, len(rec.requests))
	for _, q := range rec.requests {
		values = append(values, q.Get(key))
	}
	return values
}

// FetchAllCursorPages has no bound, so it stops only where the server does: it
// keeps asking for a full page and follows next to the end of the chain.
func TestFetchAllCursorPages_WalksToTheEndOfTheChain(t *testing.T) {
	t.Parallel()
	rec := &requestRecorder{}
	pages := map[string]CursorListResponse[cursorItem]{
		"":       {Next: "TOKEN2", Results: []cursorItem{{Name: "a"}}},
		"TOKEN2": {Next: "TOKEN3", Results: []cursorItem{{Name: "b"}}},
		"TOKEN3": {Results: []cursorItem{{Name: "c"}}},
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(pages[r.URL.Query().Get("cursor")])
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	items, err := FetchAllCursorPages[cursorItem](ac, "/api/history/logs/", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"", "TOKEN2", "TOKEN3"}, rec.queried("cursor"))
	assert.Equal(t, []string{"100", "100", "100"}, rec.queried("page_size"))
	require.Len(t, items, 3)
	assert.Equal(t, "c", items[2].Name)
}

// The cursor key goes on the first request with an empty value: a route where paging is opt-in
// answers a request without it with the whole list.
func TestFetchCursorPages_NamesAnEmptyCursorOnTheFirstRequest(t *testing.T) {
	t.Parallel()
	rec := &requestRecorder{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("cursor") == "" {
			_ = json.NewEncoder(w).Encode(CursorListResponse[cursorItem]{Next: "TOKEN2", Results: []cursorItem{{Name: "a"}}})
			return
		}
		_ = json.NewEncoder(w).Encode(CursorListResponse[cursorItem]{Results: []cursorItem{{Name: "b"}}})
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	items, err := FetchCursorPages[cursorItem](ac, "/api/history/logs/", nil, 10)
	require.NoError(t, err)
	assert.Len(t, items, 2)
	assert.Equal(t, []bool{true, true}, rec.named("cursor"))
	assert.Equal(t, []string{"", "TOKEN2"}, rec.queried("cursor"))
}

func TestFetchCursorPages_SinglePageNullNext(t *testing.T) {
	t.Parallel()
	rec := &requestRecorder{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		w.Header().Set("Content-Type", "application/json")
		// Raw wire form of the cursor pagination: null next, extra fields ignored.
		_, _ = w.Write([]byte(`{"count":2,"next":null,"previous":null,"results":[{"name":"a"},{"name":"b"}]}`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	items, err := FetchCursorPages[cursorItem](ac, "/api/history/logs/", nil, 100)
	require.NoError(t, err)
	assert.Len(t, items, 2)
	assert.Equal(t, 1, rec.count())
}

func TestFetchCursorPages_FollowsCursorAndCaps(t *testing.T) {
	t.Parallel()
	rec := &requestRecorder{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("cursor") == "" {
			_ = json.NewEncoder(w).Encode(CursorListResponse[cursorItem]{
				Next:    "TOKEN2",
				Results: []cursorItem{{Name: "a"}, {Name: "b"}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(CursorListResponse[cursorItem]{
			Results: []cursorItem{{Name: "c"}, {Name: "d"}},
		})
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	items, err := FetchCursorPages[cursorItem](ac, "/api/history/logs/", nil, 3)
	require.NoError(t, err)
	assert.Equal(t, []string{"", "TOKEN2"}, rec.queried("cursor"))
	require.Len(t, items, 3)
	assert.Equal(t, "c", items[2].Name)
}

func TestFetchCursorPages_PageSize(t *testing.T) {
	t.Parallel()
	tests := []struct {
		limit        int
		wantPageSize string
	}{
		{250, "100"},
		{3, "3"},
	}
	for _, tt := range tests {
		t.Run(strconv.Itoa(tt.limit), func(t *testing.T) {
			rec := &requestRecorder{}
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rec.record(r)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(CursorListResponse[cursorItem]{Results: []cursorItem{{Name: "a"}}})
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			_, err := FetchCursorPages[cursorItem](ac, "/api/history/logs/", nil, tt.limit)
			require.NoError(t, err)
			assert.Equal(t, []string{tt.wantPageSize}, rec.queried("page_size"))
		})
	}
}

func TestFetchCursorPages_NonPositiveLimit(t *testing.T) {
	t.Parallel()
	for _, limit := range []int{0, -1} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
				t.Error("no request expected for non-positive limit")
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			items, err := FetchCursorPages[cursorItem](ac, "/api/history/logs/", nil, limit)
			require.NoError(t, err)
			assert.Empty(t, items)
		})
	}
}

func servedNames(items []cursorItem) []string {
	names := make([]string, 0, len(items))
	for _, item := range items {
		names = append(names, item.Name)
	}
	return names
}

// noRestartDelay zeroes cursorRestartTick; the caller must be serial.
func noRestartDelay(t *testing.T) {
	t.Helper()
	previous := cursorRestartTick
	cursorRestartTick = 0
	t.Cleanup(func() { cursorRestartTick = previous })
}

// cursorFailure picks which requests newRestartingCursorServer fails, by 1-based
// request number and the cursor the request carried, and what it answers with.
type cursorFailure struct {
	when       func(n int, cursor string) bool
	status     int
	code       string
	retryAfter string
}

// newRestartingCursorServer serves three-page cursor walks (a, b, c) and fails every
// request fail.when matches.
func newRestartingCursorServer(t *testing.T, rec *requestRecorder, fail cursorFailure) *httptest.Server {
	t.Helper()
	return httptest.NewServer(restartingCursorHandler(rec, fail))
}

func restartingCursorHandler(rec *requestRecorder, fail cursorFailure) http.Handler {
	pages := map[string]CursorListResponse[cursorItem]{
		"":       {Next: "TOKEN2", Results: []cursorItem{{Name: "a"}}},
		"TOKEN2": {Next: "TOKEN3", Results: []cursorItem{{Name: "b"}}},
		"TOKEN3": {Results: []cursorItem{{Name: "c"}}},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		w.Header().Set("Content-Type", "application/json")
		cursor := r.URL.Query().Get("cursor")
		if fail.when(rec.count(), cursor) {
			if fail.retryAfter != "" {
				w.Header().Set("Retry-After", fail.retryAfter)
			}
			w.WriteHeader(fail.status)
			if fail.code != "" {
				_, _ = fmt.Fprintf(w, `{"code":%q}`, fail.code)
			} else {
				_, _ = w.Write([]byte(`{"detail":"internal server error"}`))
			}
			return
		}
		_ = json.NewEncoder(w).Encode(pages[cursor])
	})
}

func failRequest(n int) func(int, string) bool {
	return func(got int, _ string) bool { return got == n }
}

func failCursorPages(_ int, cursor string) bool { return cursor != "" }

// Serial: noRestartDelay writes package state.
func TestFetchCursorPages_RestartsABrokenWalk(t *testing.T) {
	noRestartDelay(t)
	tests := []struct {
		name        string
		failPage    int
		status      int
		code        string
		wantCursors []string
	}{
		{
			name:     "an expired snapshot mid walk",
			failPage: 2,
			status:   http.StatusBadRequest,
			code:     utils.APICursorExpired,
			// The restarted walk sends no cursor on its own first request.
			wantCursors: []string{"", "TOKEN2", "", "TOKEN2", "TOKEN3"},
		},
		{
			name:        "a cursor the server will not take",
			failPage:    2,
			status:      http.StatusBadRequest,
			code:        utils.APIInvalidCursor,
			wantCursors: []string{"", "TOKEN2", "", "TOKEN2", "TOKEN3"},
		},
		{
			// A refused point-in-time open can only land on a cursor-less request,
			// which is the one page a restart repeats rather than resumes.
			name:        "a search the cluster would not start",
			failPage:    1,
			status:      http.StatusServiceUnavailable,
			code:        utils.APISearchUnavailable,
			wantCursors: []string{"", "", "TOKEN2", "TOKEN3"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &requestRecorder{}
			ts := newRestartingCursorServer(t, rec, cursorFailure{when: failRequest(tt.failPage), status: tt.status, code: tt.code})
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			items, err := FetchCursorPages[cursorItem](ac, "/api/history/logs/", nil, 10)

			require.NoError(t, err)
			assert.Equal(t, []string{"a", "b", "c"}, servedNames(items))
			assert.Equal(t, tt.wantCursors, rec.queried("cursor"))
		})
	}
}

// Serial: noRestartDelay writes package state.
func TestFetchCursorPages_BoundsRestarts(t *testing.T) {
	noRestartDelay(t)
	rec := &requestRecorder{}
	// Every cursor-borne page loses its snapshot, so no walk ever finishes.
	ts := newRestartingCursorServer(t, rec, cursorFailure{when: failCursorPages, status: http.StatusBadRequest, code: utils.APICursorExpired})
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	items, err := FetchCursorPages[cursorItem](ac, "/api/history/logs/", nil, 10)

	require.Error(t, err)
	// One walk plus cursorRestartLimit restarts, two requests each.
	assert.Equal(t, 2*(cursorRestartLimit+1), rec.count())
	assert.Equal(t, []string{"a"}, servedNames(items))
}

// Serial: noRestartDelay writes package state.
func TestFetchCursorPages_KeepsTheLongestWalkAcrossRestarts(t *testing.T) {
	noRestartDelay(t)
	rec := &requestRecorder{}
	// The first walk reads two pages before losing its snapshot; every walk after it
	// loses one on its own first page, so the most any restart can offer is nothing.
	ts := newRestartingCursorServer(t, rec, cursorFailure{
		when:   func(n int, _ string) bool { return n >= 3 },
		status: http.StatusBadRequest,
		code:   utils.APICursorExpired,
	})
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	items, err := FetchCursorPages[cursorItem](ac, "/api/history/logs/", nil, 10)

	require.Error(t, err)
	// The pages the first walk read, not the empty result the last restart ended on.
	assert.Equal(t, []string{"a", "b"}, servedNames(items))
	// Three requests for the first walk, then one dead first page per restart.
	assert.Equal(t, 3+cursorRestartLimit, rec.count())
}

// Serial: the subject is a timing window, and noRestartDelay's seam is what it writes.
func TestFetchCursorPages_PausesBeforeARestart(t *testing.T) {
	noRestartDelay(t)
	const tick = 50 * time.Millisecond
	cursorRestartTick = tick

	rec := &requestRecorder{}
	ts := newRestartingCursorServer(t, rec, cursorFailure{when: failRequest(1), status: http.StatusServiceUnavailable, code: utils.APISearchUnavailable})
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	started := time.Now()
	_, err := FetchCursorPages[cursorItem](ac, "/api/history/logs/", nil, 10)
	elapsed := time.Since(started)

	require.NoError(t, err)
	// A cluster that just declined a reader must not be asked again in the same
	// millisecond, so the restart waits at least one tick.
	assert.GreaterOrEqual(t, elapsed, tick)
}

func TestFetchCursorPages_RestartHonorsRetryAfter(t *testing.T) {
	t.Parallel()
	rec := &requestRecorder{}
	// Five seconds, where the restart's own backoff would wait one.
	handler := restartingCursorHandler(rec, cursorFailure{
		when:       failRequest(1),
		status:     http.StatusServiceUnavailable,
		code:       utils.APISearchUnavailable,
		retryAfter: "5",
	})
	ac := &client.AlpaconClient{HTTPClient: testutil.HandlerClient(handler), BaseURL: testutil.StubBaseURL}

	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		_, err := FetchCursorPages[cursorItem](ac, "/api/history/logs/", nil, 10)

		require.NoError(t, err)
		assert.Equal(t, 5*time.Second, time.Since(started))
	})
}

func TestFetchCursorPages_KeepsPagesReadBeforeAFailure(t *testing.T) {
	t.Parallel()
	rec := &requestRecorder{}
	// A 500 is not the server refusing a cursor, so the walk ends rather than restarts—
	// and what it had already read comes back with the error instead of being dropped.
	ts := newRestartingCursorServer(t, rec, cursorFailure{when: failCursorPages, status: http.StatusInternalServerError})
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	items, err := FetchCursorPages[cursorItem](ac, "/api/history/logs/", nil, 10)

	require.Error(t, err)
	require.ErrorContains(t, err, "fetching cursor page from /api/history/logs/")
	assert.Equal(t, []string{"a"}, servedNames(items))
	assert.Equal(t, 2, rec.count())
}

func TestFetchCursorPages_MalformedJSON(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results": [`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	items, err := FetchCursorPages[cursorItem](ac, "/api/history/logs/", nil, 10)
	require.Error(t, err)
	assert.Nil(t, items)
}

func TestFetchCursorPages_StopsOnEmptyResults(t *testing.T) {
	t.Parallel()
	rec := &requestRecorder{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		w.Header().Set("Content-Type", "application/json")
		// Pathological page: next token but no results must not loop forever.
		_ = json.NewEncoder(w).Encode(CursorListResponse[cursorItem]{Next: "MORE"})
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	items, err := FetchCursorPages[cursorItem](ac, "/api/history/logs/", nil, 10)
	require.NoError(t, err)
	assert.Empty(t, items)
	assert.Equal(t, 1, rec.count())
}

func TestFetchCursorPages_IgnoresStaleCursorParam(t *testing.T) {
	t.Parallel()
	rec := &requestRecorder{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(CursorListResponse[cursorItem]{Results: []cursorItem{{Name: "a"}}})
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	// A caller-supplied cursor must not leak into the first request: the key is
	// still named there, overwritten with the empty value that means first page.
	items, err := FetchCursorPages[cursorItem](ac, "/api/history/logs/", map[string]string{"cursor": "STALE"}, 10)
	require.NoError(t, err)
	assert.Len(t, items, 1)
	assert.Equal(t, []bool{true}, rec.named("cursor"))
	assert.Equal(t, []string{""}, rec.queried("cursor"))
}

func TestFetchCursorPages_DoesNotMutateCallerParams(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("cursor") == "" {
			_ = json.NewEncoder(w).Encode(CursorListResponse[cursorItem]{
				Next:    "TOKEN2",
				Results: []cursorItem{{Name: "a"}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(CursorListResponse[cursorItem]{Results: []cursorItem{{Name: "b"}}})
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	params := map[string]string{"app": "cert"}
	_, err := FetchCursorPages[cursorItem](ac, "/api/history/logs/", params, 10)
	require.NoError(t, err)
	// The helper must leave no page_size/cursor residue in the caller's map.
	assert.Equal(t, map[string]string{"app": "cert"}, params)
}

// newPageServer slices its items the way the server's page-number pagination
// does—offset (page-1)*page_size, taken from the request itself—so a page_size
// that changes mid-walk shows up as duplicated and skipped items instead of
// passing silently.
func newPageServer(t *testing.T, total int, rec *requestRecorder) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		size, sizeErr := strconv.Atoi(r.URL.Query().Get("page_size"))
		page, pageErr := strconv.Atoi(r.URL.Query().Get("page"))
		if sizeErr != nil || pageErr != nil {
			t.Errorf("page and page_size must be integers, got page=%q page_size=%q",
				r.URL.Query().Get("page"), r.URL.Query().Get("page_size"))
			http.Error(w, "bad pagination query", http.StatusBadRequest)
			return
		}

		rec.record(r)

		offset := (page - 1) * size
		n := max(0, min(size, total-offset))
		results := make([]pageItem, 0, n)
		for i := range n {
			results = append(results, pageItem{ID: strconv.Itoa(offset + i)})
		}
		next := 0
		if offset+n < total {
			next = page + 1
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ListResponse[pageItem]{Count: total, Next: next, Results: results})
	}))
}

// sequentialIDs is what newPageServer must yield end to end: every item once, in order.
func sequentialIDs(n int) []string {
	ids := make([]string, 0, n)
	for i := range n {
		ids = append(ids, strconv.Itoa(i))
	}
	return ids
}

func servedIDs(items []pageItem) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}

func TestFetchPagesUpTo_WalksPagesWithoutGapsOrDuplicates(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		total         int
		limit         int
		wantPageSizes []string
		wantPages     []string
		wantLen       int
	}{
		{
			name:          "limit under one page takes one request",
			total:         500,
			limit:         25,
			wantPageSizes: []string{"25"},
			wantPages:     []string{"1"},
			wantLen:       25,
		},
		{
			name:          "limit over one page keeps page_size fixed at the cap",
			total:         500,
			limit:         250,
			wantPageSizes: []string{"100", "100", "100"},
			wantPages:     []string{"1", "2", "3"},
			wantLen:       250,
		},
		{
			name:          "stops when the server runs out before the limit",
			total:         120,
			limit:         250,
			wantPageSizes: []string{"100", "100"},
			wantPages:     []string{"1", "2"},
			wantLen:       120,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &requestRecorder{}
			ts := newPageServer(t, tt.total, rec)
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			items, err := FetchPagesUpTo[pageItem](ac, "/api/servers/notes/", nil, tt.limit)

			require.NoError(t, err)
			assert.Equal(t, sequentialIDs(tt.wantLen), servedIDs(items))
			assert.Equal(t, tt.wantPageSizes, rec.queried("page_size"))
			assert.ElementsMatch(t, tt.wantPages, rec.queried("page"))
		})
	}
}

func TestFetchPagesUpTo_TruncatesWhenServerOverServes(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"count":5,"next":0,"results":[{"id":"0"},{"id":"1"},{"id":"2"},{"id":"3"},{"id":"4"}]}`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	items, err := FetchPagesUpTo[pageItem](ac, "/api/servers/notes/", nil, 3)

	require.NoError(t, err)
	// Truncation keeps the first limit items, not the last: the walk starts at the newest page.
	assert.Equal(t, sequentialIDs(3), servedIDs(items))
}

func TestFetchPagesUpTo_SecondPageErrorDiscardsPartial(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "1" {
			_, _ = w.Write([]byte(`{"count":200,"next":2,"results":[{"id":"0"}]}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"detail":"internal server error"}`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	items, err := FetchPagesUpTo[pageItem](ac, "/api/servers/notes/", nil, 10)

	require.Error(t, err)
	// Which page of which endpoint failed is what makes a multi-page walk diagnosable.
	require.ErrorContains(t, err, "fetching page 2 from /api/servers/notes/")
	assert.Nil(t, items)
}

func TestFetchPagesUpTo_MalformedJSON(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results": [`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	items, err := FetchPagesUpTo[pageItem](ac, "/api/servers/notes/", nil, 10)

	require.Error(t, err)
	require.ErrorContains(t, err, "decoding page 1 from /api/servers/notes/")
	assert.Nil(t, items)
}

func TestFetchPagesUpTo_DoesNotMutateCallerParams(t *testing.T) {
	t.Parallel()
	rec := &requestRecorder{}
	ts := newPageServer(t, 10, rec)
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	params := map[string]string{"server": "srv-uuid"}

	_, err := FetchPagesUpTo[pageItem](ac, "/api/servers/notes/", params, 10)

	require.NoError(t, err)
	assert.Equal(t, map[string]string{"server": "srv-uuid"}, params)
}

func TestFetchPagesUpTo_NonPositiveLimit(t *testing.T) {
	t.Parallel()
	for _, limit := range []int{0, -1} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected request for limit %d: %s", limit, r.URL.String())
				http.Error(w, "unexpected request", http.StatusInternalServerError)
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			items, err := FetchPagesUpTo[pageItem](ac, "/api/servers/notes/", nil, limit)

			require.NoError(t, err)
			assert.Empty(t, items)
		})
	}
}

// A server that keeps claiming a next page while returning nothing would spin the loop forever.
func TestFetchPagesUpTo_StopsOnEmptyResults(t *testing.T) {
	t.Parallel()
	rec := &requestRecorder{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"count":500,"next":2,"results":[]}`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	items, err := FetchPagesUpTo[pageItem](ac, "/api/servers/notes/", nil, 100)

	require.NoError(t, err)
	assert.Empty(t, items)
	assert.Equal(t, []string{"1"}, rec.queried("page"))
}

func TestFetchAllPages_WalksEveryPageAtTheCap(t *testing.T) {
	t.Parallel()
	rec := &requestRecorder{}
	ts := newPageServer(t, 250, rec)
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	items, err := FetchAllPages[pageItem](ac, "/api/servers/notes/", nil)

	require.NoError(t, err)
	assert.Equal(t, sequentialIDs(250), servedIDs(items))
	assert.Equal(t, []string{"100", "100", "100"}, rec.queried("page_size"))
	assert.ElementsMatch(t, []string{"1", "2", "3"}, rec.queried("page"))
}

func TestFetchAllPages_ReadsLaterPagesConcurrentlyWithinTheBound(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const latency = 100 * time.Millisecond
		const pages = 1 + 2*maxConcurrentPages
		var inFlight, peak atomic.Int32
		server := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for n := inFlight.Add(1); ; {
				seen := peak.Load()
				if n <= seen || peak.CompareAndSwap(seen, n) {
					break
				}
			}
			defer inFlight.Add(-1)
			time.Sleep(latency)
			w.Header().Set("Content-Type", "application/json")
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			next := (page + 1) % (pages + 1)
			_ = json.NewEncoder(w).Encode(ListResponse[pageItem]{Count: pages, Next: next, Results: []pageItem{{ID: strconv.Itoa(page - 1)}}})
		}))
		ac := &client.AlpaconClient{HTTPClient: server.Client(), BaseURL: server.URL}
		start := time.Now()

		items, err := FetchAllPages[pageItem](ac, "/api/servers/notes/", nil)

		require.NoError(t, err)
		assert.Equal(t, sequentialIDs(pages), servedIDs(items))
		assert.Equal(t, int32(maxConcurrentPages), peak.Load())
		assert.Equal(t, 3*latency, time.Since(start))
	})
}

func TestFetchAllPages_FollowsNextWhenTheCountIsWrong(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		count int
	}{
		{name: "the list shrank and pages past the end are refused", count: 9},
		{name: "the list grew past the count", count: 2},
		{name: "the server states no count", count: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const served = 4
				w.Header().Set("Content-Type", "application/json")
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				if page > served {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"detail":"Invalid page."}`))
					return
				}
				next := (page + 1) % (served + 1)
				_ = json.NewEncoder(w).Encode(ListResponse[pageItem]{Count: tt.count, Next: next, Results: []pageItem{{ID: strconv.Itoa(page - 1)}}})
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			items, err := FetchAllPages[pageItem](ac, "/api/servers/notes/", nil)

			require.NoError(t, err)
			assert.Equal(t, sequentialIDs(4), servedIDs(items))
		})
	}
}

func TestFetchAllPages_KeepsEveryItemWhenTheListShiftsBetweenConcurrentPages(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		total   int
		perPage int
		early   int // the last page served before the shift, page 3 when zero
		shifted []string
		want    []string // what a one-by-one walk returns, an item shifted onto page 2 repeated
	}{
		{name: "a new item changes the count", total: 5, perPage: 1, shifted: []string{"new", "0", "1", "2", "3", "4"}, want: []string{"0", "0", "1", "2", "3", "4"}},
		{name: "an item moved to the front keeps the count", total: 5, perPage: 1, shifted: []string{"4", "0", "1", "2", "3"}, want: []string{"0", "0", "1", "2", "3"}},
		{name: "an item moved from page 2 to the last page", total: 6, perPage: 2, shifted: []string{"0", "1", "2", "4", "3", "5"}, want: []string{"0", "1", "2", "4", "3", "5"}},
		{name: "an item moved from the last page to page 2", total: 6, perPage: 2, shifted: []string{"0", "1", "5", "2", "3", "4"}, want: []string{"0", "1", "5", "2", "3", "4"}},
		{name: "an item moved to page 2 from a page not next to it", total: 8, perPage: 2, early: 4, shifted: []string{"0", "1", "7", "2", "3", "4", "5", "6"}, want: []string{"0", "1", "7", "2", "3", "4", "5", "6"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				// Page 3 is served before the shift and page 2 after it, so one item is on neither.
				early := max(3, tt.early)
				var earlyServed sync.WaitGroup
				earlyServed.Add(early - 2)
				requested := make([]atomic.Bool, early+1)
				server := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					page, _ := strconv.Atoi(r.URL.Query().Get("page"))
					ids := sequentialIDs(tt.total)
					if page >= 3 && page <= early && requested[page].CompareAndSwap(false, true) {
						defer earlyServed.Done()
					} else if page > 1 {
						earlyServed.Wait()
						ids = tt.shifted
					}
					w.Header().Set("Content-Type", "application/json")
					pages := len(ids) / tt.perPage
					if page > pages {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					response := ListResponse[pageItem]{Count: len(ids), Next: (page + 1) % (pages + 1)}
					for _, id := range ids[(page-1)*tt.perPage : page*tt.perPage] {
						response.Results = append(response.Results, pageItem{ID: id})
					}
					_ = json.NewEncoder(w).Encode(response)
				}))
				ac := &client.AlpaconClient{HTTPClient: server.Client(), BaseURL: server.URL}

				items, err := FetchAllPages[pageItem](ac, "/api/servers/notes/", nil)

				require.NoError(t, err)
				assert.Equal(t, tt.want, servedIDs(items))
			})
		})
	}
}

func TestFetchAllPages_CancelsThePagesReadAheadOnceTheListChanges(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const pages = 6
		var requested [pages + 1]atomic.Int32
		var canceled, canceledBeforeFallback atomic.Int32
		server := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			count := pages
			switch first := requested[page].Add(1) == 1; {
			case page == 2:
				time.Sleep(time.Millisecond) // lets the pages read ahead arrive first
				count++
			case page > 2 && page <= 1+maxConcurrentPages && first:
				select {
				case <-r.Context().Done():
					canceled.Add(1)
				case <-time.After(time.Minute):
				}
				return
			case page == 3:
				time.Sleep(time.Millisecond) // lets the cancellation reach the server
				canceledBeforeFallback.Store(canceled.Load())
			}
			w.Header().Set("Content-Type", "application/json")
			next := (page + 1) % (pages + 1)
			_ = json.NewEncoder(w).Encode(ListResponse[pageItem]{Count: count, Next: next, Results: []pageItem{{ID: strconv.Itoa(page - 1)}}})
		}))
		ac := &client.AlpaconClient{HTTPClient: server.Client(), BaseURL: server.URL}

		items, err := FetchAllPages[pageItem](ac, "/api/servers/notes/", nil)

		require.NoError(t, err)
		assert.Equal(t, sequentialIDs(pages), servedIDs(items))
		assert.Equal(t, int32(maxConcurrentPages-1), canceledBeforeFallback.Load())
	})
}

func TestFetchAllPages_RereadsAThrottledConcurrentPage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		retryAfter string
		refusals   int32
		wantWait   time.Duration
		wantErr    bool
	}{
		{name: "waits as long as the server asks", retryAfter: "7", refusals: 1, wantWait: 7 * time.Second},
		{name: "waits a second when the server names no delay", refusals: 1, wantWait: time.Second},
		{name: "fails when the page is refused again", retryAfter: "7", refusals: 2, wantWait: 7 * time.Second, wantErr: true},
		{name: "fails at once when the delay is over a minute", retryAfter: "61", refusals: 1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const pages = 6
				var refused atomic.Int32
				server := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					page, _ := strconv.Atoi(r.URL.Query().Get("page"))
					if page == 3 && refused.Add(1) <= tt.refusals {
						if tt.retryAfter != "" {
							w.Header().Set("Retry-After", tt.retryAfter)
						}
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = w.Write([]byte(`{"detail":"Request was throttled."}`))
						return
					}
					next := (page + 1) % (pages + 1)
					_ = json.NewEncoder(w).Encode(ListResponse[pageItem]{Count: pages, Next: next, Results: []pageItem{{ID: strconv.Itoa(page - 1)}}})
				}))
				ac := &client.AlpaconClient{HTTPClient: server.Client(), BaseURL: server.URL}
				start := time.Now()

				items, err := FetchAllPages[pageItem](ac, "/api/servers/notes/", nil)

				assert.Equal(t, tt.wantWait, time.Since(start))
				if tt.wantErr {
					assert.Equal(t, http.StatusTooManyRequests, utils.HTTPStatusCode(err))
					return
				}
				require.NoError(t, err)
				assert.Equal(t, sequentialIDs(pages), servedIDs(items))
			})
		})
	}
}

func TestFetchAllPages_WaitsOutAThrottleAfterItStopsReadingAhead(t *testing.T) {
	t.Parallel()
	const pages = 4
	tests := []struct {
		name       string
		page2Count int
		refusals   map[int][]string // the Retry-After of each request for a page in turn, empty when it is served
		wantWait   time.Duration
		wantErr    bool
	}{
		{name: "page 3 was refused before page 2 shows a changed count", page2Count: pages + 1, refusals: map[int][]string{3: {"7"}}, wantWait: 7 * time.Second},
		{name: "pages 2 and 3 are refused together", page2Count: pages, refusals: map[int][]string{2: {"1"}, 3: {"7"}}, wantWait: 7 * time.Second},
		{name: "page 3 is refused only when read again", page2Count: pages, refusals: map[int][]string{2: {"1"}, 3: {"", "7"}}, wantWait: 8 * time.Second},
		{name: "page 2 is refused for the first time after the wait page 3 asked for", page2Count: pages + 1, refusals: map[int][]string{2: {"", "1"}, 3: {"7"}}, wantWait: 8 * time.Second},
		{name: "page 3 was refused for over a minute", page2Count: pages + 1, refusals: map[int][]string{3: {"61"}}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var requested [pages + 1]atomic.Int32
				server := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					page, _ := strconv.Atoi(r.URL.Query().Get("page"))
					request := int(requested[page].Add(1))
					count := pages
					if page == 2 {
						count = tt.page2Count
						if request == 1 {
							time.Sleep(time.Millisecond) // the pages read ahead are answered first
						}
					}
					w.Header().Set("Content-Type", "application/json")
					if refusals := tt.refusals[page]; request <= len(refusals) && refusals[request-1] != "" {
						w.Header().Set("Retry-After", refusals[request-1])
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = w.Write([]byte(`{"detail":"Request was throttled."}`))
						return
					}
					next := (page + 1) % (pages + 1)
					_ = json.NewEncoder(w).Encode(ListResponse[pageItem]{Count: count, Next: next, Results: []pageItem{{ID: strconv.Itoa(page - 1)}}})
				}))
				ac := &client.AlpaconClient{HTTPClient: server.Client(), BaseURL: server.URL}
				start := time.Now()

				items, err := FetchAllPages[pageItem](ac, "/api/servers/notes/", nil)

				assert.Equal(t, tt.wantWait+time.Millisecond, time.Since(start))
				if tt.wantErr {
					assert.Equal(t, http.StatusTooManyRequests, utils.HTTPStatusCode(err))
					return
				}
				require.NoError(t, err)
				assert.Equal(t, sequentialIDs(pages), servedIDs(items))
				assert.Equal(t, int32(len(tt.refusals[3])+1), requested[3].Load())
			})
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFetchAllPages_WaitsOutAThrottleThatArrivesAsItStopsReadingAhead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var requested atomic.Int32
		server := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			count := 3
			if page == 2 {
				time.Sleep(time.Millisecond) // page 3 is requested first
				count++
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ListResponse[pageItem]{Count: count, Next: (page + 1) % 4, Results: []pageItem{{ID: strconv.Itoa(page - 1)}}})
		}))
		httpClient := server.Client()
		served := httpClient.Transport
		httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Query().Get("page") != "3" || requested.Add(1) > 1 {
				return served.RoundTrip(r)
			}
			<-r.Context().Done() // the refusal is in hand just as the read-ahead is canceled
			refusal := httptest.NewRecorder()
			refusal.Header().Set("Content-Type", "application/json")
			refusal.Header().Set("Retry-After", "7")
			refusal.WriteHeader(http.StatusTooManyRequests)
			_, _ = refusal.WriteString(`{"detail":"Request was throttled."}`)
			return refusal.Result(), nil
		})
		ac := &client.AlpaconClient{HTTPClient: httpClient, BaseURL: server.URL}
		start := time.Now()

		items, err := FetchAllPages[pageItem](ac, "/api/servers/notes/", nil)

		require.NoError(t, err)
		assert.Equal(t, sequentialIDs(3), servedIDs(items))
		assert.Equal(t, 7*time.Second+2*time.Millisecond, time.Since(start))
	})
}

func TestFetchAllPages_StopsWaitingOnAThrottledPageOnceTheAgentIsBlocked(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		server := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Query().Get("page") {
			case "":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"code":"agent_blocked","detail":"This AI agent is blocked."}`))
			case "1":
				_, _ = w.Write([]byte(`{"count":2,"next":2,"results":[{"id":"0"}]}`))
			default:
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"detail":"Request was throttled."}`))
			}
		}))
		ac := &client.AlpaconClient{HTTPClient: server.Client(), BaseURL: server.URL}
		start := time.Now()
		go func() {
			time.Sleep(time.Second)
			_, _ = ac.SendGetRequest("/api/other/")
		}()

		_, err := FetchAllPages[pageItem](ac, "/api/servers/notes/", nil)

		assert.True(t, utils.IsAgentBlocked(err), "error: %v", err)
		assert.Equal(t, time.Second, time.Since(start))
	})
}

// reachPageServer answers page N with pages[N-1], so a test can vary the envelope per page.
func reachPageServer(t *testing.T, pages []string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		if err != nil || page < 1 || page > len(pages) {
			t.Errorf("unexpected page %q", r.URL.Query().Get("page"))
			http.Error(w, "unexpected page", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(pages[page-1]))
	}))
}

func TestFetchPagesUpToWithReach_ReadsTheFirstPagesReach(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		pages []string
		limit int
		want  Reach
		ids   []string
	}{
		{
			name:  "a stated value",
			pages: []string{`{"next":0,"reach":"bound","results":[{"id":"0"}]}`},
			limit: 10,
			want:  Reach{Raw: json.RawMessage(`"bound"`), Value: "bound"},
			ids:   []string{"0"},
		},
		{
			name:  "an empty page keeps its reach",
			pages: []string{`{"next":0,"reach":"self","results":[]}`},
			limit: 10,
			want:  Reach{Raw: json.RawMessage(`"self"`), Value: "self"},
			ids:   []string{},
		},
		{
			name:  "an absent key is not stated",
			pages: []string{`{"next":0,"results":[{"id":"0"}]}`},
			limit: 10,
			want:  Reach{},
			ids:   []string{"0"},
		},
		{
			name:  "a null value is not stated",
			pages: []string{`{"next":0,"reach":null,"results":[{"id":"0"}]}`},
			limit: 10,
			want:  Reach{},
			ids:   []string{"0"},
		},
		{
			name:  "a value this build does not know is kept as sent",
			pages: []string{`{"next":0,"reach":"tenant","results":[]}`},
			limit: 10,
			want:  Reach{Raw: json.RawMessage(`"tenant"`), Value: "tenant"},
			ids:   []string{},
		},
		{
			name:  "a non-string value is kept as its JSON text",
			pages: []string{`{"next":0,"reach":{"kind":"org"},"results":[]}`},
			limit: 10,
			want:  Reach{Raw: json.RawMessage(`{"kind":"org"}`), Value: `{"kind":"org"}`},
			ids:   []string{},
		},
		{
			name: "pages that agree leave Changed unset",
			pages: []string{
				`{"next":2,"reach":"org","results":[{"id":"0"}]}`,
				`{"next":0,"reach":"org","results":[{"id":"1"}]}`,
			},
			limit: 10,
			want:  Reach{Raw: json.RawMessage(`"org"`), Value: "org"},
			ids:   []string{"0", "1"},
		},
		{
			name: "a later page that differs sets Changed and keeps the first value",
			pages: []string{
				`{"next":2,"reach":"bound","results":[{"id":"0"}]}`,
				`{"next":0,"reach":"self","results":[{"id":"1"}]}`,
			},
			limit: 10,
			want:  Reach{Raw: json.RawMessage(`"bound"`), Value: "bound", Changed: true},
			ids:   []string{"0", "1"},
		},
		{
			name: "a later page that states a value the first did not sets Changed",
			pages: []string{
				`{"next":2,"results":[{"id":"0"}]}`,
				`{"next":0,"reach":"org","results":[{"id":"1"}]}`,
			},
			limit: 10,
			want:  Reach{Changed: true},
			ids:   []string{"0", "1"},
		},
		{
			// The tail is met on page 1, so page 2 is never read: had it been, its self would set Changed.
			name: "a page past the limit is not read",
			pages: []string{
				`{"next":2,"reach":"bound","results":[{"id":"0"}]}`,
				`{"next":0,"reach":"self","results":[{"id":"1"}]}`,
			},
			limit: 1,
			want:  Reach{Raw: json.RawMessage(`"bound"`), Value: "bound"},
			ids:   []string{"0"},
		},
		{
			name: "a later page that drops the key sets Changed",
			pages: []string{
				`{"next":2,"reach":"org","results":[{"id":"0"}]}`,
				`{"next":0,"results":[{"id":"1"}]}`,
			},
			limit: 10,
			want:  Reach{Raw: json.RawMessage(`"org"`), Value: "org", Changed: true},
			ids:   []string{"0", "1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := reachPageServer(t, tt.pages)
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			items, reach, err := FetchPagesUpToWithReach[pageItem](ac, "/api/rbac/role-audit-logs/", nil, tt.limit)

			require.NoError(t, err)
			assert.Equal(t, tt.want, reach)
			assert.Equal(t, tt.ids, servedIDs(items))
		})
	}
}

// FetchPagesUpToWithReach shares FetchPagesUpTo's walk, which the tests above cover; what it adds
// on a failed page is that no reach comes back with the error.
func TestFetchPagesUpToWithReach_AFailedPageReturnsNoReach(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "1" {
			_, _ = w.Write([]byte(`{"next":2,"reach":"org","results":[{"id":"0"}]}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"detail":"internal server error"}`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	items, reach, err := FetchPagesUpToWithReach[pageItem](ac, "/api/rbac/role-audit-logs/", nil, 10)

	require.ErrorContains(t, err, "fetching page 2 from /api/rbac/role-audit-logs/")
	assert.Nil(t, items)
	assert.Equal(t, Reach{}, reach)
}

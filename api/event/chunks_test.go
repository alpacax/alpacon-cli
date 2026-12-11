package event

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// statusErr carries an HTTP status the way the API client's own errors do,
// which is what utils.HTTPStatusCode reads out of the chain.
type statusErr struct{ code int }

func (e *statusErr) Error() string       { return fmt.Sprintf("HTTP %d", e.code) }
func (e *statusErr) HTTPStatusCode() int { return e.code }

func TestGetCommandChunks_PassesSeqGteAndReturnsResults(t *testing.T) {
	t.Parallel()
	cmdID := "a1b2c3d4-1234-5678-abcd-000000000000"
	var capturedQuery string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.True(t, strings.HasPrefix(r.URL.Path, fmt.Sprintf("/api/events/commands/%s/chunks/", cmdID)),
			"unexpected path: %s", r.URL.Path)
		capturedQuery = r.URL.RawQuery

		resp := api.ListResponse[Chunk]{
			Count: 2,
			Results: []Chunk{
				{Seq: 5, Content: "hello\n"},
				{Seq: 6, Content: "world\n"},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	got, err := getCommandChunks(ac, testPathID(t, cmdID), 5, noSeqBound)
	require.NoError(t, err)
	assert.Equal(t, []Chunk{
		{Seq: 5, Content: "hello\n"},
		{Seq: 6, Content: "world\n"},
	}, got)
	assert.Contains(t, capturedQuery, "seq__gte=5")
	assert.Contains(t, capturedQuery, "ordering=seq")
	assert.NotContains(t, capturedQuery, "seq__lte")
}

func TestGetCommandOutput_ConcatenatesChunksInSeqOrder(t *testing.T) {
	t.Parallel()
	cmdID := "a1b2c3d4-1234-5678-abcd-000000000000"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := api.ListResponse[Chunk]{
			Count: 3,
			Results: []Chunk{
				{Seq: 1, Content: "b\n"},
				{Seq: 0, Content: "a\n"},
				{Seq: 2, Content: "c\n"},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	got, err := GetCommandOutput(ac, cmdID)
	require.NoError(t, err)
	assert.Equal(t, "a\nb\nc\n", got)
}

func TestGetCommandChunks_SortsBySeq(t *testing.T) {
	t.Parallel()
	cmdID := "a1b2c3d4-1234-5678-abcd-000000000000"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := api.ListResponse[Chunk]{
			Count: 3,
			Results: []Chunk{
				{Seq: 2, Content: "c\n"},
				{Seq: 0, Content: "a\n"},
				{Seq: 1, Content: "b\n"},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	got, err := getCommandChunks(ac, testPathID(t, cmdID), 0, noSeqBound)
	require.NoError(t, err)
	assert.Equal(t, []Chunk{
		{Seq: 0, Content: "a\n"},
		{Seq: 1, Content: "b\n"},
		{Seq: 2, Content: "c\n"},
	}, got)
}

func TestGetCommandChunks_SendsSeqLteWhenBounded(t *testing.T) {
	t.Parallel()
	cmdID := "a1b2c3d4-1234-5678-abcd-000000000000"
	tests := []struct {
		name    string
		fromSeq int
		toSeq   int
		wantQ   []string
	}{
		{"bounded range", 5, 8, []string{"seq__gte=5", "seq__lte=8"}},
		{"zero is a valid bound", 0, 0, []string{"seq__lte=0"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedQuery string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedQuery = r.URL.RawQuery
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(api.ListResponse[Chunk]{})
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			_, err := getCommandChunks(ac, testPathID(t, cmdID), tt.fromSeq, tt.toSeq)
			require.NoError(t, err)
			for _, want := range tt.wantQ {
				assert.Contains(t, capturedQuery, want)
			}
		})
	}
}

func TestPickCommandOutput(t *testing.T) {
	t.Parallel()
	fetchErr := errors.New("unexpected response from server (HTTP 500)")
	tests := []struct {
		name      string
		result    string
		chunked   string
		err       error
		want      string
		wantErr   error
		wantFetch bool
	}{
		{name: "the masked result wins over the raw chunks", result: "token=****", chunked: "token=s3cret", want: "token=****"},
		{name: "no result falls back to the chunks", chunked: "chunked", want: "chunked", wantFetch: true},
		{name: "a command that printed nothing stays empty", want: "", wantFetch: true},
		{name: "fetch failure with nothing to fall back on", err: fetchErr, wantErr: fetchErr, wantFetch: true},
		{name: "a 404 leaves an empty result standing", err: &statusErr{code: http.StatusNotFound}, want: "", wantFetch: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fetched := false
			got, err := pickCommandOutput(tt.result, func() (string, error) {
				fetched = true
				return tt.chunked, tt.err
			})
			assert.Equal(t, tt.wantFetch, fetched)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestResolveCommandOutputSurfacesFetchFailure pins the wiring pickCommandOutput
// cannot: that result and the fetch error reach the decision.
func TestResolveCommandOutputSurfacesFetchFailure(t *testing.T) {
	t.Parallel()
	const cmdID = "a1b2c3d4-1234-5678-abcd-000000000000"
	tests := []struct {
		name       string
		status     int
		result     string
		want       string
		wantErr    bool
		wantUnread bool
	}{
		{name: "nothing to fall back on is an error", status: http.StatusInternalServerError, wantErr: true},
		{name: "a result skips the chunk read", status: http.StatusInternalServerError, result: "masked", want: "masked", wantUnread: true},
		// The 404 tag has to survive the wrapping FetchAllPages puts around it,
		// which is the half a pure table cannot see.
		{name: "a server without the chunk endpoint is not a failure", status: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(tt.status)
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			got, err := ResolveCommandOutput(ac, cmdID, tt.result)
			if tt.wantUnread {
				assert.Zero(t, requests.Load())
			}
			if tt.wantErr {
				require.Error(t, err)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestGetCommandOutput_RefusesAPathTraversingIDBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	ts := testutil.NewNoRequestServer(t)
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := GetCommandOutput(ac, "../../etc/test")

	require.ErrorIs(t, err, utils.ErrInvalidID)
}

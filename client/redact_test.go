package client

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failingTransport struct{ err error }

func (f failingTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

// A transport error from a request whose URL carries a signed query, such as a
// download URL the server returned, must not print that query.
func TestTransportErrorsOmitTheQuery(t *testing.T) {
	t.Parallel()
	ac := &AlpaconClient{
		BaseURL:       "https://workspace.example",
		WorkspaceName: "my-workspace",
		HTTPClient:    &http.Client{Transport: failingTransport{err: context.DeadlineExceeded}},
	}
	const path = "/api/test/?X-Amz-Signature=secret123&X-Amz-Credential=cred"
	_, err := ac.SendGetRequest(path)

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret123")
	assert.NotContains(t, err.Error(), "X-Amz-Signature")
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

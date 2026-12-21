package webftp

import (
	"net/http"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
)

const logRoute = "GET /api/history/webftp-logs/"

func TestWebFTPLogPrintsTheTransfers(t *testing.T) {
	t.Parallel()
	ts := cmdtest.Server(t, map[string]cmdtest.Reply{
		logRoute: {Status: http.StatusOK, Body: `{"results": [{"added_at": "2026-11-01T09:00:00Z", "file_name": "backup.tar.gz", "action": "upload", "size": 1024, "success": true, "user": {"name": "alice"}, "server": {"name": "my-server"}}]}`},
	})

	stdout, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command { return NewWebFTPCmd(ts.Factory(), ios) }, "--tail", "1")

	assert.Equal(t, 0, code, stderr)
	assert.Contains(t, stdout, `"backup.tar.gz"`)
	assert.Contains(t, stdout, `"my-server"`)
}

func TestWebFTPLogFails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		args     []string
		wantCode int
		want     string
		wantHits int
	}{
		{name: "tail zero", args: []string{"--tail", "0"}, wantCode: utils.ExitCodeUsageError, want: "--tail must be a positive integer."},
		{name: "unknown server", args: []string{"--server", "my-server"}, wantCode: utils.ExitCodeGeneralError, want: `Failed to get WebFTP logs: --server "my-server"`},
		{name: "server error", wantCode: utils.ExitCodeGeneralError, want: "Failed to get WebFTP logs", wantHits: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/servers/servers/": {Status: http.StatusOK, Body: `{"count": 0, "results": []}`},
				logRoute:                    {Status: http.StatusInternalServerError, Body: `{"detail": "unavailable"}`},
			})

			failure, code := cmdtest.Run(NewWebFTPCmd(ts.Factory(), utils.Stdio), tt.args...)

			assert.Equal(t, tt.wantCode, code)
			assert.Contains(t, failure, tt.want)
			assert.Equal(t, tt.wantHits, ts.Hits(logRoute))
		})
	}
}

func TestWebFTPLogNullableSize(t *testing.T) {
	t.Parallel()
	ts := cmdtest.Server(t, map[string]cmdtest.Reply{
		logRoute: {Status: http.StatusOK, Body: `{"results":[{"file_name":"unfinished","size":null},{"file_name":"empty","size":0,"success":true,"download_link_path":"/api/webftp/downloads/id/download-link/"},{"file_name":"full","size":12345}]}`},
	})
	build := func(ios *utils.IOStreams) *cobra.Command { return NewWebFTPCmd(ts.Factory(), ios) }
	table, stderr, code := cmdtest.RunCaptured(build)
	assert.Equal(t, 0, code, stderr)
	assert.Regexp(t, `unfinished[^\n]*unknown`, table)
	assert.Regexp(t, `empty[^\n]*\s0\s`, table)
	assert.Regexp(t, `full[^\n]*12345`, table)
	stdout, stderr, code := cmdtest.RunJSON(build)
	assert.Equal(t, 0, code, stderr)
	assert.Contains(t, stdout, `"size": null`)
	assert.Contains(t, stdout, `"size": 0`)
	assert.Contains(t, stdout, `"size": 12345`)
}

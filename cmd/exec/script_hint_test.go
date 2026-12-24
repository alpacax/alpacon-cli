package exec

import (
	"bytes"
	"testing"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCarriesScriptBody(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, command string
		want          bool
	}{
		{"heredoc into a shell", "bash -s <<'EOF'\nset -e\ndf -h\nEOF", true},
		{"heredoc that writes a script", "cat > /tmp/x.sh <<EOF\ndf -h\nEOF", true},
		{"multi-line bash -c", "bash -c 'set -e\nfor s in a b; do\n  systemctl is-active $s\ndone'", true},
		{"multi-line python -c", "/usr/bin/python3 -c 'import os\nfor f in os.listdir():\n  print(f)'", true},
		{"shebang", `bash -c \#!/bin/bash$'\n'set\ -u`, true},
		{"decoded payload into a shell", "echo ZGYgLWg= | base64 -d | bash", true},
		{"decoded payload into a script file", "echo ZGYgLWg= | base64 --decode > /var/tmp/x.sh && bash /var/tmp/x.sh", true},
		{"one-line bash -c", "bash -c 'df -h | tail -1'", false},
		{"decoded secret", "kubectl get secret db -o jsonpath='{.data.pw}' | base64 -d", false},
		{"decoded certificate", "echo LS0t | base64 -d > /etc/ssl/site.pem", false},
		{"here-string", "tr a b <<< abc\n", false},
		{"multi-line SQL", "psql -c 'select 1\nfrom t\nwhere x'", false},
		{"plain command", "systemctl status nginx", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, carriesScriptBody(tt.command))
		})
	}
}

func TestServerScriptPath(t *testing.T) {
	t.Parallel()
	tests := []struct{ command, want string }{
		{"bash /tmp/x.sh --days 14", "/tmp/x.sh"},
		{"cd /srv && sudo bash -x '/srv/x.sh'", "/srv/x.sh"},
		{"/usr/bin/python3 /opt/job.py", "/opt/job.py"},
		{"chmod +x /tmp/x.sh && /tmp/x.sh", "/tmp/x.sh"},
		{"cat /tmp/x.sh", ""},
		{"ls -l /tmp/x.sh; id", ""},
		{"bash x.sh", ""},
		{"docker exec web bash /app/x.sh", ""},
		{"kubectl exec pod -- sh /app/x.sh", ""},
	}
	for _, tt := range tests {
		t.Run(tt.command, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, serverScriptPath(tt.command))
		})
	}
}

func TestPrintScriptHint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, want string
		args       []string
	}{
		{"script by path keeps the account", "alpacon exec -u deploy --file /tmp/x.sh --from-server prod\n", []string{"-u", "deploy", "prod", "--", "bash", "/tmp/x.sh"}},
		{"script body", "alpacon exec --upload --file /path/to/script.sh --file-from ./script.sh prod\n", []string{"prod", "--", "bash -s <<EOF\ndf\nEOF"}},
		{"plain command", "", []string{"prod", "--", "uptime"}},
		{"verified file", "", []string{"--file", "/tmp/x.sh", "prod"}},
		{"environment the file lane cannot take", "", []string{"--env=A=b", "prod", "--", "bash", "/tmp/x.sh"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ios, _, _ := utils.TestIOStreams()
			parsed := ParseRemoteExecArgs(ios, tt.args)
			require.Empty(t, parsed.Err)
			var stderr bytes.Buffer

			printScriptHint(&stderr, parsed)

			if tt.want == "" {
				assert.Empty(t, stderr.String())
				return
			}
			assert.Contains(t, stderr.String(), "  "+tt.want)
			assert.Contains(t, stderr.String(), "webftp")
		})
	}
}

// Serial: these swap the newCommandStream and selectWorkSession seams.
func TestExecHintsAtTheFileLaneAfterAScriptRan(t *testing.T) {
	for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
		t.Run(format, func(t *testing.T) {
			home := t.TempDir()
			writeExecCommandTestConfig(t, home, "https://workspace.example")
			t.Setenv("HOME", home)
			installSubmittingStream(t, submittedRun{id: submittedCommandID, output: "done\n", settled: &event.EventDetails{Result: "done\n"}})
			installExecOfferSelection(t, worksession.Command)
			ios, stdout, stderr := utils.TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(format))
			parsed := ParseRemoteExecArgs(ios, []string{"prod", "--", "bash", "/tmp/x.sh"})

			require.NoError(t, RemoteExec(ios, testClientFactory("https://workspace.example"), stdout, stderr, parsed))

			assert.Equal(t, "done\n", stdout.String(), "the hint stays off stdout")
			assert.Contains(t, stderr.String(), "--file /tmp/x.sh --from-server prod")
		})
	}
}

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
		{"two-line bash -c", "bash -c 'echo one\necho two'", true},
		{"heredoc into a container", "kubectl exec -i pod -- python - <<'PY'\nprint(1)\nPY", true},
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

func TestScriptRun(t *testing.T) {
	t.Parallel()
	tests := []struct {
		command string
		want    *event.FileExecutionSuggestion
	}{
		{"bash /tmp/x.sh", &event.FileExecutionSuggestion{Path: "/tmp/x.sh", InterpreterName: "bash", Args: []string{}}},
		{"python3 /opt/job.py --days 14", &event.FileExecutionSuggestion{Path: "/opt/job.py", InterpreterName: "python3", Args: []string{"--days", "14"}}},
		{"/usr/bin/python3 /opt/job", &event.FileExecutionSuggestion{Path: "/opt/job", Interpreter: "/usr/bin/python3", Args: []string{}}},
		{"sudo bash /srv/x.sh", nil},
		{"bash -x /srv/x.sh", nil},
		{"cd /srv && bash /srv/x.sh", nil},
		{"bash /srv/x.sh 'a b'", nil},
		{"./venv/bin/python /srv/x.py", nil},
		{"/tmp/x.sh", nil},
		{"cat /tmp/x.sh", nil},
		{"bash x.sh", nil},
		{"docker exec web bash /app/x.sh", nil},
	}
	for _, tt := range tests {
		t.Run(tt.command, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, scriptRun(tt.command))
		})
	}
}

func TestPrintScriptHint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, want string
		args       []string
	}{
		{"script by path keeps the account", "alpacon exec -u deploy --file /tmp/x.sh --from-server prod\n", []string{"-u", "deploy", "prod", "--", "/bin/bash", "/tmp/x.sh"}},
		{"script by path keeps the interpreter", "alpacon exec --file /opt/job.py --from-server --interpreter /usr/bin/python3 prod\nPut the script's arguments after --.\n", []string{"prod", "--", "/usr/bin/python3", "/opt/job.py", "--days", "14"}},
		{"script body only checked", "", []string{"prod", "--", "echo ZGYgLWg= | base64 -d > /tmp/x.sh && bash -n /tmp/x.sh"}},
		{"sudo", "", []string{"prod", "--", "sudo", "bash", "/srv/x.sh"}},
		{"script body", "alpacon exec --upload --file /path/to/script.sh --file-from ./script.sh prod\n", []string{"prod", "--", "bash -s <<EOF\ndf\nEOF"}},
		{"script body in a container keeps the container command", "alpacon exec --upload --file /path/to/script.sh --file-from ./script.sh prod\n", []string{"prod", "--", "docker exec -i web sh <<EOF\ndf\nEOF"}},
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
			assert.NotContains(t, stderr.String(), "14")
			assert.Contains(t, stderr.String(), "webftp")
			assert.Contains(t, stderr.String(), "file_exec_unsupported_agent")
		})
	}
}

func TestScriptHintAsksForTheDecodedScript(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer

	printScriptHint(&stderr, RemoteExecArgs{Server: "prod", Command: "echo ZGYgLWg= | base64 -d | bash"})

	assert.Contains(t, stderr.String(), "save the script itself, decoded, to a local file")
	assert.NotContains(t, stderr.String(), "save all of it")
	assert.Contains(t, stderr.String(), "do not use it only to save or check one")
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
			parsed := ParseRemoteExecArgs(ios, []string{"prod", "--", "/bin/bash", "/tmp/x.sh"})

			require.NoError(t, RemoteExec(ios, testClientFactory("https://workspace.example"), stdout, stderr, parsed))

			assert.Equal(t, "done\n", stdout.String(), "the hint stays off stdout")
			assert.Contains(t, stderr.String(), "alpacon exec --work-session old-session --file /tmp/x.sh --from-server prod")
		})
	}
}

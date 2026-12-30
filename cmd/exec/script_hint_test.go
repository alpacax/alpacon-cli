package exec

import (
	"bytes"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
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
		{"decoded payload into a shell with options", "echo ZGYgLWg= | base64 -d | sudo /bin/bash -es", true},
		{"decoded payload into stdin of python", "echo cHJpbnQoMSk= | base64 -d | python3.11 - --days 14", true},
		{"decoded payload across a line break", "echo ZGYgLWg= | base64 -d |\n  bash", true},
		{"decoded data into a one-line program", "base64 -d /tmp/data.b64 | python3 -c 'import sys; print(sys.stdin.read())'", false},
		{"decoded data into perl -ne", "base64 -d /tmp/data.b64 | perl -ne 'print if /x/'", false},
		{"decoded data into a script file", "echo ZGYgLWg= | base64 -d | python3 /opt/load.py", false},
		{"decoded data into a relative script file", "echo ZGYgLWg= | base64 -d | bash -e load.sh", false},
		{"decoded payload into a shell with pipefail", "base64 -d /tmp/d | bash -eo pipefail", true},
		{"decoded payload into stdin by path", "base64 -d /tmp/d | bash /dev/stdin --days 14", true},
		{"decoded payload into a shell with -s and arguments", "base64 -d /tmp/d | bash -s /srv/data", true},
		{"decoded payload into a shell with redirected output", "base64 -d /tmp/d | sh > /tmp/out.log 2>&1", true},
		{"decoded payload inside another shell", "ssh web 'base64 -d /tmp/d | bash'", true},
		{"decoded payload unpacked into a script file", "base64 -d /tmp/d | gunzip > /tmp/x.sh", true},
		{"decoded payload into tee", "base64 -d /tmp/d | sudo tee -a /tmp/x.sh > /dev/null", true},
		{"decoded payload after decoded data", "base64 -d /tmp/d; base64 -d /tmp/d | python3", true},
		{"decoded data into pipefail and -c", "base64 -d /tmp/d | bash -o pipefail -c 'cat'", false},
		{"decoded data after an option with a value", "base64 -d /tmp/d | python3 -W ignore -c 'print(input())'", false},
		{"decoded data into a module", "base64 -d /tmp/d | python3 -m json.tool", false},
		{"decoded data into python -s -c", "base64 -d /tmp/d | python3 -s -c 'print(input())'", false},
		{"decoded data into a script without a suffix", "base64 -d /tmp/d | bash -e load", false},
		{"decoded data into a quoted script file", "base64 -d /tmp/d | python3 \"/opt/my load.py\"", false},
		{"decoded data into a program with redirected output", "base64 -d /tmp/d | python3 render.py > /tmp/result.py", false},
		{"decoded data into a program piped to a shell", "base64 -d /tmp/d | python3 -c 'print(input())' | bash", false},
		{"decoded data into a one-line program after a line break", "base64 -d /tmp/d |\n  python3 -c 'print(input())'", false},
		{"decoded payload into a shell with long options", "base64 -d /tmp/d | bash --noprofile --norc", true},
		{"decoded payload into stdin after an option with a value", "base64 -d /tmp/d | python3 -W ignore -", true},
		{"decoded payload forwarded by absolute path", "base64 -d /tmp/d | sudo /usr/bin/cat > /tmp/x.sh && bash /tmp/x.sh", true},
		{"decoded payload into tee by absolute path", "base64 -d /tmp/d | /usr/bin/tee /tmp/x.sh", true},
		{"decoded payload into shell options inside another shell", "ssh web 'base64 -d /tmp/d | bash -eu'", true},
		{"decoded data into an attached perl program", "base64 -d /tmp/d | perl -ne'print if /x/'", false},
		{"decoded data into an attached shell program", "base64 -d /tmp/d | bash -c'cat'", false},
		{"decoded data into a long option program", "base64 -d /tmp/d | node --eval 'read()'", false},
		{"decoded data into a script after long options", "base64 -d /tmp/d | bash --norc load", false},
		{"python option value with an equals sign", "base64 -d /tmp/d | python3 -X utf8=1 -", true},
		{"python warning filter", "base64 -d /tmp/d | python3 -W ignore::DeprecationWarning -", true},
		{"remote python with an option", "ssh web 'base64 -d /tmp/d | python3 -u'", true},
		{"remote python with an option value", "ssh web 'base64 -d /tmp/d | python3 -X utf8=1'", true},
		{"remote shell with pipefail", "ssh web 'base64 -d /tmp/d | bash -eo pipefail'", true},
		{"remote shell with -e", "ssh web 'base64 -d /tmp/d | bash -e'", true},
		{"attached program that starts with a space", "base64 -d /tmp/d | perl -ne' print if /x/'", false},
		{"attached shell program that starts with a space", "base64 -d /tmp/d | bash -c' cat'", false},
		{"remote python with a script", "ssh web 'base64 -d /tmp/d | python3 -u load.py'", false},
		{"python option value before a script", "base64 -d /tmp/d | python3 -X utf8=1 load.py", false},
		{"remote python with -E", "ssh web 'base64 -d /tmp/d | python3 -E'", true},
		{"remote perl with a module", "ssh web 'base64 -d /tmp/d | perl -MJSON -w'", true},
		{"python flags before an option value", "base64 -d /tmp/d | python3 -uW ignore::UserWarning", true},
		{"ruby with a library", "base64 -d /tmp/d | ruby -r json", true},
		{"shell with an rc file", "base64 -d /tmp/d | bash --rcfile /tmp/rc -i", true},
		{"perl -W before a script", "base64 -d /tmp/d | perl -W load.pl", false},
		{"python module attached to -m", "base64 -d /tmp/d | python3 -mtimeit", false},
		{"node print program", "base64 -d /tmp/d | node -p 'read()'", false},
		{"ruby library before a program", "base64 -d /tmp/d | ruby -r json -e 'puts 1'", false},
		{"node print from stdin", "base64 -d /tmp/d | node -p", true},
		{"node print from stdin with redirected output", "base64 -d /tmp/d | node -p > /tmp/out.txt", true},
		{"remote node print from stdin", "ssh web 'base64 -d /tmp/d | node -p'", true},
		{"node print program that starts with a space", "base64 -d /tmp/d | node -p' read()'", false},
		{"node print and evaluate", "base64 -d /tmp/d | node -pe 'read()'", false},
		{"end of options", "base64 -d /tmp/d | bash -e --", true},
		{"shell option turned off", "base64 -d /tmp/d | bash +o pipefail", true},
		{"long option with a separate value", "base64 -d /tmp/d | node --input-type module", true},
		{"script after the end of options", "base64 -d /tmp/d | bash -- load", false},
		{"script after a long option with a value", "base64 -d /tmp/d | node --require fs load.js", false},
		{"multi-line node print program", "base64 -d /tmp/d | node -p '\n  read()\n'", false},
		{"node print program after a semicolon", "base64 -d /tmp/d | node -p '; read()'", false},
		{"node print from stdin into a pipe", "base64 -d /tmp/d | node -p | cat", true},
		{"one-line bash -c", "bash -c 'df -h | tail -1'", false},
		{"decoded secret", "kubectl get secret db -o jsonpath='{.data.pw}' | base64 -d", false},
		{"decoded certificate", "echo LS0t | base64 -d > /etc/ssl/site.pem", false},
		{"here-string", "tr a b <<< abc\n", false},
		{"multi-line SQL", "psql -c 'select 1\nfrom t\nwhere x'", false},
		{"plain command", "systemctl status nginx", false},
		{"quoted program wrapped after a pipe", "bash -c 'df -h |\n  tail -5'", true},
		{"quoted program wrapped after ||", "bash -c 'test -f /tmp/a ||\n  touch /tmp/a'", true},
		{"decoded payload into bash with a quoted option value", "echo ZGYgLWg= | base64 -d | bash -o 'pipefail'", true},
		{"decoded payload into bash with a quoted stdin name", "echo ZGYgLWg= | base64 -d | bash '/dev/stdin'", true},
		{"decoded payload into python with a quoted option value", "echo ZGYgLWg= | base64 -d | python3 -W 'ignore'", true},
		{"decoded payload into bash with an attached redirection", "echo ZGYgLWg= | base64 -d | bash>/dev/null", true},
		{"decoded payload into bash before a comment", "echo ZGYgLWg= | base64 -d | bash # run", true},
		{"decoded payload through a quoted semicolon", "echo ZGYgLWg= | base64 -d | tr -d ';' | bash", true},
		{"second decoder feeds bash", "echo ZGYgLWg= | base64 -d | python3 -c 'print(input().split(\":\")[1])' | base64 -d | bash", true},
		{"decoder inside bash -c feeds bash", "bash -c 'base64 -d /tmp/x.b64' | bash", true},
		{"decoder inside nested quotes feeds sh", "ssh web 'bash -c \"base64 -d /tmp/x.b64\" | sh' && echo 'ok'", true},
		{"apostrophe in a comment before a decoder", "# don't\necho ZGYgLWg= | base64 -d | tr -d ';' | bash", true},
		{"line wrapped after a pipe and a comment", "df -h | # disks\n  tail -5", false},
		{"redirection before python -c", "echo ZGYgLWg= | base64 -d | python3 2>/dev/null -c 'print(input())'", false},
		{"bash -sc reads stdin as data", "echo ZGYgLWg= | base64 -d | bash -sc 'tr a-z A-Z'", false},
		{"node --eval= reads stdin as data", "echo ZGYgLWg= | base64 -d | node --eval=process.stdin", false},
		{"quoted semicolon before a script file", "echo ZGYgLWg= | base64 -d | grep ';' | python3 render.py", false},
		{"sudo with a user before tee", "base64 -d /tmp/x.b64 | sudo -u deploy tee /tmp/run.sh", true},
		{"sudo -n before tee", "base64 -d /tmp/x.b64 | sudo -n tee /tmp/run.sh", true},
		{"sudo with a user before bash", "base64 -d /tmp/x.b64 | sudo -u deploy bash", true},
		{"env before python", "base64 -d /tmp/x.b64 | env A=1 python3", true},
		{"line continuation before an option", "base64 -d /tmp/x.b64 | bash \\\n -e", true},
		{"node option that takes a value", "base64 -d /tmp/x.b64 | node --unhandled-rejections strict", true},
		{"process substitution as an argument", "base64 -d /tmp/x.b64 | bash -s -- <(printf hello)", true},
		{"tr strips CR before a script file", "base64 -d /tmp/x.b64 | tr -d '\\r' > /tmp/x.sh", true},
		{"quoted pipe before a line break", "bash -c 'echo \"a|\nb\"'", true},
		{"script name in a comment", "base64 -d /tmp/x.b64 | tee /dev/null # from run.sh", false},
		{"attached stdin redirection", "base64 -d /tmp/x.b64 | bash -e</dev/null", false},
		{"sudo with a user before a script file", "base64 -d /tmp/x.b64 | sudo -u deploy bash /srv/load.sh", false},
		{"decoder in a comment", "echo ready # base64 -d /tmp/x.b64 | sudo -u deploy bash", false},
		{"decoder in printed text", "printf '%s\\n' 'base64 -d /tmp/x.b64 | sudo -u deploy bash'", false},
		{"decoder in text printed on another host", "ssh web 'echo \"base64 -d /tmp/x.b64 | bash\"'", false},
		{"decoder in a commit message", "git commit -m 'base64 -d /tmp/x.b64 | bash'", false},
		{"decoder in a comment of a quoted program", "bash -c '# base64 -d /tmp/x.b64 | bash'", false},
		{"decoder in a substitution inside printed text", "echo \"$(base64 -d /tmp/x.b64 | bash)\"", true},
		{"printed text piped into bash", "echo 'base64 -d /tmp/x.b64 | bash' | bash", true},
		{"printed text saved as a script", "echo 'base64 -d /tmp/x.b64 | bash' > /tmp/x.sh", true},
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
		{"bash /opt/monthly\u00a0report.sh", nil},
		{"bash /opt/\u202ehs.x", nil},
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

func TestOnlyChecksSyntax(t *testing.T) {
	t.Parallel()
	for command, want := range map[string]bool{
		"bash -n /srv/x.sh":                                                                                         true,
		"bash -n <<'EOF'\necho hi\nEOF":                                                                             true,
		"bash -o noexec -s <<'EOF'\necho hi\nEOF":                                                                   true,
		"bash -o pipefail -o noexec /srv/x.sh":                                                                      true,
		"bash -eo noexec /srv/x.sh":                                                                                 true,
		"cat > /tmp/x.sh <<EOF\necho hi\nEOF\nbash -n /tmp/x.sh":                                                    true,
		"bash -s <<'EOF'\n# check with bash -n first\ndf -h\nEOF":                                                   false,
		"bash <<'EOF'\necho ZWNobw== | base64 -d > /tmp/x.sh\nbash -n /tmp/x.sh\nEOF":                               true,
		"bash -s <<'EOF'\nbash -n /tmp/x.sh && bash /tmp/x.sh\nEOF":                                                 false,
		"bash <<'EOF'\nbash -n /tmp/x.sh\nsudo /tmp/x.sh\nEOF":                                                      false,
		"bash <<'EOF'\n/bin/bash -n /tmp/x.sh && echo ok\nEOF":                                                      true,
		"bash -s <<'EOF'\necho ZWNobw== | /usr/bin/base64 -d > /tmp/x.sh\nbash -n /tmp/x.sh\nEOF":                   true,
		"bash <<'EOF'\n/usr/bin/apt-get install python3 curl\n/bin/chmod +x /tmp/x.sh\nbash -n /tmp/x.sh 2>&1\nEOF": true,
		"bash <<'EOF'\nfor f in /srv/*.sh; do bash -n \"$f\"; done\nEOF":                                            true,
		"bash <<'EOF'\nif bash -n /tmp/x.sh; then bash -euo pipefail /tmp/x.sh; fi\nEOF":                            false,
		"bash <<'EOF'\nbash -n /tmp/job && /tmp/job --all\nEOF":                                                     false,
		"bash <<'EOF'\nbash -n /tmp/x.sh\nout=$(/bin/bash /tmp/x.sh)\nEOF":                                          false,
		"bash <<'EOF'\nbash -n \"$f\" && sudo -n \"$f\"\nEOF":                                                       false,
		"bash <<'EOF'\nfind . /srv -name a\nbash -n /tmp/x.sh\nEOF":                                                 true,
		"bash <<'EOF'\nbash -n /tmp/x.sh && . /tmp/x.sh\nEOF":                                                       false,
		"bash -n <<'EOF'\nbash /tmp/x.sh\nEOF":                                                                      true,
		"cat > /tmp/x.sh <<END-OF\necho hi\nEND-OF\nbash -n /tmp/x.sh":                                              true,
		"cat > /tmp/x.sh <<EOF\nbash -n /srv/y.sh\nEOF\nbash /tmp/x.sh":                                             false,
		"bash -o pipefail /srv/x.sh":                                                                                false,
		"bash -o nounset /srv/x.sh":                                                                                 false,
		"bash --norc -o noexec <<'EOF'\necho hi\nEOF":                                                               true,
	} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, want, onlyChecksSyntax(command))
		})
	}
}

func TestScriptRanToEnd(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		result error
		want   bool
	}{
		"succeeded":             {nil, true},
		"script failed":         {&event.RemoteCommandError{Output: "x"}, true},
		"stuck":                 {&event.CommandStatusError{Status: "stuck"}, false},
		"agent disconnected":    {&event.CommandStatusError{Status: "error", ErrorPhase: "agent_disconnected"}, false},
		"cancelled":             {&event.CommandStatusError{Status: "cancelled"}, false},
		"terminated by a block": {&event.RemoteCommandError{ErrorPhase: "terminated", DenialCode: utils.AgentBlocked}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, scriptRanToEnd(&client.AlpaconClient{}, tt.result))
		})
	}
}

func TestScriptHintTakesDecodedInputAsData(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer

	printScriptHint(&stderr, RemoteExecArgs{Server: "prod", Command: "base64 -d /tmp/data.b64 | python3 -c 'import sys\nfor line in sys.stdin:\n    print(line)'"})

	assert.Contains(t, stderr.String(), "save all of it")
	assert.NotContains(t, stderr.String(), "decoded")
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

// Serial, for the same seams.
func TestExecGivesNoHintForACommandWithoutAnExit(t *testing.T) {
	home := t.TempDir()
	writeExecCommandTestConfig(t, home, "https://workspace.example")
	t.Setenv("HOME", home)
	installSubmittingStream(t, submittedRun{id: submittedCommandID, err: &event.CommandStatusError{Status: "stuck"}})
	installExecOfferSelection(t, worksession.Command)
	ios, stdout, stderr := utils.TestIOStreams()
	parsed := ParseRemoteExecArgs(ios, []string{"prod", "--", "/bin/bash", "/tmp/x.sh"})

	require.Error(t, RemoteExec(ios, testClientFactory("https://workspace.example"), stdout, stderr, parsed))

	assert.NotContains(t, stderr.String(), "Hint: this command line")
}

// Serial: the poll tick is package state.
func TestExecGivesNoHintWhenALaterRequestIsBlocked(t *testing.T) {
	origTick := event.CommandPollTick
	t.Cleanup(func() { event.CommandPollTick = origTick })
	event.CommandPollTick = 10 * time.Millisecond
	fake := blockLaterServer(t, `{"id":"`+logsWaitJobID+`","status":"completed","success":true,"exit_code":0}`, testutil.AgentBlockedBody)

	_, stderr, _ := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
		root := &cobra.Command{Use: "alpacon"}
		root.AddCommand(NewExecCmd(fake.Factory(), ios))
		return root
	}, "exec", "web", "--", "/bin/bash", "/tmp/x.sh")

	assert.Contains(t, stderr, "a later request was refused")
	assert.NotContains(t, stderr, "Hint: this command line")
}

func TestScriptHintAfterACheckAndARun(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer

	printScriptHint(&stderr, RemoteExecArgs{Server: "prod", Command: "bash -s <<'EOF'\nbash -n /tmp/x.sh && bash /tmp/x.sh\nEOF"})

	assert.Contains(t, stderr.String(), "--upload --file")
}

func TestNoScriptHintAfterOnlyACheck(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer

	printScriptHint(&stderr, RemoteExecArgs{Server: "prod", Command: "bash -s <<'EOF'\necho ZWNobw== | /usr/bin/base64 -d > /tmp/x.sh\nbash -n /tmp/x.sh\nEOF"})

	assert.Empty(t, stderr.String())
}

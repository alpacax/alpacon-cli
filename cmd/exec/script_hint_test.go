package exec

import (
	"bytes"
	"strings"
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
		{"one-line bash -c", "bash -c 'df -h | tail -1'", false},
		{"decoded secret", "kubectl get secret db -o jsonpath='{.data.pw}' | base64 -d", false},
		{"decoded certificate", "echo LS0t | base64 -d > /etc/ssl/site.pem", false},
		{"here-string", "tr a b <<< abc\n", false},
		{"multi-line SQL", "psql -c 'select 1\nfrom t\nwhere x'", false},
		{"plain command", "systemctl status nginx", false},
		{"substituted payload echoed into bash", "echo \"$(base64 -d /tmp/x.b64)\" | bash", true},
		{"backtick payload echoed into bash", "echo \"`base64 -d /tmp/x.b64`\" | bash", true},
		{"substituted payload saved as a script", "echo \"$(base64 -d /tmp/x.b64)\" > /tmp/x.sh", true},
		{"loop piped into bash", "for f in a b; do base64 -d $f; done | bash", true},
		{"while loop piped into bash", "while read f; do base64 -d $f; done | bash", true},
		{"condition piped into bash", "if true; then base64 -d a; fi | bash", true},
		{"case piped into bash", "case a in a) base64 -d a;; esac | bash", true},
		{"syntax check before a run", "base64 -d a | bash -n; base64 -d a | bash", true},
		{"stdin duplicated onto itself", "base64 -d /tmp/x.b64 | bash -s <&0", true},
		{"stdout duplicated onto itself", "base64 -d a 1>&1 | bash", true},
		{"printed command run by xargs", "echo 'base64 -d a | bash' | xargs -0 bash -c", true},
		{"escaped quotes around stdin", "bash -c \"base64 -d a | bash \\\"/dev/stdin\\\"\"", true},
		{"escaped apostrophe before a decoder", "echo $'it\\'s'; base64 -d a | bash", true},
		{"many decoders before a run", strings.Repeat("base64 -d a > b; ", 25) + "base64 -d a | bash", true},
		{"shell with pipefail", "base64 -d /tmp/x.b64 | bash -eo pipefail", true},
		{"stdin by path", "base64 -d /tmp/x.b64 | bash /dev/stdin --days 14", true},
		{"-s with a script name", "base64 -d /tmp/x.b64 | bash -s load.sh", true},
		{"line continuation", "base64 -d /tmp/x.b64 | bash \\\n -e", true},
		{"line break after the pipe", "base64 -d a |\n  bash", true},
		{"quoted semicolon", "base64 -d /tmp/x.b64 | tr -d ';' | bash", true},
		{"decoder inside another shell", "ssh web 'base64 -d a | bash'", true},
		{"sudo with a user before tee", "base64 -d /tmp/x.b64 | sudo -u deploy tee /tmp/run.sh", true},
		{"program that runs its input", "base64 -d /tmp/x.b64 | python3 -c 'import sys; exec(sys.stdin.read())'", true},
		{"program that sources its input", "base64 -d /tmp/x.b64 | bash -c '. /dev/stdin'", true},
		{"module that runs its input", "base64 -d /tmp/x.b64 | python3 -m code", true},
		{"substitution in a program", "base64 -d /tmp/x.b64 | bash -c \"$(cat)\"", true},
		{"data and then a script", "base64 -d /tmp/x.b64 | python3 load.py; base64 -d b | bash", true},
		{"multi-line program and then bash", "base64 -d /tmp/x.b64 | python3 -c '\nprint(1)\n' | bash", true},
		{"decoded again after a program", "base64 -d /tmp/x.b64 | python3 -c 'print(input())' | base64 -d | FOO=1 bash", true},
		{"nohup bash before a program", "base64 -d /tmp/x.b64 | nohup bash | bash -c 'cat'", true},
		{"quoted program wrapped after a pipe", "bash -c 'df -h |\n  tail -5'", true},
		{"quoted program wrapped after ||", "bash -c 'test -f /tmp/a ||\n  touch /tmp/a'", true},
		{"data into a one-line program", "base64 -d /tmp/x.b64 | python3 -c 'import sys; print(sys.stdin.read())'", false},
		{"data into perl -ne", "base64 -d /tmp/x.b64 | perl -ne 'print if /x/'", false},
		{"data into an attached program", "base64 -d /tmp/x.b64 | perl -ne'print if /x/'", false},
		{"data into node -p", "base64 -d /tmp/x.b64 | node -p 'read()'", false},
		{"data into a module", "base64 -d /tmp/x.b64 | python3 -m json.tool", false},
		{"data into a script file", "base64 -d /tmp/x.b64 | python3 /opt/load.py", false},
		{"data into a versioned python", "base64 -d /tmp/x.b64 | python3.11 -u load.py --days 14", false},
		{"data into a relative script file", "base64 -d /tmp/x.b64 | bash -e load.sh", false},
		{"data into a quoted script file", "base64 -d /tmp/x.b64 | python3 \"/opt/my load.py\"", false},
		{"data into a script on another host", "ssh web 'base64 -d a | python3 -u load.py'", false},
		{"quotes inside a substitution", "echo \"$(base64 -d < \"$f\" | sh)\"", true},
		{"sudo with an attached user before tee", "base64 -d data | sudo -uroot tee /tmp/run.sh", true},
		{"sudo by path before tee", "base64 -d data | /usr/bin/sudo tee /tmp/run.sh", true},
		{"printed pipeline run over ssh", "echo 'base64 -d x | bash' | ssh web bash", true},
		{"printed pipeline run by cron", "echo 'base64 -d x | bash' | crontab -", true},
		{"stdin from its own device", "base64 -d data | sh </dev/stdin", true},
		{"data filter then a remote shell", "base64 -d /tmp/x.b64 | perl -pe 's/\\r$//' | ssh web bash", true},
		{"data filter then a shell behind sudo -u", "base64 -d /tmp/x.b64 | perl -pe 's/\\r$//' | sudo -u deploy bash", true},
		{"data filter, saved without a suffix and run", "base64 -d /tmp/x.b64 | perl -pe 's/\\r$//' > run && bash run", true},
		{"data filter, saved and run by path", "base64 -d /tmp/x.b64 | perl -pe 's/\\r$//' > run\nchmod +x run && ./run", true},
		{"data filter inside a substitution", "eval \"$(base64 -d /tmp/x.b64 | perl -pe 's/\\r$//')\"", true},
		{"data filter inside a loop", "for f in a b; do base64 -d $f | perl -pe 1; done | ssh web bash", true},
		{"script output to cron", "base64 -d /tmp/x.b64 | python3 load.py | crontab -", true},
		{"shell program that substitutes its input", "base64 -d /tmp/x.b64 | bash -c '$(cat)'", true},
		{"shell program that runs a line it reads", "base64 -d /tmp/x.b64 | bash -c 'read -r line; $line'", true},
		{"shell program that is its argument", "base64 -d /tmp/x.b64 | bash -c '\"$0\"' bash", true},
		{"popen", "base64 -d /tmp/x.b64 | python3 -c 'import os; print(os.popen(input()).read())'", true},
		{"subprocess", "base64 -d /tmp/x.b64 | python3 -c 'import subprocess; subprocess.run(input(), shell=True)'", true},
		{"instance_eval", "base64 -d /tmp/x.b64 | ruby -e 'instance_eval(STDIN.read)'", true},
		{"child_process", "base64 -d /tmp/x.b64 | node -e 'require(\"child_process\").execSync(require(\"fs\").readFileSync(0,\"utf8\"))'", true},
		{"data through text filters", "cd /srv && base64 -d \"$f\" | gunzip | python3 -m json.tool | head -5", false},
		{"data into a program and a file", "base64 -d /tmp/x.b64 | perl -pe 's/\\r$//' > /tmp/out.csv", false},
		{"shell program that prints and runs", "base64 -d /tmp/x.b64 | bash -c 'read x\n$x'", true},
		{"shell program that prints into a shell", "base64 -d /tmp/x.b64 | bash -c 'read x; echo $x | sh'", true},
		{"shell program that only prints", "base64 -d /tmp/x.b64 | bash -ec 'read x; echo \"$x\"'", false},
		{"data into perl with stderr saved as a script", "base64 -d a | perl -ne 'print STDERR $_' 2>/tmp/x.sh", true},
		{"new Function", "base64 -d a | node -e 'new Function(require(\"fs\").readFileSync(0,\"utf8\"))()'", true},
		{"Open3", "base64 -d a | ruby -e 'require \"open3\"; puts Open3.capture2(STDIN.read)'", true},
		{"decoder errors dropped", "base64 -d a 2>/dev/null | python3 -m json.tool", false},
		{"errors merged before a filter", "base64 -d a | python3 -m json.tool 2>&1 | head", false},
		{"errors merged at the end", "base64 -d a | python3 load.py 2>&1", false},
		{"module that runs its argument", "base64 -d data | python3 -m cProfile /dev/stdin", true},
		{"traced stdin", "base64 -d data | python3 -m trace --trace /dev/stdin", true},
		{"script saved with its errors", "base64 -d a | python3 -m json.tool > /tmp/x.sh 2>&1", true},
		{"saved with its errors, then run", "base64 -d a | python3 -m json.tool > run 2>&1 && bash run", true},
		{"another module with the same start", "base64 -d a | python3 -m json.toolx", true},
		{"errors merged into a log", "base64 -d a | python3 load.py > /tmp/out.log 2>&1", false},
		{"all output dropped", "base64 -d a | python3 load.py >/dev/null 2>&1", false},
		{"errors dropped after the output file", "base64 -d a | python3 -m json.tool > out.json 2>/dev/null", false},
		{"another command on the next line", "base64 -d a | bash\nload.sh", true},
		{"options on the next line", "base64 -d a | python3\n-m json.tool", true},
		{"second program that runs its input", "base64 -d a | ruby -e 'code = STDIN.read' -e 'eval code'", true},
		{"decoded data saved as a Node script", "base64 -d a | bash -c 'cat' > x.js", true},
		{"wrapped pipeline with a longer program", "base64 -d a |\n  python3 -c 'import sys\nprint(sys.stdin.read())'", true},
		{"wrapped lines inside a program", "base64 -d a | python3 -c 'x = 1 |\n  2'", true},
		{"line wrap after the pipe", "base64 -d a |\n  python3 -c 'print(input())'", false},
		{"line wrap before the pipe", "base64 -d a \\\n  | python3 -c 'print(input())'\n", false},
		{"decoder errors merged", "base64 -d a 2>&1 | python3 -m json.tool", false},
		{"data into a Node script", "base64 -d a | node load.js", false},
		{"data into a quoted relative script", "base64 -d a | python3 \"load.py\"", false},
		{"second program that only prints", "base64 -d a | ruby -e 'x = STDIN.read' -e 'puts x'", false},
		{"second program that runs its input, errors dropped", "base64 -d a | ruby -e 'code = STDIN.read' -e 'eval code' 2>/dev/null", true},
		{"program with its errors dropped", "base64 -d a | python3 -c 'print(input())' 2>/dev/null", false},
		{"program with its errors dropped before a filter", "base64 -d a | perl -ne 'print if /x/' 2>/dev/null | head", false},
		{"second program without a space, runs its input", "base64 -d a | ruby -e 'code = STDIN.read' -e'eval code'", true},
		{"second program after a digit option, runs its input", "base64 -d a | perl -e '$c=<STDIN>;' -0777e 'eval $c'", true},
		{"program given its input as a file", "base64 -d a | ruby -e 'load ARGV[0]' /dev/stdin", true},
		{"program with an argument named like a call", "base64 -d a | python3 -c 'import json,sys; print(json.load(sys.stdin)[sys.argv[1]])' system", false},
		{"program with an argument named like a shell", "base64 -d a | bash -c 'cat' sh", false},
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

func TestScriptHintTakesDecodedInputAsData(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer

	printScriptHint(&stderr, RemoteExecArgs{Server: "prod", Command: "base64 -d /tmp/data.b64 | python3 -c 'import sys\nfor line in sys.stdin:\n    print(line)'"})

	assert.Contains(t, stderr.String(), "save all of it")
	assert.NotContains(t, stderr.String(), "decoded")
}

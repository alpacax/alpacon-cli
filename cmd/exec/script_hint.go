package exec

import (
	"fmt"
	"io"
	"regexp"
	"strings"
)

const scriptInterpreters = `(?:(?:ba|z|da|k)?sh|python[0-9.]*|perl|ruby|node)`

var (
	// A heredoc, an interpreter's -c or -e program, a decoded payload that is run or saved as a
	// script, or a #! line.
	heredocPattern       = regexp.MustCompile(`(?:^|[^<])<<-?\s*\\?['"]?[A-Za-z_]\w*['"]?[^\n]*\n`)
	inlineProgramPattern = regexp.MustCompile(`(?:^|[\s;&|(/'"])` + scriptInterpreters + `\s+(?:-\w+\s+)*-\w*[ce]\s`)
	decodedScriptPattern = regexp.MustCompile(`base64\s+(?:-d|-D|--decode)\b[^\n]*?(?:\|\s*(?:sudo\s+)?(?:/\S*/)?` + scriptInterpreters + `\b|(?:>|\btee\s)\s*\S+\.(?:sh|bash|py|pl|rb)\b)`)
	shebangPattern       = regexp.MustCompile(`#!\s*/\S`)

	// An absolute script path, given to an interpreter or run directly.
	scriptPathPattern = regexp.MustCompile(`(?:(?:^|[\s;&|(/'"])` + scriptInterpreters + `\s+(?:-\w+\s+)*|(?:^|[;&|(])\s*(?:sudo\s+)?)['"]?(/[^\s'";&|<>()$*?` + "`" + `]+\.(?:sh|bash|py|pl|rb))(?:$|[\s'";&|)])`)

	// A path after one of these names a file inside a container, which --from-server cannot read.
	containerPattern = regexp.MustCompile(`\b(?:docker|podman|nerdctl|kubectl|crictl)\b`)
)

// minInlineProgramNewlines keeps a one-line -c or -e program, which the reviewer reads as it is,
// from being called a script.
const minInlineProgramNewlines = 2

// carriesScriptBody reports whether a command line holds the text of a script.
func carriesScriptBody(command string) bool {
	return shebangPattern.MatchString(command) ||
		heredocPattern.MatchString(command) ||
		decodedScriptPattern.MatchString(command) ||
		(strings.Count(command, "\n") >= minInlineProgramNewlines && inlineProgramPattern.MatchString(command))
}

// serverScriptPath returns the absolute path of the script on the server that a command line runs,
// or "" when it runs none or the path belongs to a container.
func serverScriptPath(command string) string {
	match := scriptPathPattern.FindStringSubmatch(command)
	if match == nil || containerPattern.MatchString(command) {
		return ""
	}
	return match[1]
}

// printScriptHint points a finished command line that carried or ran a script at the verified file
// lane. A held or refused one is answered by the server's own suggestion, but a command approved
// without a hold gets none, so its caller would send the next script the same way. A run with
// --env gets no hint, since the file lane takes no environment.
func printScriptHint(stderr io.Writer, parsed RemoteExecArgs) {
	if parsed.File != nil || len(parsed.Env) > 0 {
		return
	}
	var command, lead string
	if carriesScriptBody(parsed.Command) {
		lead = "this command line carried a script. Next time, save the script to a local file and run it in one step:"
		command = uploadScriptAction(runAsFlags(parsed), parsed.Server).Command
	} else if path := serverScriptPath(parsed.Command); path != "" && !hasControlChar(path) {
		lead = "this command line ran a script by its path. Next time, run it as a verified file:"
		command = strings.Join(append([]string{string(ExecInvocation)}, runAsFlags(parsed)...), " ") +
			" --file " + argvQuote(path) + " --from-server " + argvQuote(displayServer(parsed.Server))
	} else {
		return
	}
	_, _ = fmt.Fprintf(stderr, "Hint: %s\n  %s\n"+
		"Put the script's arguments after --, and %s. The reviewer can then read the script, and an approver can let an unchanged script run again without review. The work session needs the command and webftp scopes.\n",
		lead, command, interpreterNote)
}

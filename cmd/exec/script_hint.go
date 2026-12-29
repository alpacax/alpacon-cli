package exec

import (
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/client"
)

const scriptInterpreters = `(?:(?:ba|z|da|k)?sh|python[0-9.]*|perl|ruby|node)`

var (
	// A heredoc, an interpreter's -c or -e program, or a #! line.
	heredocPattern       = regexp.MustCompile(`(?:^|[^<])<<-?\s*\\?['"]?[A-Za-z_]\w*['"]?[^\n]*\n`)
	inlineProgramPattern = regexp.MustCompile(`(?:^|[\s;&|(/'"])` + scriptInterpreters + `\s+(?:-\w+\s+)*-\w*[ce]\s`)
	shebangPattern       = regexp.MustCompile(`#!\s*/\S`)

	// A decoded payload is a script when the first interpreter in its pipeline reads its program from
	// stdin, or when the decoder, or a command that passes the bytes on, saves it to a script file.
	decodePattern          = regexp.MustCompile(`base64\s+(?:-d|-D|--decode)\b`)
	pipeLineBreakPattern   = regexp.MustCompile(`\|[ \t]*\n\s*`)
	pipelineEndPattern     = regexp.MustCompile(`[\n;]|&&|\|\|`)
	pipedProgramPattern    = regexp.MustCompile(`\|\s*(?:sudo\s+)?(?:/[^\s|]*/)?(` + scriptInterpreters + `)\b`)
	savedAsScriptPattern   = regexp.MustCompile(`^[^|]*(?:\|\s*(?:sudo\s+)?(?:/[^\s|]*/)?(?:cat|tee|gunzip|gzip|zcat|xz)\b[^|]*)*(?:>|\|\s*(?:sudo\s+)?(?:/[^\s|]*/)?tee\s[^|]*?)\s*[^\s|]+\.(?:sh|bash|py|pl|rb)\b`)
	programOnStdinPatterns = map[string]*regexp.Regexp{
		"sh":     programOnStdin("oO", "c", `|\s+-\w*s\w*(?:[\s'"`+"`"+`)]|$)`), // with -s, any other word is an argument
		"python": programOnStdin("WX", "cm", ""),
		"perl":   programOnStdin("IMm", "eE", ""),
		"ruby":   programOnStdin("CEIr", "e", ""),
		"node":   programOnStdin("Cr", "ep", `|\s+-p(?:['"`+"`"+`](?:[)|&]|$)|\s+\d?>|\s*(?:$|[|&)]))`), // -p alone prints what stdin evaluates to
	}

	// A shell's -n or -o noexec, which reads a script without running it.
	syntaxCheckPattern  = regexp.MustCompile(`(?:^|[\s;&|(/'"])(?:ba|z|da|k)?sh\s+(?:-\w*o\s+\w+\s+|-\w+\s+)*(?:-\w*n\w*(?:\s|$)|-\w*o\s+noexec\b)`)
	heredocStartPattern = regexp.MustCompile(`(?:^|[^<])<<-?[ \t]*\\?['"]?([A-Za-z_][\w.-]*)`)
	shellHeredocPattern = regexp.MustCompile(`(?:^|[\s;&|(/])(?:ba|z|da|k)?sh\b[^|;&<]*<<`)

	commandBreakPattern = regexp.MustCompile("[\n;&|(`]+")
	scriptNamePattern   = regexp.MustCompile(`\.(?:sh|bash|py|pl|rb)$`)

	interpreterNamePattern = regexp.MustCompile(`^` + scriptInterpreters + `$`)
)

// carriesScriptBody reports whether a command line holds the text of a script. A one-line -c or -e
// program is not one: the reviewer reads it as it is.
func carriesScriptBody(command string) bool {
	return shebangPattern.MatchString(command) ||
		heredocPattern.MatchString(command) ||
		decodesAScript(command) ||
		// A line break after a pipe only wraps the line.
		(strings.Contains(pipeLineBreakPattern.ReplaceAllString(command, "| "), "\n") && inlineProgramPattern.MatchString(command))
}

// decodesAScript reports whether a command decodes a payload and runs it or saves it as a script.
func decodesAScript(command string) bool {
	command = pipeLineBreakPattern.ReplaceAllString(command, "| ")
	for {
		decode := decodePattern.FindStringIndex(command)
		if decode == nil {
			return false
		}
		command = command[decode[1]:]
		pipeline := command
		if end := pipelineEndPattern.FindStringIndex(command); end != nil {
			pipeline, command = command[:end[0]], command[end[1]:]
		} else {
			command = ""
		}
		if savedAsScriptPattern.MatchString(pipeline) || pipesAScript(pipeline) {
			return true
		}
	}
}

// pipesAScript reports whether the first interpreter in a pipeline reads its program from stdin. An
// interpreter after it gets that program's output, not the decoded payload.
func pipesAScript(pipeline string) bool {
	program := pipedProgramPattern.FindStringSubmatchIndex(pipeline)
	if program == nil {
		return false
	}
	name, after := pipeline[program[2]:program[3]], pipeline[program[1]:]
	if strings.HasSuffix(name, "sh") {
		name = "sh"
	}
	return programOnStdinPatterns[strings.TrimRight(name, "0123456789.")].MatchString(after)
}

// programOnStdin matches what follows an interpreter that reads its program from stdin: nothing but
// options, or a name for stdin. Any other word is an inline program, a module or a script file, and
// the decoded bytes are its input. takesValue lists the interpreter's option letters that take a
// value, and takesProgram those that take the program or a module.
func programOnStdin(takesValue, takesProgram, orElse string) *regexp.Regexp {
	const (
		value = "[^\\s\\-'\"`|;&<>()][^\\s'\"`|;&<>()]*"
		end   = "(?:[\\s'\"`)|&]|$)"
	)
	flag := `[^\W` + takesValue + takesProgram + `]`
	options := `(?:\s+[-+](?:` + flag + `+|` + flag + `*[` + takesValue + `]\s*` + value + `)` +
		`|\s+--(?:rcfile|init-file|check-hash-based-pycs|encoding|disable|require|import|conditions|input-type)\s+` + value +
		`|\s+--[\w-]*(?:=` + value + `)?)*`
	// A quote right after the interpreter or its options closes an outer command, as in ssh web '...'.
	return regexp.MustCompile("^(?:['\"`]|" + options + "(?:\\s*(?:$|[|&)])|\\s+\\d?>|\\s+(?:-|/dev/stdin|/dev/fd/0)" + end + "|['\"`]" + end + orElse + "))")
}

// onlyChecksSyntax reports whether a command line checks a script instead of running it. A check
// inside a heredoc counts only when a shell runs that body, and a comment there never does.
// A body that also runs a script file does more than check.
func onlyChecksSyntax(command string) bool {
	var kept, body []string
	delimiter, runs := "", false
	for line := range strings.SplitSeq(command, "\n") {
		if delimiter != "" {
			if strings.TrimSpace(line) == delimiter {
				delimiter = ""
			} else if runs && !strings.HasPrefix(strings.TrimSpace(line), "#") {
				body = append(body, line)
			}
			continue
		}
		kept = append(kept, line)
		if start := heredocStartPattern.FindStringSubmatch(line); start != nil {
			delimiter, runs = start[1], shellHeredocPattern.MatchString(line)
		}
	}
	if syntaxCheckPattern.MatchString(strings.Join(kept, "\n")) {
		return true
	}
	var checked []string
	var others [][]string
	for _, part := range commandBreakPattern.Split(strings.Join(body, "\n"), -1) {
		check := syntaxCheckPattern.FindStringIndex(part)
		if check == nil {
			others = append(others, bareWords(part))
			continue
		}
		file := "" // empty for a check that names none
		if words := bareWords(part[check[1]:]); len(words) > 0 {
			file = words[0]
		}
		checked = append(checked, file)
	}
	return len(checked) > 0 && !slices.ContainsFunc(others, func(words []string) bool {
		return runsScriptFile(words, checked)
	})
}

// bareWords splits one command into words without the quotes, braces and "<" around them.
func bareWords(command string) []string {
	var words []string
	for word := range strings.FieldsSeq(command) {
		if word = strings.Trim(word, "\"'(){}<"); word != "" {
			words = append(words, word)
		}
	}
	return words
}

// runsScriptFile reports whether one command runs a script: a file given to an interpreter, or a
// path in command position that was checked or is named like a script. Any other path there, such as
// /usr/bin/base64, is an ordinary program.
func runsScriptFile(words, checked []string) bool {
	isScript := func(word string) bool {
		return slices.Contains(checked, word) || scriptNamePattern.MatchString(word)
	}
	for i, word := range words {
		if !interpreterNamePattern.MatchString(path.Base(word)) {
			continue
		}
		for _, arg := range words[i+1:] {
			if isScript(arg) || strings.ContainsAny(arg[:1], "/.~$") {
				return true
			}
			if !strings.HasPrefix(arg, "-") && arg != "pipefail" {
				break
			}
		}
	}
	for i, word := range words {
		switch {
		case slices.Contains([]string{"sudo", "then", "do", "else", "exec", "time", "nohup", "env"}, word),
			strings.HasPrefix(word, "-"), strings.Contains(word, "="):
			continue
		case word == ".", word == "source":
			return i+1 < len(words)
		}
		return isScript(word)
	}
	return false
}

// shellSpecial holds the characters that make a command line more than plain words.
const shellSpecial = "'\"\\`$&|;<>()[]{}*?~#!\n\r"

// scriptRun reads a command line that is exactly an interpreter, an absolute script path and plain
// arguments, the only form --file runs the same way. Anything else, such as sudo, an interpreter
// option, a second command or a quoted word, returns nil.
func scriptRun(command string) *event.FileExecutionSuggestion {
	if strings.ContainsAny(command, shellSpecial) || strings.ContainsFunc(command, unprintable) {
		return nil
	}
	words := strings.Fields(command)
	if len(words) < 2 || !strings.HasPrefix(words[1], "/") || !interpreterNamePattern.MatchString(path.Base(words[0])) {
		return nil
	}
	run := &event.FileExecutionSuggestion{Path: words[1], Args: words[2:]}
	switch {
	case strings.HasPrefix(words[0], "/"):
		run.Interpreter = words[0]
	case strings.Contains(words[0], "/"):
		return nil
	default:
		run.InterpreterName = words[0]
	}
	return run
}

// unprintable reports whether r is a control or format character, or a space other than an ASCII
// space or tab: strings.Fields splits on such a space and a shell does not.
func unprintable(r rune) bool {
	return r != '\t' && !unicode.IsPrint(r)
}

// scriptRanToEnd reports whether a finished command ran and no block on the AI agent came with it
// or after it. A status without an exit, such as stuck or cancelled, does not say the script ran.
func scriptRanToEnd(ac *client.AlpaconClient, result error) bool {
	_, statusOnly := errors.AsType[*event.CommandStatusError](result)
	return !statusOnly && !reportsAgentBlock(result) && ac.AgentBlock() == nil
}

// printScriptHint points a finished command line that carried or ran a script at the verified file
// lane. A held or refused one is answered by the server's own suggestion, but a command approved
// without a hold gets none, so its caller would send the next script the same way. A run with
// --env gets no hint, since the file lane takes no environment, and neither does a line read as
// only a syntax check, since --file always runs the script.
func printScriptHint(stderr io.Writer, parsed RemoteExecArgs) {
	if parsed.File != nil || len(parsed.Env) > 0 || onlyChecksSyntax(parsed.Command) {
		return
	}
	var hint string
	if carriesScriptBody(parsed.Command) {
		save := "save all of it to a local script, any sudo, ssh or container command included,"
		if decodesAScript(parsed.Command) {
			save = "save the script itself, decoded, to a local file (with any sudo, ssh or container command it runs under)"
		}
		hint = "this command line carried a script. Next time you want to run one, " + save + " and run that in one step:\n  " +
			uploadScriptAction(runAsFlags(parsed), parsed.Server).Command +
			"\nThis command runs the script, so do not use it only to save or check one. Put the script's arguments after --, and " + interpreterNote + "."
	} else {
		run := scriptRun(parsed.Command)
		if run == nil {
			return
		}
		hasArgs := len(run.Args) > 0
		run.Args = nil
		action, ok := fileSuggestionAction(parsed, run)
		if !ok {
			return
		}
		hint = "this command line ran a script by its path. Next time, run it as a verified file:\n  " + action.Command
		if run.InterpreterName != "" {
			hint += fmt.Sprintf("\nReplace <absolute-path-of-%[1]s> with the path 'command -v %[1]s' prints on the server.", run.InterpreterName)
		}
		if hasArgs {
			hint += "\nPut the script's arguments after --."
		}
	}
	_, _ = fmt.Fprintf(stderr, "Hint: %s\n"+
		"The reviewer can then read the script, and an approver can let an unchanged script run again without review. The work session needs the command and webftp scopes.\n"+
		"If --file is refused with file_exec_unsupported_agent or file_exec_assessor_disabled, this server cannot run verified files: keep using the ordinary command line there and ignore this hint.\n",
		hint)
}

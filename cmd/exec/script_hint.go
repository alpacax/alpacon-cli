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
	// A heredoc, an interpreter's -c or -e program, a decoded payload that is run or saved as a
	// script, or a #! line.
	heredocPattern       = regexp.MustCompile(`(?:^|[^<])<<-?\s*\\?['"]?[A-Za-z_]\w*['"]?[^\n]*\n`)
	inlineProgramPattern = regexp.MustCompile(`(?:^|[\s;&|(/'"])` + scriptInterpreters + `\s+(?:-\w+\s+)*-\w*[ce]\s`)
	decodePattern        = regexp.MustCompile(`base64\s+(?:-d|-D|--decode)\b`)
	// Where decoded output may become a script: an interpreter or a script file.
	scriptSinkPattern = regexp.MustCompile(`\|\s*(?:sudo\s+)?(?:/\S*/)?(` + scriptInterpreters + `)\b|(?:>|\btee\s)\s*\S+\.(?:sh|bash|py|pl|rb)\b`)
	// A later decoder in the same pipeline may turn data into a script again.
	decodesAgainPattern = regexp.MustCompile(`^[^;&\n]{0,500}\|\s*base64\s+(?:-d|-D|--decode)\b`)
	// An interpreter behind another word, as in nohup bash.
	runsBeforePattern = regexp.MustCompile(`[\s/]` + scriptInterpreters + `\b`)
	// What lets an inline program run the text it reads.
	mayRunStdinPattern   = regexp.MustCompile("\\b(?:exec|eval|compile|source|system|xargs|base64|" + scriptInterpreters + ")\\b|/dev/|/proc/|`|(?:^|[\\s;&|'\"])\\.\\s")
	pipeLineBreakPattern = regexp.MustCompile(`\|[ \t]*\n\s*`)
	shebangPattern       = regexp.MustCompile(`#!\s*/\S`)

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
		(strings.Contains(command, "\n") && inlineProgramPattern.MatchString(command))
}

// stdinIsData matches arguments that show an interpreter's stdin is its input: options without a
// value, then a quoted program, a module or a script file.
func stdinIsData(flags, program, module string) *regexp.Regexp {
	const word = "[^\\s'\"`$|;&<>()\\\\]"
	return regexp.MustCompile(`^(?:\s+-[` + flags + `]+)*\s+(?:` + program + "\\s*(?P<program>'[^']*'|\"[^\"$`\\\\]*\")" +
		`|` + module + `(?P<script>['"]?/` + word + `+|[\w.]` + word + `*\.(?:sh|bash|py|pl|rb)))` +
		`['"]?(?:[\s|;&<>)]|$)`)
}

var stdinIsDataPatterns = map[string]*regexp.Regexp{
	"sh":     stdinIsData("eluvx", "-[eluvx]*c", ""),
	"python": stdinIsData("BEIOPSqsuv", "-[BEIOPSqsuv]*c", `-m\s*(?P<module>\w[\w.]*)|`),
	"perl":   stdinIsData("Ttw", "-[Tlanptw]*[eE]", ""),
	"ruby":   stdinIsData("w", "-[lanpw]*e", ""),
	"node":   stdinIsData("i", "(?:-p?e|-p|--eval|--print)", ""),
}

// dataEnd returns where the arguments end that show an interpreter's stdin is surely data, or -1
// when it may run what it reads.
func dataEnd(interpreter, rest string) int {
	family := strings.TrimRight(interpreter, "0123456789.")
	if strings.HasSuffix(family, "sh") {
		family = "sh"
	}
	pattern := stdinIsDataPatterns[family]
	match := pattern.FindStringSubmatchIndex(rest)
	if match == nil {
		return -1
	}
	found := func(name string) string {
		if i := pattern.SubexpIndex(name); i >= 0 && match[2*i] >= 0 {
			return rest[match[2*i]:match[2*i+1]]
		}
		return ""
	}
	script, end := strings.TrimLeft(found("script"), `'"`), match[1]-1
	if mayRunStdinPattern.MatchString(found("program")) ||
		strings.HasPrefix(script, "/dev/") || strings.HasPrefix(script, "/proc/") ||
		slices.Contains([]string{"code", "pdb", "asyncio", "IPython"}, found("module")) ||
		decodesAgainPattern.MatchString(rest[end:]) {
		return -1
	}
	return end
}

// lineEnd returns the index of the line break that ends the line at a position.
func lineEnd(command string, at int) int {
	if length := strings.IndexByte(command[at:], '\n'); length >= 0 {
		return at + length
	}
	return len(command)
}

// decodesAScript reports whether a line decodes a payload and may run it or save it as a script.
// The rest of the line is not parsed, so only an interpreter whose stdin is surely data is left out.
func decodesAScript(command string) bool {
	command = pipeLineBreakPattern.ReplaceAllString(strings.ReplaceAll(command, "\\\n", " "), "| ")
	for at := 0; ; {
		decode := decodePattern.FindStringIndex(command[at:])
		if decode == nil {
			return false
		}
		at += decode[1]
		end := lineEnd(command, at)
		for {
			sink := scriptSinkPattern.FindStringSubmatchIndex(command[at:end])
			if sink == nil {
				break
			}
			if sink[2] < 0 || runsBeforePattern.MatchString(command[at:at+sink[0]]) {
				return true
			}
			interpreter := command[at+sink[2] : at+sink[3]]
			at += sink[1]
			length := dataEnd(interpreter, command[at:])
			if length < 0 {
				return true
			}
			// A quoted program may hold line breaks.
			at += length
			end = lineEnd(command, at)
		}
		at = end
	}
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

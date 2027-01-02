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
	decodedScriptPattern = regexp.MustCompile(decodePattern.String() + `[^\n]*?(?:\|\s*(?:sudo\s+)?(?:/\S*/)?` + scriptInterpreters + `\b|(?:>|\btee\s)\s*\S+` + scriptSuffixes + `\b)`)
	pipeLineBreakPattern = regexp.MustCompile(`\|[ \t]*\n\s*`)
	// A quoted string or an escape, which stays as it is, or a line break between two steps.
	quotedOrLineBreakPattern = regexp.MustCompile(`(?s)'[^']*'|"(?:[^"\\]|\\.)*"|\\.|\|[ \t]*\n\s*`)
	shebangPattern           = regexp.MustCompile(`#!\s*/\S`)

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
		(inlineProgramPattern.MatchString(command) && spansLines(command))
}

// spansLines reports whether a command has more than one line. In a pipeline that only handles
// data, a line break between two steps does not count.
func spansLines(command string) bool {
	joined := quotedOrLineBreakPattern.ReplaceAllStringFunc(command, func(match string) string {
		switch {
		case match == "\\\n":
			return " "
		case match[0] == '|':
			return "| "
		}
		return match
	})
	if onlyHandlesData(joined) {
		command = strings.TrimSpace(joined)
	}
	return strings.Contains(command, "\n")
}

const (
	scriptSuffixes = `\.(?:sh|bash|py|pl|rb)`
	// Node files count only in a pipeline that handles data.
	stageSuffixes = `(?:` + scriptSuffixes + `|\.[cm]?[jt]s)`
	quotedProgram = "'[^']*'|\"[^\"$`\\\\]*\""
	shellStep     = "(?:cat|cut|echo|grep|head|printf|read|sort|tail|tr|uniq|wc)(?:[ \\t][^'`;|&<>()\\n]*)?"
	// A shell program that only reads and prints. Any other command may run its input.
	printingProgram = `'\s*` + shellStep + `(?:[;|&\n]+\s*` + shellStep + `)*[;\s]*'`
	pipelineArgs    = "(?:2>&1|2>\\s*/dev/null|[^|;&<>()`\\n])*"
)

// These patterns read a pipeline that only handles decoded data. What they do not match keeps the hint.
var (
	// Before the decoder: a group or a substitution, whose output may go to a shell.
	groupPattern       = regexp.MustCompile("[(){`]|\\b(?:do|then|else|exec)\\b")
	decoderArgsPattern = regexp.MustCompile("^(?:2>&1|2>\\s*/dev/null|[^|;&<>()`\\n]|<{1,3})*")
	textFilterPattern  = regexp.MustCompile(`^\|\s*(?:cat|column|cut|grep|gunzip|head|jq|sort|tail|tr|uniq|wc|zcat)\b` + pipelineArgs)
	pipelineArgsRegexp = regexp.MustCompile(`^(?:['" \t]` + pipelineArgs + `)?`)
	pipelineEndPattern = regexp.MustCompile("^(?:>{1,2}[ \\t]*([^\\s|;&<>()`]+)(?:[ \\t]+2>&1|[ \\t]+2>\\s*/dev/null)?)?['\"\\s]*$")
	scriptFilePattern  = regexp.MustCompile(stageSuffixes + `\b`)
	// What lets an inline program run the text it reads.
	runsInputPattern = regexp.MustCompile("exec|eval|compile|system|spawn|popen|subprocess|child_process|runIn|\\bFunction\\b|Open3|base64|%x|\\b" + scriptInterpreters + "\\b|/dev/|/proc/|`")
	// What makes the arguments after an inline program matter: another program or a device file.
	nextProgramPattern = regexp.MustCompile(`(?:^|[ \t])(?:-[A-Za-z0-9]*[eEp]|--eval|--print)(?:['" \t=]|$)`)
	deviceFilePattern  = regexp.MustCompile(`/dev/|/proc/`)
	devNullPattern     = regexp.MustCompile(`2>\s*/dev/null`)
	dataStagePatterns  = []*regexp.Regexp{
		dataStage(`(?:ba|z|da|k)?sh`, "eluvx", `-[eluvx]*c`, printingProgram),
		dataStage(`python[0-9.]*`, "BEIOPSqsuv", `-[BEIOPSqsuv]*c`, quotedProgram),
		dataStage(`perl`, "Ttw", `-[Tlanptw]*[eE]`, quotedProgram),
		dataStage(`ruby`, "w", `-[lanpw]*e`, quotedProgram),
		dataStage(`node`, "i", `-p?e|-p|--eval|--print`, quotedProgram),
	}
)

// dataStage matches an interpreter whose arguments show that its stdin is input: options without a
// value, then a quoted program, `-m json.tool` or a script file.
func dataStage(interpreter, flags, option, program string) *regexp.Regexp {
	const word = "[^\\s'\"`$|;&<>()\\\\]"
	source := `(?:` + option + `)[ \t]*(?P<program>` + program + `)|(?P<script>['"]?(?:/` + word + `+|[\w.]` + word + `*` + stageSuffixes + `))`
	if strings.HasPrefix(interpreter, "python") {
		source = `-m[ \t]*json\.tool|` + source
	}
	return regexp.MustCompile(`^\|\s*(?:sudo[ \t]+)?(?:/[^\s|]*/)?` + interpreter + `(?:[ \t]+-[` + flags + `]+)*[ \t]+(?:` + source + `)`)
}

// dataStageEnd returns where an interpreter that only reads the decoded data ends, or -1.
func dataStageEnd(rest string) int {
	for _, pattern := range dataStagePatterns {
		match := pattern.FindStringSubmatchIndex(rest)
		if match == nil {
			continue
		}
		found := func(name string) string {
			if i := pattern.SubexpIndex(name); i >= 0 && match[2*i] >= 0 {
				return rest[match[2*i]:match[2*i+1]]
			}
			return ""
		}
		script, end := strings.TrimLeft(found("script"), `'"`), match[1]
		arguments := pipelineArgsRegexp.FindString(rest[end:])
		if runsItsInput(found("program"), arguments) ||
			strings.HasPrefix(script, "/dev/") || strings.HasPrefix(script, "/proc/") ||
			end < len(rest) && !strings.ContainsRune("'\" \t\n|>", rune(rest[end])) {
			return -1
		}
		return end + len(arguments)
	}
	return -1
}

// runsItsInput reports whether an inline program may run the text it reads. Its other arguments are
// data, unless one is another program or a device file. Dropping errors runs nothing.
func runsItsInput(program, arguments string) bool {
	if program == "" {
		return false
	}
	arguments = devNullPattern.ReplaceAllString(arguments, "")
	return runsInputPattern.MatchString(program) ||
		deviceFilePattern.MatchString(arguments) ||
		nextProgramPattern.MatchString(arguments) && runsInputPattern.MatchString(arguments)
}

// onlyHandlesData reports whether a command is one pipeline that passes decoded data to an
// interpreter as its input and ends there. Anything else may still run the data.
func onlyHandlesData(command string) bool {
	decode := decodePattern.FindStringIndex(command)
	if decode == nil || groupPattern.MatchString(command[:decode[0]]) {
		return false
	}
	rest := command[decode[1]:]
	rest = rest[len(decoderArgsPattern.FindString(rest)):]
	interpreted := false
	for strings.HasPrefix(rest, "|") {
		length := len(textFilterPattern.FindString(rest))
		if length == 0 {
			if length = dataStageEnd(rest); length < 0 {
				return false
			}
			interpreted = true
		}
		rest = rest[length:]
	}
	end := pipelineEndPattern.FindStringSubmatch(rest)
	return interpreted && end != nil && !scriptFilePattern.MatchString(end[1])
}

// decodesAScript reports whether a command decodes a payload and may run it or save it as a script.
func decodesAScript(command string) bool {
	command = pipeLineBreakPattern.ReplaceAllString(strings.ReplaceAll(command, "\\\n", " "), "| ")
	return decodedScriptPattern.MatchString(command) && !onlyHandlesData(command)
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

package exec

import (
	"errors"
	"fmt"
	"io"
	"maps"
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

	decodePattern      = regexp.MustCompile(`base64\s+(?:-d|-D|--decode)\b`)
	interpreterPattern = regexp.MustCompile(`^(?:/\S*/)?(` + scriptInterpreters + `)$`)
	assignmentPattern  = regexp.MustCompile(`^[A-Za-z_]\w*=`)
	// Options of sudo or env that take the next word as their value.
	prefixOptionPattern = regexp.MustCompile(`^(?:-[A-Za-z]*[ugpCDhRrtTU]|--(?:user|group|prompt|chdir|unset))$`)
	scriptFilePattern   = regexp.MustCompile(`\.(?:sh|bash|py|pl|rb)$`)

	// A shell's -n or -o noexec, which reads a script without running it.
	syntaxCheckPattern  = regexp.MustCompile(`(?:^|[\s;&|(/'"])(?:ba|z|da|k)?sh\s+(?:-\w*o\s+\w+\s+|--?\w[\w-]*\s+)*(?:-\w*n\w*(?:[\s|;&<>()'"]|$)|-\w*o\s*noexec\b)`)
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
		(spansLines(command) && inlineProgramPattern.MatchString(command))
}

// maxDecoders keeps a line of nothing but decoders from taking long.
const maxDecoders = 20

// decodesAScript reports whether a command decodes a payload and runs it or saves it as a script.
func decodesAScript(command string) bool {
	decoders := map[int]bool{}
	for _, match := range decodePattern.FindAllStringIndex(command, -1) {
		decoders[match[0]] = true
	}
	if len(decoders) == 0 {
		return false
	}
	sources := decodedSources(command, decoders)
	starts := slices.Sorted(maps.Keys(sources))
	for _, start := range starts[:min(len(starts), maxDecoders)] {
		if !sources[start].read && runsDecodedScript(readPipeline(command, start, sources)) {
			return true
		}
	}
	return false
}

// quoteEnd returns the index of the quote that closes the one at a position, or -1.
func quoteEnd(text string, at int) int {
	for end := at + 1; end < len(text); end++ {
		switch {
		case text[end] == text[at]:
			return end
		case text[end] == '\\' && text[at] == '"':
			end++
		}
	}
	return -1
}

func isBlank(char byte) bool { return strings.IndexByte(" \t\r\n\v\f", char) >= 0 }

// startsComment reports whether the character at a position starts a comment outside quotes.
func startsComment(command string, at int) bool {
	return command[at] == '#' && (at == 0 || isBlank(command[at-1]))
}

// lineEnd returns the index of the line break that ends the line at a position.
func lineEnd(command string, at int) int {
	if length := strings.IndexByte(command[at:], '\n'); length >= 0 {
		return at + length
	}
	return len(command)
}

// spansLines reports whether a command has a line break that does more than wrap a pipe.
func spansLines(command string) bool {
	afterPipe := false
	for at := 0; at < len(command); at++ {
		if startsComment(command, at) {
			at = lineEnd(command, at)
			if at == len(command) {
				return false
			}
		}
		char := command[at]
		switch char {
		case '\n':
			if !afterPipe {
				return true
			}
		case '\'', '"':
			if end := quoteEnd(command, at); end > 0 {
				if strings.Contains(command[at:end], "\n") {
					return true
				}
				at = end
			}
		}
		if !isBlank(char) {
			// The second | of || ends the command instead.
			afterPipe = char == '|' && (at == 0 || command[at-1] != '|')
		}
	}
	return false
}

// commentEnd returns the index of the line break or closing quote that ends a comment.
func commentEnd(command string, at int, quotes string) int {
	if length := strings.IndexAny(command[at:], "\n"+quotes); length >= 0 {
		return at + length
	}
	return len(command)
}

// decodedSource is where a decoder runs: the quote open there, or 0, and the groups around it.
type decodedSource struct {
	outer  byte
	groups string
	read   bool // a pipeline that holds it has been read
}

// openQuote is a quote, with the command and the number of groups it opened in.
type openQuote struct {
	char         byte
	start, depth int
}

// takesText reports whether a command's quoted arguments are text, not a command to run.
func takesText(command string) bool {
	words := commandWords(strings.Fields(command))
	return len(words) > 0 && slices.Contains(
		[]string{"echo", "printf", "grep", "egrep", "fgrep", "rg", "sed", "git", "gh", "logger"},
		words[0][strings.LastIndexByte(words[0], '/')+1:],
	)
}

// decodedSources returns the places a shell runs a decoder from, without comments and quoted text.
// Text such as an echo argument counts as its command, which may pass it on.
func decodedSources(command string, decoders map[int]bool) map[int]*decodedSource {
	perLine := heredocPattern.MatchString(command) // an apostrophe in a heredoc's body opens nothing
	sources := map[int]*decodedSource{}
	var quotes []openQuote
	opened, groups := "", "" // the characters of quotes, and the groups open
	start := 0
	textCommand := -1 // the start of a command whose quoted arguments are only text
	inText := false
	resume := -1 // the number of groups around a $(...) inside quoted text
	for at := 0; at < len(command); at++ {
		char := command[at]
		next := byte(0)
		if at+1 < len(command) {
			next = command[at+1]
		}
		if decoders[at] {
			place, outer := at, opened
			if inText {
				place, outer = start, opened[:len(opened)-1]
			}
			if sources[place] == nil {
				source := &decodedSource{groups: groups[strings.LastIndexByte(groups, '$')+1:]}
				if outer != "" {
					source.outer = outer[0]
				}
				sources[place] = source
			}
		}
		if char == '\\' && (next != '\'' || !strings.HasPrefix(opened, "'")) {
			if at == start && next == '\n' {
				start = at + 2
			}
			at++
			continue
		}
		if char == '\n' && perLine {
			quotes, opened, groups, inText, resume, start = nil, "", "", false, -1, at+1
			continue
		}
		if i := strings.IndexByte(opened, char); i >= 0 {
			start, groups = quotes[i].start, groups[:min(len(groups), quotes[i].depth)]
			quotes, opened, inText, resume = quotes[:i], opened[:i], false, -1
			continue
		}
		switch {
		case inText:
			if substitutes := char == '$' && next == '('; opened[len(opened)-1] == '"' && (char == '`' || substitutes) {
				inText, resume = false, len(groups)
				groups += "$"
				if substitutes {
					at++
				}
				start = at + 1
			}
		case char == '\'' || char == '"':
			quotes = append(quotes, openQuote{char, start, len(groups)})
			opened += string([]byte{char})
			if textCommand != start && takesText(command[start:at]) {
				textCommand = start
			}
			inText = textCommand == start
			if !inText {
				start = at + 1
			}
		case char == '#' && (at == start || isBlank(command[at-1])):
			at = commentEnd(command, at, opened) - 1
		case char == '(':
			groups += "("
			start = at + 1
		case next == '(' && (char == '$' || char == '<' || char == '>'):
			groups += "$"
			at++
			start = at + 1
		case char == ')':
			depth := 0
			if len(quotes) > 0 {
				depth = quotes[len(quotes)-1].depth
			}
			groups = groups[:min(len(groups), max(depth, strings.LastIndexAny(groups, "($")))]
			start = at + 1
			if len(groups) == resume {
				inText, resume, start = true, -1, quotes[len(quotes)-1].start
			}
		case char == '{' && at == start && isBlank(next):
			groups += "{"
			start = at + 1
		case char == '}' && at == start && strings.HasSuffix(groups, "{"):
			groups = groups[:len(groups)-1]
			start = at + 1
		case strings.IndexByte(";&|\n`", char) >= 0 || (at == start && isBlank(char)):
			start = at + 1
		}
	}
	return sources
}

// pipelineStage is one command of a pipeline, as a shell reads it.
type pipelineStage struct {
	words          []string
	decodes        bool
	savesScript    bool
	stdinReplaced  bool
	stdoutReplaced bool
}

func (s *pipelineStage) empty() bool {
	return len(s.words) == 0 && !s.decodes && !s.savesScript && !s.stdinReplaced && !s.stdoutReplaced
}

// pipelineReader reads the words of a pipeline's stages.
type pipelineReader struct {
	stages []*pipelineStage
	word   strings.Builder
	inWord bool
	// target is what a redirection makes of the next word: '>' for stdout's file, '-' for another
	// target, or 0 for an argument.
	target byte
	// closed is set once the outer command's quote closes. What follows are its words.
	closed bool
}

func (r *pipelineReader) stage() *pipelineStage { return r.stages[len(r.stages)-1] }

func (r *pipelineReader) add(text string) {
	r.word.WriteString(text)
	r.inWord = true
}

func (r *pipelineReader) endWord() {
	if !r.inWord {
		return
	}
	word := r.word.String()
	switch {
	case r.target == 0 && !r.closed:
		r.stage().words = append(r.stage().words, word)
	case r.target == '>' && scriptFilePattern.MatchString(word):
		r.stage().savesScript = true
	}
	r.word.Reset()
	r.inWord, r.target = false, 0
}

// redirect reads the redirection at a position and returns its operator's last index.
func (r *pipelineReader) redirect(command string, at int) int {
	descriptor := r.word.String()
	if r.target == 0 && descriptor != "" && strings.Trim(descriptor, "0123456789") == "" {
		r.word.Reset()
		r.inWord = false
	} else {
		descriptor = ""
		r.endWord()
	}
	char := command[at]
	if char == '<' && (descriptor == "" || descriptor == "0") && !r.closed {
		r.stage().stdinReplaced = true
	}
	r.target = '-'
	if char != '<' && (descriptor == "" || descriptor == "1") {
		r.target = '>'
		r.stage().stdoutReplaced = true
	}
	for at+1 < len(command) && (command[at+1] == '<' || command[at+1] == '>') {
		at++
	}
	if at+1 < len(command) && (command[at+1] == '&' || command[at+1] == '|') {
		at++
	}
	return at
}

// groupReader looks for the end of the quote or group that a finished pipeline is in.
type groupReader struct {
	outer  byte
	groups string
	inner  string // the groups opened since the pipeline ended
}

func (g *groupReader) open() bool { return g.outer != 0 || g.groups != "" }

// closeGroup takes a closing ) or } off the groups around the pipeline.
func (g *groupReader) closeGroup(opening string) bool {
	rest, closes := strings.CutSuffix(g.groups, opening)
	g.groups = rest
	return closes
}

// next reads the character at a position. It returns the last index read and whether the quote or
// group closed there.
func (g *groupReader) next(command string, at int) (int, bool) {
	char := command[at]
	wordStart := strings.IndexByte(" \t\n;&|()", command[at-1]) >= 0
	switch {
	case char == '\\':
		at++
	case char == '\'' || char == '"':
		if char == g.outer {
			g.outer = 0
			return at, true
		}
		end := quoteEnd(command, at)
		return max(at, end), end < 0
	case char == '#' && wordStart:
		quote := ""
		if g.outer != 0 {
			quote = string([]byte{g.outer})
		}
		at = commentEnd(command, at, quote) - 1
	case char == '(' || (char == '{' && wordStart):
		g.inner += command[at : at+1]
	case char == ')' || (char == '}' && wordStart):
		opening := map[byte]string{')': "(", '}': "{"}[char]
		if g.inner == "" {
			return at, g.closeGroup(opening)
		}
		g.inner = strings.TrimSuffix(g.inner, opening)
	}
	return at, false
}

// readPipeline returns the stages of the pipeline from a decoder on, and marks the sources in it.
// Where an open quote, as in ssh web '...', or a group closes, the output goes on to what follows it.
func readPipeline(command string, start int, sources map[int]*decodedSource) []*pipelineStage {
	group := &groupReader{outer: sources[start].outer, groups: sources[start].groups}
	ended := false // the pipeline has, and its group has not
	r := &pipelineReader{stages: []*pipelineStage{{}}}
	defer r.endWord()
	for at := start; at < len(command); at++ {
		if ended {
			var closed bool
			if at, closed = group.next(command, at); closed {
				ended, r.closed = false, true
			}
			continue
		}
		if source := sources[at]; source != nil {
			r.stage().decodes = true
			source.read = true
		}
		char := command[at]
		next := byte(0)
		if at+1 < len(command) {
			next = command[at+1]
		}
		switch {
		case char == '\\':
			if next == '\n' {
				r.endWord()
			} else if next != 0 {
				r.add(string([]byte{next}))
			}
			at++
		case char == '\'' || char == '"':
			end := -1
			if char != group.outer {
				end = quoteEnd(command, at)
			}
			if end < 0 {
				r.endWord()
				r.closed = true
				if char == group.outer {
					group.outer = 0
				}
			} else {
				r.add(command[at+1 : end])
				at = end
			}
		case (char == '<' || char == '>') && next == '(':
			length := strings.IndexByte(command[at:], ')')
			if length < 0 {
				return r.stages
			}
			r.add(command[at : at+length+1])
			at += length
		case char == '<' || char == '>' || (char == '&' && next == '>'):
			at = r.redirect(command, at)
		case char == '|':
			r.endWord()
			if next == '|' {
				if !group.open() {
					return r.stages
				}
				ended = true
				continue
			}
			if next == '&' {
				at++
			}
			r.stages = append(r.stages, &pipelineStage{})
			r.closed = false
		case char == '(' && (r.target != 0 || (at > 0 && command[at-1] == '$')):
			length := strings.IndexByte(command[at:], ')')
			if length < 0 {
				return r.stages
			}
			r.add(command[at : at+length+1])
			at += length
		case char == ')' && strings.HasSuffix(group.groups, "("):
			r.endWord()
			group.closeGroup("(")
			r.closed = true
		case (char == ';' || char == '&') && group.open():
			r.endWord()
			ended = true
		case strings.IndexByte(";&()`", char) >= 0:
			return r.stages
		case char == '#' && !r.inWord:
			at = lineEnd(command, at) - 1
		case char == '\n':
			r.endWord()
			// A line break after a pipe only wraps the line.
			if len(r.stages) == 1 || !r.stage().empty() {
				if !group.open() {
					return r.stages
				}
				ended = true
			}
		case isBlank(char):
			r.endWord()
		default:
			r.add(command[at : at+1])
		}
	}
	return r.stages
}

// commandWords returns the words of a command without its assignments and prefixes such as sudo.
func commandWords(words []string) []string {
	for len(words) > 0 {
		switch {
		case slices.Contains([]string{"sudo", "env", "nohup", "exec", "time", "command"}, words[0]):
			words = words[1:]
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				option := words[0]
				words = words[1:]
				if option == "--" {
					break
				}
				if len(words) > 0 && prefixOptionPattern.MatchString(option) {
					words = words[1:]
				}
			}
		case assignmentPattern.MatchString(words[0]):
			words = words[1:]
		default:
			return words
		}
	}
	return words
}

// runsDecodedScript reports whether decoded bytes reach an interpreter as its program, or a script
// file.
func runsDecodedScript(stages []*pipelineStage) bool {
	decoded, unchanged := false, false
	for i, stage := range stages {
		if i > 0 && stages[i-1].stdoutReplaced {
			decoded, unchanged = false, false
		}
		if stage.decodes {
			decoded, unchanged = true, true
			if stage.savesScript {
				return true
			}
			continue
		}
		words := commandWords(stage.words)
		if !decoded || len(words) == 0 {
			continue
		}
		name := words[0][strings.LastIndexByte(words[0], '/')+1:]
		if slices.Contains([]string{"cat", "tee", "gunzip", "gzip", "zcat", "xz"}, name) ||
			slices.Equal(words, []string{"tr", "-d", `\r`}) {
			// These pass the bytes on, so a file they write holds them.
			saves := stage.savesScript || (name == "tee" && slices.ContainsFunc(words[1:], scriptFilePattern.MatchString))
			if unchanged && saves {
				return true
			}
			continue
		}
		unchanged = false
		if program := interpreterPattern.FindStringSubmatch(words[0]); program != nil {
			if !stage.stdinReplaced && programIsStdin(program[1], words[1:]) {
				return true
			}
			decoded = false // the next command gets this program's output, not the payload
		}
	}
	return false
}

// interpreterOptions says how an interpreter's option letters read what follows them.
type interpreterOptions struct {
	value    string // takes the rest of the word, or the next word
	attached string // takes only the rest of the word, as in perl -i.bak
	program  string // takes the program or a module, so stdin is data, or only checks syntax
}

var optionsByInterpreter = map[string]interpreterOptions{
	"sh":     {value: "oO", program: "cn"},
	"python": {value: "WX", program: "cm"},
	"perl":   {value: "IMm", attached: "iFCx", program: "eEc"},
	"ruby":   {value: "CEIr", attached: "iFKTWx", program: "ec"},
	"node":   {value: "Cr", program: "epc"},
}

// programIsStdin reports whether an interpreter given these words reads its program from stdin. It
// does with nothing but options, or a name for stdin. Any other word is a script file, and stdin is
// its data.
func programIsStdin(interpreter string, words []string) bool {
	shell := strings.HasSuffix(interpreter, "sh")
	options := optionsByInterpreter[strings.TrimRight(interpreter, "0123456789.")]
	if shell {
		options = optionsByInterpreter["sh"]
	}
	named := false // with a shell's -s, any other word is an argument
	for i := 0; i < len(words); i++ {
		word := words[i]
		isStdin := word == "/dev/stdin" || word == "/dev/fd/0"
		switch {
		case isStdin || (word == "-" && !shell):
			return true
		case word == "-" || word == "--": // a shell takes - as --, the end of its options
			return named || i+1 == len(words) || slices.Contains([]string{"-", "/dev/stdin", "/dev/fd/0"}, words[i+1])
		case strings.HasPrefix(word, "--"):
			name, _, hasValue := strings.Cut(word, "=")
			switch name {
			case "--eval", "--check":
				return false
			case "--print":
				if hasValue {
					return false
				}
			case "--rcfile", "--init-file", "--check-hash-based-pycs", "--encoding", "--disable",
				"--require", "--import", "--conditions", "--input-type", "--unhandled-rejections":
				if !hasValue {
					i++
				}
			}
		case strings.HasPrefix(word, "-") || (shell && strings.HasPrefix(word, "+")):
			for j := 1; j < len(word); j++ {
				letter, last := word[j], j+1 == len(word)
				if strings.IndexByte(options.program, letter) >= 0 && word[0] == '-' && (letter != 'p' || !last) {
					return false // node -p alone prints what stdin evaluates to
				}
				if strings.IndexByte(options.value, letter) >= 0 {
					value := word[j+1:]
					if last {
						if i++; i < len(words) {
							value = words[i]
						}
					}
					if shell && value == "noexec" && word[0] == '-' {
						return false
					}
					break
				}
				if strings.IndexByte(options.attached, letter) >= 0 {
					break
				}
				named = named || (shell && letter == 's')
			}
		default:
			return named
		}
	}
	return true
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

package utils

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

const (
	// DefaultApprovalWaitTimeout is the shared --wait default, so exec, work-session create and
	// event wait match; --wait-approval can exceed it.
	DefaultApprovalWaitTimeout = 5 * time.Minute

	// zipDirPerm is what a directory an archive asks for is created as. An archive
	// dictates no permission bits here, the same reason extractFile takes only Perm().
	zipDirPerm = 0o755
)

var (
	uuidRegex = regexp.MustCompile(
		`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$` +
			`|^[0-9a-fA-F]{32}$`,
	)

	// ansiEscapeRE matches ANSI/VT escape sequences: CSI, OSC (BEL or ST), DCS/SOS/PM/APC string controls (ST), and Fe/Fs/nF sequences.
	ansiEscapeRE = regexp.MustCompile(`\x1b(?:\][^\x07\x1b]*(?:\x07|\x1b\\)|[PX^_][^\x1b]*\x1b\\|\[[\x30-\x3f]*[\x20-\x2f]*[@-~]|[\x20-\x2f]*[\x40-\x7e])`)
)

// ErrNoChanges reports that an edit left nothing to apply.
var ErrNoChanges = errors.New("no changes made")

type editFile interface {
	io.WriteCloser
	Name() string
}

// ShowLogo renders the Pacabot mascot with up to 3 lines of text, beside the art when the terminal
// is wide enough and below it otherwise, so wrapped lines cannot break the half-block pixel art.
//
// In color mode body cells are spaces on a cyan background, which fills any gap between lines; in
// plain mode (no TTY or NO_COLOR) they are █ glyphs. The ▄ and ▀ edge half-blocks stay in both
// modes because they define the shape. Brand colors: primary #27AAE1, secondary #58595B.
func ShowLogo(rightLines []string) {
	useColor := Stdio.ColorEnabled

	var p, pb, s, a, b, r string
	if useColor {
		p = "\033[38;2;39;170;225m"               // primary cyan FG (edges)
		pb = "\033[48;2;39;170;225m"              // primary cyan BG (solid body — applied to spaces)
		s = "\033[38;2;88;89;91m"                 // secondary grey FG (mouth + tagline)
		a = "\033[38;2;88;89;91;48;2;39;170;225m" // grey on cyan (eye)
		b = "\033[1m"                             // bold
		r = "\033[0m"
	}

	if len(rightLines) > 3 {
		rightLines = rightLines[:3]
	}
	for len(rightLines) < 3 {
		rightLines = append(rightLines, "")
	}

	header := rightLines[0]
	if header != "" {
		header = b + p + header + r
	}
	tinted := func(line string) string {
		if line == "" {
			return ""
		}
		return s + line + r
	}

	// If the longest line does not fit beside the 22-column art, wrapped text would land between
	// art rows, so the text goes below the art instead.
	const artWidth = 22
	maxRight := 0
	for _, line := range rightLines {
		if n := utf8.RuneCountInString(line); n > maxRight {
			maxRight = n
		}
	}
	// An unknown terminal size takes the stacked layout rather than risk wrapping into the art.
	cols, _, err := term.GetSize(int(os.Stderr.Fd()))
	inline := err == nil && cols >= artWidth+maxRight+1

	bodyEar, bodyEleven, bodyTen, bodyEight, bodyTwo, bodyBar := "  ", "           ", "          ", "        ", "  ", " "
	if !useColor {
		bodyEar, bodyEleven, bodyTen, bodyEight, bodyTwo, bodyBar = "██", "███████████", "██████████", "████████", "██", "█"
	}

	_, _ = fmt.Fprintln(TrackedStderr())
	if inline {
		fmt.Fprintf(TrackedStderr(), "   %s%s%s  %s%s%s      %s%s%s      %s\n", pb, bodyEar, r, pb, bodyEar, r, pb, bodyBar, r, header)
		fmt.Fprintf(TrackedStderr(), " %s%s%s   %s▄%s      %s\n", pb, bodyEleven, r, p, r, tinted(rightLines[1]))
		fmt.Fprintf(TrackedStderr(), " %s%s%s%s▀%s%s%s%s%s▄%s         %s\n", pb, bodyEight, r, a, r, pb, bodyTwo, r, p, r, tinted(rightLines[2]))
		fmt.Fprintf(TrackedStderr(), "  %s%s%s%s▀%s\n", pb, bodyTen, r, s, r)
	} else {
		fmt.Fprintf(TrackedStderr(), "   %s%s%s  %s%s%s      %s%s%s\n", pb, bodyEar, r, pb, bodyEar, r, pb, bodyBar, r)
		fmt.Fprintf(TrackedStderr(), " %s%s%s   %s▄%s\n", pb, bodyEleven, r, p, r)
		fmt.Fprintf(TrackedStderr(), " %s%s%s%s▀%s%s%s%s%s▄%s\n", pb, bodyEight, r, a, r, pb, bodyTwo, r, p, r)
		fmt.Fprintf(TrackedStderr(), "  %s%s%s%s▀%s\n", pb, bodyTen, r, s, r)
		if header != "" {
			fmt.Fprintf(TrackedStderr(), "\n  %s\n", header)
		}
		for _, line := range rightLines[1:] {
			if line != "" {
				fmt.Fprintf(TrackedStderr(), "  %s\n", tinted(line))
			}
		}
	}
	_, _ = fmt.Fprintln(TrackedStderr())
}

func GetUserAgent() string {
	return fmt.Sprintf("%s/%s", "alpacon-cli", GetCLIVersion())
}

// ExtractBaseDomain extracts the top-level base domain from a workspace URL.
// For example, "https://myws.us1.alpacon.io" returns "alpacon.io".
// Returns "" if the hostname has fewer than 3 parts (e.g. self-hosted with no subdomain).
func ExtractBaseDomain(workspaceURL string) string {
	parsedURL, err := url.Parse(workspaceURL)
	if err != nil {
		return ""
	}

	hostname := parsedURL.Hostname()
	parts := strings.Split(hostname, ".")
	if len(parts) < 3 {
		return ""
	}

	return strings.Join(parts[len(parts)-2:], ".")
}

// ExtractWorkspaceName extracts workspace name from workspace URL.
func ExtractWorkspaceName(workspaceURL string) string {
	parsedURL, err := url.Parse(workspaceURL)
	if err != nil {
		return ""
	}

	hostname := parsedURL.Hostname()
	parts := strings.Split(hostname, ".")
	if len(parts) > 0 {
		return parts[0]
	}

	return ""
}

func notIntegersError() *ExitError {
	return newExitError(ExitCodeGeneralError, true, "Invalid input: only integers allowed.", nil)
}

// ParseIntList parses a comma-separated list of integers, or returns the exit-1 failure on any other value.
func ParseIntList(input string) ([]int, error) {
	var intValues []int

	for stringValue := range strings.SplitSeq(input, ",") {
		intValue, err := strconv.Atoi(strings.TrimSpace(stringValue))
		if err != nil {
			return nil, notIntegersError()
		}
		intValues = append(intValues, intValue)
	}

	return intValues, nil
}

// FormatTimestamp renders a server timestamp in the local zone.
func FormatTimestamp(ts string) string {
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return t.Local().Format("2006-01-02 15:04:05")
	}
	date, rest, found := strings.Cut(ts, "T")
	if !found {
		return ts
	}
	if idx := strings.IndexAny(rest, ".+Z"); idx != -1 {
		rest = rest[:idx]
	}
	return date + " " + rest
}

func TimeUtils(t time.Time) string {
	if t.IsZero() {
		return "None"
	}

	now := time.Now()
	diff := t.Sub(now)

	if diff >= 0 {
		switch {
		case diff < time.Minute:
			return "in a few seconds"
		case diff < time.Hour:
			return fmt.Sprintf("in %d minutes", diff/time.Minute)
		case diff < 24*time.Hour:
			return fmt.Sprintf("in %d hours", diff/time.Hour)
		case diff < 48*time.Hour:
			return "tomorrow"
		default:
			return fmt.Sprintf("in %d days", diff/(24*time.Hour))
		}
	} else {
		diff = -diff
		switch {
		case diff < time.Minute:
			return "just now"
		case diff < time.Hour:
			return fmt.Sprintf("%d minutes ago", diff/time.Minute)
		case diff < 24*time.Hour:
			return fmt.Sprintf("%d hours ago", diff/time.Hour)
		case diff < 48*time.Hour:
			return "yesterday"
		default:
			return fmt.Sprintf("%d days ago", diff/(24*time.Hour))
		}
	}
}

func TimeFormat(value int) *string {
	expiresAt := time.Now().Add(time.Hour * 24 * time.Duration(value))
	formattedExpiresAt := expiresAt.Format(time.RFC3339)

	return &formattedExpiresAt
}

func TruncateString(str string, num int) string {
	runes := []rune(str)
	if len(runes) > num {
		return string(runes[:num]) + "..."
	}
	return str
}

func DeleteFile(path string) error {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}

	if info.IsDir() {
		return os.RemoveAll(path)
	}

	return os.Remove(path)
}

// SpoolToTempFile creates a temp file, invokes fn to write into it and returns it rewound, with its
// size and the cleanup the caller owes. The file loses its name before fn runs where the system
// allows that, so a process that is killed leaves no copy behind.
func SpoolToTempFile(pattern string, fn func(io.Writer) error) (*os.File, int64, func(), error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return nil, 0, nil, err
	}
	cleanup := func() { _ = f.Close() }
	if os.Remove(f.Name()) != nil { // Windows keeps the name of an open file
		cleanup = func() {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}
	var size int64
	if err = fn(f); err == nil {
		size, err = f.Seek(0, io.SeekEnd)
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		cleanup()
		return nil, 0, nil, err
	}
	return f, size, cleanup, nil
}

func ZipToWriter(folderPath string, w io.Writer) error {
	zipWriter := zip.NewWriter(w)
	folderName := filepath.Base(folderPath)

	err := filepath.Walk(folderPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if path == folderPath {
			return nil
		}

		relPath, err := filepath.Rel(folderPath, path)
		if err != nil {
			return err
		}

		zipPath := filepath.Join(folderName, relPath)
		zipPath = filepath.ToSlash(zipPath)

		if info.IsDir() {
			zipPath += "/"
		}

		header, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		header.Name = zipPath

		if !info.IsDir() {
			header.Method = zip.Deflate
		}

		writer, err := zipWriter.CreateHeader(header)
		if err != nil {
			return err
		}

		if !info.IsDir() {
			return writeFileToZip(writer, path)
		}

		return nil
	})

	if err != nil {
		_ = zipWriter.Close()
		return err
	}

	err = zipWriter.Close()
	if err != nil {
		return err
	}

	return nil
}

func writeFileToZip(writer io.Writer, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}

	_, copyErr := io.Copy(writer, file)
	closeErr := file.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func Unzip(src string, dest string) error {
	r, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()

	if len(r.File) == 0 {
		// An empty archive creates nothing; the MkdirAll below would otherwise leave a directory
		// behind.
		return nil
	}

	// Absolute so a relative dest such as "." keeps the prefix filepath.Join cleans away.
	// CodeQL's go/zipslip accepts only this prefix form; TrimSuffix keeps a root dest off "//".
	destDir, err := filepath.Abs(dest)
	if err != nil {
		return err
	}
	destPrefix := strings.TrimSuffix(destDir, string(os.PathSeparator)) + string(os.PathSeparator)
	if err := os.MkdirAll(destDir, zipDirPerm); err != nil {
		return err
	}
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	canonicalDest, err := filepath.EvalSymlinks(destDir)
	if err != nil {
		return err
	}
	rootNames := []string{destDir}
	if canonicalDest != destDir {
		rootNames = append(rootNames, canonicalDest)
	}
	roots := newZipRoots(rootNames...)

	for _, f := range r.File {
		if filepath.IsAbs(f.Name) {
			return fmt.Errorf("invalid file path (absolute path): %s", f.Name)
		}

		fpath := filepath.Join(destDir, f.Name)

		if !strings.HasPrefix(fpath, destPrefix) {
			return fmt.Errorf("invalid file path: %s", f.Name)
		}
		relativePath, err := resolveZipPath(root, roots, strings.TrimPrefix(fpath, destPrefix))
		if err != nil {
			return err
		}

		if f.FileInfo().IsDir() {
			err := root.MkdirAll(relativePath, zipDirPerm)
			if err != nil {
				return err
			}
			continue
		}

		if err := root.MkdirAll(filepath.Dir(relativePath), zipDirPerm); err != nil {
			return err
		}

		if err := extractFile(root, relativePath, f); err != nil {
			return err
		}
	}
	return nil
}

func extractFile(root *os.Root, name string, f *zip.File) (err error) {
	outFile, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, f.Mode().Perm())
	if err != nil {
		return err
	}
	defer func() {
		if cerr := outFile.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	_, err = io.Copy(outFile, rc)
	return err
}

func BoolPointerToString(value *bool) string {
	if value == nil {
		return "null"
	}
	if *value {
		return "true"
	}
	return "false"
}

// BuildURL joins relativePath onto basePath with a trailing slash. It sets params
// and appends any repeated query values, such as multiple group IDs.
func BuildURL(basePath, relativePath string, params map[string]string, repeated ...url.Values) (string, error) {
	u, err := url.Parse(basePath)
	if err != nil {
		return "", err
	}

	u.Path = path.Join(u.Path, relativePath)
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	q := u.Query()

	for key, value := range params {
		q.Set(key, value)
	}
	for _, values := range repeated {
		for key, items := range values {
			for _, item := range items {
				q.Add(key, item)
			}
		}
	}

	u.RawQuery = q.Encode()
	return u.String(), nil
}

// SetQuery changes only the query string, leaving an invalid URL for the caller to handle.
func SetQuery(rawURL string, set map[string]string, del ...string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	for _, key := range del {
		q.Del(key)
	}
	for key, value := range set {
		q.Set(key, value)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func IsUUID(str string) bool {
	return uuidRegex.MatchString(str)
}

func StripANSIEscapes(s string) string {
	if strings.IndexByte(s, 0x1b) < 0 { // every match starts with ESC
		return s
	}
	return ansiEscapeRE.ReplaceAllString(s, "")
}

// IsControlRune reports whether r is a C0, DEL, or C1 control character (the last can introduce CSI/OSC on 8-bit terminals).
func IsControlRune(r rune) bool {
	return r < 0x20 || (r >= 0x7f && r <= 0x9f)
}

// IsC1OrDEL reports whether r is DEL or a C1 control. A terminal decodes U+009B as
// an 8-bit CSI, so these open a control sequence that the escape pass never sees:
// it matches ESC-led forms alone.
func IsC1OrDEL(r rune) bool {
	return r == 0x7f || (r >= 0x80 && r <= 0x9f)
}

func StripControlChars(s string) string {
	return strings.Map(func(r rune) rune {
		if IsControlRune(r) {
			return -1
		}
		return r
	}, s)
}

// StripFormatChars removes the Unicode format (Cf) characters. No Cf rune is a
// control byte, so IsControlRune misses them all, while the bidi controls among
// them reorder what a terminal renders: "denied" can display as "approved".
func StripFormatChars(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

// StripFormatAndANSI removes format characters before escape sequences. Reversed,
// one buried in a sequence would break the match and leave its tail on screen.
func StripFormatAndANSI(s string) string {
	return StripANSIEscapes(StripFormatChars(s))
}

// SanitizeTerminalText strips escape sequences before the standalone control
// bytes; reversed, ESC alone would go and "[2K" would stay on screen as text.
func SanitizeTerminalText(s string) string {
	if isPlainText(s, "") {
		return s
	}
	return StripControlChars(StripFormatAndANSI(s))
}

// SanitizeTerminalOneLine fits free text, such as an approver's reason or an
// agent's tunnel failure, onto one terminal line: line breaks, tabs and runs of
// space become one space. Whitespace is folded before sanitizing, since SanitizeTerminalText drops
// \t, \r and \n and would run the words on either side together.
func SanitizeTerminalOneLine(s string) string {
	return strings.Join(strings.Fields(SanitizeTerminalText(strings.Join(strings.Fields(s), " "))), " ")
}

// SanitizeTerminalLine is SanitizeTerminalText plus the answer to whether it had
// to take anything out. A \n counts as altered here: the caller's value is one
// line by contract, so a newline in it is a forged line and not a line ending
// worth keeping.
func SanitizeTerminalLine(s string) (clean string, altered bool) {
	clean = SanitizeTerminalText(s)
	return clean, clean != s
}

// SanitizeTerminalBlock sanitizes per line, because SanitizeTerminalText drops
// \n and callers print multi-line values the operator saves as files. CRLF is
// folded first, or a server sending DOS line endings would report every value
// as altered; a lone \r is still dropped, and does report altered.
func SanitizeTerminalBlock(s string) (clean string, altered bool) {
	normalized := strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	for i, line := range lines {
		lines[i] = SanitizeTerminalText(line)
	}
	clean = strings.Join(lines, "\n")
	return clean, clean != normalized
}

// isPlainText reports whether s holds only printable ASCII and the bytes in allowed, so sanitizing it changes nothing.
func isPlainText(s, allowed string) bool {
	for i := range len(s) {
		if (s[i] < 0x20 || s[i] > 0x7e) && strings.IndexByte(allowed, s[i]) < 0 {
			return false
		}
	}
	return true
}

func SanitizeTerminalBlockKeepingTabs(s string) string {
	if isPlainText(s, "\n\t") {
		return s
	}
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	for i, line := range lines {
		segments := strings.Split(StripFormatAndANSI(line), "\t")
		for j, segment := range segments {
			segments[j] = StripControlChars(segment)
		}
		lines[i] = strings.Join(segments, "\t")
	}
	return strings.Join(lines, "\n")
}

// ReportNoChanges prints the no-change notice and returns true when err is ErrNoChanges; the caller
// then ends on exit 0.
func ReportNoChanges(err error) bool { return Stdio.ReportNoChanges(err) }

// ReportNoChanges is the package-level ReportNoChanges on s.
func (s *IOStreams) ReportNoChanges(err error) bool {
	if !errors.Is(err, ErrNoChanges) {
		return false
	}
	s.Info("No changes made. Aborting update.")
	return true
}

// ProcessEditedData opens originalData as pretty JSON in the editor and returns the edited JSON,
// or ErrNoChanges when the bytes are unchanged.
func ProcessEditedData(originalData []byte) (any, error) {
	return processEditedData(originalData, openInEditor)
}

func processEditedData(originalData []byte, edit func(path string) error) (any, error) {
	prettyJSON, err := PrettyJSON(originalData)
	if err != nil {
		return nil, fmt.Errorf("format response JSON: %w", err)
	}

	editedContent, err := editInTempFile(prettyJSON.Bytes(), edit)
	if err != nil {
		return nil, err
	}

	if bytes.Equal(prettyJSON.Bytes(), editedContent) {
		return nil, ErrNoChanges
	}

	var jsonData any
	if err := json.Unmarshal(editedContent, &jsonData); err != nil {
		return nil, fmt.Errorf("parse edited JSON: %w", err)
	}
	return jsonData, nil
}

func openInEditor(path string) error {
	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = "vi"
	}
	cmd := exec.Command(editor, path)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	return cmd.Run()
}

func editInTempFile(data []byte, edit func(path string) error) ([]byte, error) {
	f, err := os.CreateTemp("", "example.*.json")
	if err != nil {
		return nil, fmt.Errorf("create temp file: %w", err)
	}
	return editTempFile(f, data, edit)
}

// editTempFile removes the temp file on every return path.
func editTempFile(f editFile, data []byte, edit func(path string) error) ([]byte, error) {
	stop := cleanupOnSignal(func() {
		_ = f.Close() // Windows refuses to remove a file that is still open
		_ = os.Remove(f.Name())
	})
	defer func() {
		_ = os.Remove(f.Name())
		stop() // only after the remove, so a signal in between still cleans up
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("write temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close temp file: %w", err)
	}

	if err := edit(f.Name()); err != nil {
		return nil, fmt.Errorf("run editor: %w", err)
	}

	edited, err := os.ReadFile(f.Name())
	if err != nil {
		return nil, fmt.Errorf("read edited file: %w", err)
	}
	return edited, nil
}

// editorSignals end the process while an edit or an upload in parts runs; Go exits on them without running defers.
var editorSignals = []os.Signal{os.Interrupt, syscall.SIGHUP, syscall.SIGTERM}

// watchSignal calls handle with the signal in editorSignals that arrives after the first ignore of
// them and before stop. release gives the next signal its default action. stop returns once the
// watcher is gone, so a signal that raced it is handled, not dropped.
func watchSignal(ignore int, handle func(sig os.Signal, release func())) (stop func()) {
	sigs := make(chan os.Signal, 1)
	for _, sig := range editorSignals {
		if !signal.Ignored(sig) { // Notify would un-ignore a signal nohup asked to ignore
			signal.Notify(sigs, sig)
		}
	}
	release := func() { signal.Stop(sigs) }
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		for range ignore {
			if pendingSignal(sigs, done) == nil {
				return
			}
		}
		if sig := pendingSignal(sigs, done); sig != nil {
			handle(sig, release)
		}
	}()
	return func() {
		release()
		close(done)
		<-exited
	}
}

// cleanupOnSignal runs cleanup and re-raises the signal if one in editorSignals arrives before stop.
func cleanupOnSignal(cleanup func()) (stop func()) {
	return watchSignal(0, func(sig os.Signal, release func()) {
		cleanup()
		release()
		reraise(sig)
	})
}

// firstSignalHandlers counts the OnFirstSignal handlers whose signal has not come yet.
var firstSignalHandlers atomic.Int32

// OnFirstSignal runs handle once if a signal in editorSignals arrives before stop, instead of ending
// the process. The next signal has its default action again, so a second Ctrl+C ends the process.
func OnFirstSignal(handle func()) (stop func()) {
	firstSignalHandlers.Add(1)
	disarm := sync.OnceFunc(func() { firstSignalHandlers.Add(-1) })
	stopWatch := watchSignal(0, func(_ os.Signal, release func()) {
		disarm()
		release()
		handle()
	})
	return func() {
		stopWatch()
		disarm()
	}
}

// pendingSignal waits for a signal or done; after done it still returns a signal already buffered.
func pendingSignal(sigs <-chan os.Signal, done <-chan struct{}) os.Signal {
	select {
	case sig := <-sigs:
		return sig
	case <-done:
		select {
		case sig := <-sigs:
			return sig
		default:
			return nil
		}
	}
}

// reraise ends the process with sig under its default action, or exits 1 where that cannot be sent.
func reraise(sig os.Signal) {
	WaitForTokenRefreshes()
	if p, err := os.FindProcess(os.Getpid()); err == nil && p.Signal(sig) == nil {
		time.Sleep(time.Second) // delivery is asynchronous; the default action ends the process here
	}
	Exit(1)
}

// SplitPath splits a "server:/path" target into its server name and remote path.
// It returns an error when path carries no ':' separator or no server name.
// An empty remote path is accepted; callers decide whether it is meaningful.
func SplitPath(path string) (string, string, error) {
	server, remotePath, found := strings.Cut(path, ":")
	if !found {
		return "", "", fmt.Errorf("invalid remote path %q: missing ':' separator", path)
	}
	if server == "" {
		return "", "", fmt.Errorf("invalid remote path %q: missing server name", path)
	}
	return server, remotePath, nil
}

// IsInteractiveShell checks if the current program is running in an interactive terminal.
func IsInteractiveShell() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// CompactStrings trims whitespace from each element and drops empty entries.
func CompactStrings(ss []string) []string {
	var out []string
	for _, s := range ss {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// SplitAndTrim splits s by sep, trims whitespace from each element, and drops empty entries.
// Returns nil when the input is empty or yields no non-empty elements.
func SplitAndTrim(s, sep string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, sep)
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// CheckPositiveInt returns the usage failure for an integer flag that is not positive, or nil.
func CheckPositiveInt(flagName string, value int) error {
	if value <= 0 {
		return NewUsageExitError("--%s must be a positive integer.", flagName)
	}
	return nil
}

func RejectUnknownSubcommand(notes ...string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		err := cobra.NoArgs(cmd, args)
		if err == nil {
			return nil
		}
		if cmd.SuggestionsMinimumDistance <= 0 {
			cmd.SuggestionsMinimumDistance = 2
		}
		var message strings.Builder
		message.WriteString(err.Error())
		for _, note := range notes {
			message.WriteString("\n" + note)
		}
		if names := cmd.SuggestionsFor(args[0]); len(names) > 0 {
			message.WriteString("\n\nDid you mean this?\n")
			for _, name := range names {
				message.WriteString("\t" + name + "\n")
			}
		}
		return errors.New(message.String())
	}
}

// RequireSubcommand prints cmd's help, then returns an error that points to --help
// instead of repeating the subcommand list the help already printed.
func RequireSubcommand(cmd *cobra.Command, notes ...string) error {
	if err := cmd.Help(); err != nil {
		return err
	}
	parts := append([]string{"a subcommand is required."}, notes...)
	return MarkUsageError(fmt.Errorf("%s Run '%s --help' for more information", strings.Join(parts, " "), cmd.CommandPath()))
}

// ParsePositiveDuration parses a duration flag value, rejecting non-positive ones.
// It trims surrounding whitespace so every duration flag normalizes input the same way.
func ParsePositiveDuration(flagName, raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s value %q: %w", flagName, raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid %s value %q: must be a positive duration", flagName, raw)
	}
	return d, nil
}

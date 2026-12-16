package utils

import "strings"

// BareShellChars are the characters every shell reads literally in an unquoted word.
const BareShellChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.@-"

// PrintableASCII reports whether value is printable ASCII, which every terminal shows as written.
func PrintableASCII(value string) bool {
	return !strings.ContainsFunc(value, func(r rune) bool { return r < ' ' || r > '~' })
}

// ShellWord returns value as one word POSIX shells and PowerShell 5.1 and 7 all pass on unchanged; ok is
// false for an empty or non-printable-ASCII value, a quote or backslash, and a leading dash (pwsh drops '--%').
func ShellWord(value string) (quoted string, ok bool) {
	if value == "" || value[0] == '-' || !PrintableASCII(value) || strings.ContainsAny(value, `'"\`) {
		return "", false
	}
	if value[0] != '@' && strings.Trim(value, BareShellChars) == "" { // a leading @ splats in PowerShell
		return value, true
	}
	return "'" + value + "'", true
}

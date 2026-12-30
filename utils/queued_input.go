package utils

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
)

// QueuedInputHasYes checks up to the given number of valid answers without waiting for more input.
func QueuedInputHasYes(answers int) bool {
	reader := lineReader(os.Stdin)
	for answers > 0 {
		line, ok := queuedInputLine(reader, func() bool { return inputReady(os.Stdin) })
		if !ok {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true
		case "n", "no":
			answers--
		}
	}
	return false
}

func queuedInputLine(reader *bufio.Reader, ready func() bool) (string, bool) {
	for {
		buffered, _ := reader.Peek(reader.Buffered())
		if end := bytes.IndexByte(buffered, '\n'); end >= 0 {
			line := string(buffered[:end])
			_, _ = reader.Discard(end + 1)
			return line, true
		}
		if len(buffered) == reader.Size() || !ready() {
			return "", false
		}
		// Ask Peek for only one more byte so a ready stream needs just one read.
		if _, err := reader.Peek(len(buffered) + 1); err != nil {
			if errors.Is(err, io.EOF) && len(buffered) != 0 {
				remaining, _ := reader.Peek(reader.Buffered())
				line := string(remaining)
				_, _ = reader.Discard(len(remaining))
				return line, true
			}
			return "", false
		}
	}
}

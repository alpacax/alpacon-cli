package utils

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	inputKernel = windows.NewLazySystemDLL("kernel32.dll")
	peekPipe    = inputKernel.NewProc("PeekNamedPipe")
	peekConsole = inputKernel.NewProc("PeekConsoleInputW")
)

// consoleInputRecord matches INPUT_RECORD with a KEY_EVENT_RECORD in its union.
type consoleInputRecord struct {
	eventType uint16
	_         uint16
	keyDown   uint32
	_         [3]uint16
	character uint16
	_         uint32
}

func inputReady(file *os.File) bool {
	handle := windows.Handle(file.Fd())
	kind, err := windows.GetFileType(handle)
	if err != nil {
		return false
	}
	switch kind {
	case windows.FILE_TYPE_DISK:
		return true
	case windows.FILE_TYPE_PIPE:
		var available uint32
		ok, _, callErr := peekPipe.Call(uintptr(handle), 0, 0, 0, uintptr(unsafe.Pointer(&available)), 0)
		return ok != 0 && available != 0 || callErr == windows.ERROR_BROKEN_PIPE
	case windows.FILE_TYPE_CHAR:
		return consoleLineReady(handle)
	default:
		return false
	}
}

func consoleLineReady(handle windows.Handle) bool {
	const keyEvent = 1
	var events [128]consoleInputRecord
	var read uint32
	ok, _, _ := peekConsole.Call(uintptr(handle), uintptr(unsafe.Pointer(&events[0])), uintptr(len(events)), uintptr(unsafe.Pointer(&read)))
	if ok == 0 {
		return false
	}
	for _, event := range events[:read] {
		if event.eventType == keyEvent && event.keyDown != 0 && (event.character == '\r' || event.character == '\n') {
			return true
		}
	}
	return false
}

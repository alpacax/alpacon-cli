package testutil

import (
	"os"
	"os/signal"
)

// StartSignalLoop starts the goroutine os/signal keeps for the life of the process. Call it before a
// synctest bubble whose code calls signal.Notify: started inside, that goroutine never lets the bubble end.
func StartSignalLoop() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	signal.Stop(signals)
}

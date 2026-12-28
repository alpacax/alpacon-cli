package testutil

// LimitedOutput accepts the first Remaining bytes, then fails every write.
type LimitedOutput struct {
	Remaining int
	Err       error
}

func (w *LimitedOutput) Write(p []byte) (int, error) {
	n := min(len(p), w.Remaining)
	w.Remaining -= n
	if n < len(p) {
		return n, w.Err
	}
	return n, nil
}

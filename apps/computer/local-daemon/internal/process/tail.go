package process

import "bytes"

// TailWriter keeps the last Limit bytes of subprocess output for diagnostics.
type TailWriter struct {
	buffer bytes.Buffer
	Limit  int
}

// Write consumes the whole stream but retains only the diagnostic tail.
func (w *TailWriter) Write(p []byte) (int, error) {
	w.buffer.Write(p)
	if extra := w.buffer.Len() - w.Limit; extra > 0 {
		w.buffer.Next(extra)
	}
	return len(p), nil
}

// String returns the retained bytes. Callers must redact them before logging.
func (w *TailWriter) String() string {
	return w.buffer.String()
}

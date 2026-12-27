package process

import "testing"

func TestTailWriterKeepsLastBytes(t *testing.T) {
	writer := &TailWriter{Limit: 4}
	_, _ = writer.Write([]byte("abc"))
	_, _ = writer.Write([]byte("defgh"))
	if got := writer.String(); got != "efgh" {
		t.Fatalf("tail = %q", got)
	}
}

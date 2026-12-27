package localmodels

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"time"
)

// Offline setup and older installations stream JSONL to disk. A detached child
// can outlive the Daemon, so closing the reader must not close its stdout.
func legacyOutput(dir string) (*os.File, error) {
	if dir != "" {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	return os.CreateTemp(dir, "linger-*.jsonl")
}

func legacyExit(cmd *exec.Cmd) <-chan int {
	exited := make(chan int, 1)
	go func() {
		err := cmd.Wait()
		code := cmd.ProcessState.ExitCode()
		if err != nil && code == 0 {
			code = 1
		}
		exited <- code
	}()
	return exited
}

func followLegacy(ctx context.Context, path string, exited <-chan int, emit func([]byte)) (int, error) {
	file, err := os.Open(path)
	if err != nil {
		return -1, err
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	var pending []byte
	discard := false
	flush := func() {
		if line := bytes.TrimSpace(pending); !discard && len(line) > 0 {
			emit(line)
		}
		pending = nil
		discard = false
	}
	drain := func() {
		for ctx.Err() == nil {
			chunk, err := reader.ReadSlice('\n')
			if len(pending)+len(chunk) > maxEventLine {
				discard = true
			}
			if !discard {
				pending = append(pending, chunk...)
			}
			if err == nil {
				flush()
			} else if !errors.Is(err, bufio.ErrBufferFull) {
				return
			}
		}
	}
	ticker := time.NewTicker(tailPollInterval)
	defer ticker.Stop()
	for {
		drain()
		select {
		case code := <-exited:
			drain()
			flush()
			return code, nil
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-ticker.C:
		}
	}
}

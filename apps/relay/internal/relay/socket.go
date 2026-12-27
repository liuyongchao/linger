package relay

import (
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// errTooLarge marks a message over the socket's limit.
var errTooLarge = errors.New("relay: message too large")

type message struct {
	kind int
	data []byte
}

// socket owns one accepted WebSocket. Exactly one goroutine reads it and hands
// each message over an unbuffered channel, so a slow consumer stalls the
// reader instead of growing a queue.
type socket struct {
	server   *Server
	conn     *websocket.Conn
	limit    int
	messages chan message

	writeMu   sync.Mutex
	closeOnce sync.Once
	closing   chan struct{}
	// closeCode is the code this socket was closed with; zero means it ended
	// without a close handshake.
	closeCode atomic.Int32

	// lastHeard and heardSeq record peer activity (messages, pings, pongs).
	// Storing time.Time via atomic.Pointer preserves Go's monotonic clock.
	lastHeard atomic.Pointer[time.Time]
	heardSeq  atomic.Uint64

	probeMu      sync.Mutex
	finished     bool
	probing      bool
	probeSeq     uint64
	probeToken   string
	probeMatched chan struct{}
	probeWG      sync.WaitGroup
}

func (s *Server) newSocket(conn *websocket.Conn, limit int) *socket {
	k := &socket{
		server:   s,
		conn:     conn,
		limit:    limit,
		messages: make(chan message),
		closing:  make(chan struct{}),
	}
	s.track(k)
	k.alive()
	conn.SetPongHandler(func(data string) error {
		k.alive()
		k.probeMu.Lock()
		if k.probing && data == k.probeToken && k.probeMatched != nil {
			ch := k.probeMatched
			k.probeMatched = nil
			close(ch)
		}
		k.probeMu.Unlock()
		return nil
	})
	conn.SetPingHandler(func(data string) error {
		k.alive()
		err := conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(writeTimeout))
		if errors.Is(err, websocket.ErrCloseSent) {
			return nil
		}
		return err
	})
	conn.SetCloseHandler(func(code int, _ string) error {
		k.close(code)
		return nil
	})
	go k.readLoop()
	go k.pingLoop()
	return k
}

func (k *socket) alive() {
	now := time.Now()
	k.lastHeard.Store(&now)
	k.heardSeq.Add(1)
	_ = k.conn.SetReadDeadline(now.Add(k.server.silenceTimeout))
}

func (k *socket) recentlyHeard(within time.Duration) bool {
	last := k.lastHeard.Load()
	return last != nil && time.Since(*last) < within
}

// startProbe runs at most one concurrent active WebSocket Ping probe on k.
// Acquiring writeMu before sending the Ping and before starting the reply
// clock ensures an in-flight congested write is never misclassified as a dead
// peer, and recent peer activity skips redundant probes.
func (k *socket) startProbe(timeout time.Duration) {
	if timeout <= 0 || k.recentlyHeard(timeout) {
		return
	}
	k.probeMu.Lock()
	if k.finished || k.probing {
		k.probeMu.Unlock()
		return
	}
	select {
	case <-k.closing:
		k.probeMu.Unlock()
		return
	default:
	}
	k.probing = true
	k.probeSeq++
	token := "probe:" + strconv.FormatUint(k.probeSeq, 10)
	matched := make(chan struct{})
	k.probeToken = token
	k.probeMatched = matched
	k.probeWG.Add(1)
	k.probeMu.Unlock()

	go func() {
		defer k.probeWG.Done()
		defer func() {
			k.probeMu.Lock()
			k.probing = false
			k.probeToken = ""
			k.probeMatched = nil
			k.probeMu.Unlock()
		}()

		k.writeMu.Lock()
		select {
		case <-k.closing:
			k.writeMu.Unlock()
			return
		default:
		}
		if k.recentlyHeard(timeout) {
			k.writeMu.Unlock()
			return
		}
		seqBefore := k.heardSeq.Load()
		err := k.conn.WriteControl(websocket.PingMessage, []byte(token), time.Now().Add(writeTimeout))
		k.writeMu.Unlock()
		if err != nil {
			k.close(websocket.CloseGoingAway)
			return
		}

		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-matched:
			return
		case <-k.closing:
			return
		case <-timer.C:
			if k.heardSeq.Load() != seqBefore {
				return
			}
			k.server.logger.Info("relay.host_probe_failed")
			k.close(websocket.CloseGoingAway)
		}
	}()
}

// readMessage reads one message through a bounded reader. gorilla's own
// SetReadLimit answers an oversized message with close code 1009 before the
// caller can act, so the Relay enforces the limit here to send 4413.
func (k *socket) readMessage() (int, []byte, error) {
	kind, reader, err := k.conn.NextReader()
	if err != nil {
		return 0, nil, err
	}
	data, err := io.ReadAll(io.LimitReader(reader, int64(k.limit)+1))
	if err != nil {
		return 0, nil, err
	}
	if len(data) > k.limit {
		return 0, nil, errTooLarge
	}
	k.alive()
	return kind, data, nil
}

// readLoop keeps reading after the socket starts closing so the peer's close
// reply is consumed instead of being answered with a TCP reset.
func (k *socket) readLoop() {
	defer k.finish()
	for {
		kind, data, err := k.readMessage()
		if errors.Is(err, errTooLarge) {
			k.close(CloseTooLarge)
			continue
		}
		if err != nil {
			return
		}
		select {
		case k.messages <- message{kind: kind, data: data}:
		case <-k.closing:
		}
	}
}

func (k *socket) pingLoop() {
	ticker := time.NewTicker(k.server.pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-k.closing:
			return
		case <-ticker.C:
			if err := k.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeTimeout)); err != nil {
				k.close(websocket.CloseGoingAway)
				return
			}
		}
	}
}

func (k *socket) writeBinary(data []byte) error {
	k.writeMu.Lock()
	defer k.writeMu.Unlock()
	_ = k.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	return k.conn.WriteMessage(websocket.BinaryMessage, data)
}

func (k *socket) writeJSON(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	k.writeMu.Lock()
	defer k.writeMu.Unlock()
	_ = k.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	return k.conn.WriteMessage(websocket.TextMessage, data)
}

// close starts the close handshake with code. The TCP connection closes when
// the peer replies or after closeGrace, whichever comes first.
func (k *socket) close(code int) {
	k.closeOnce.Do(func() {
		k.closeCode.Store(int32(code))
		close(k.closing)
		_ = k.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), time.Now().Add(writeTimeout))
		time.AfterFunc(k.server.closeGrace, func() { _ = k.conn.Close() })
	})
}

// finish runs once the reader has stopped: the connection is unusable.
func (k *socket) finish() {
	k.closeOnce.Do(func() { close(k.closing) })
	_ = k.conn.Close()
	k.probeMu.Lock()
	k.finished = true
	k.probeMu.Unlock()
	k.probeWG.Wait()
	close(k.messages)
	k.server.untrack(k)
}

// endCode is the code to pass on to the other side of a splice once this
// socket's messages channel has closed.
func (k *socket) endCode() int {
	return forwardCode(int(k.closeCode.Load()))
}

// forwardCode maps a received or sent close code to one that may be sent on
// the wire; an end without a close frame becomes going away.
func forwardCode(code int) int {
	switch {
	case code == websocket.CloseNoStatusReceived:
		return websocket.CloseNormalClosure
	case code == 0, code == websocket.CloseAbnormalClosure, code == 1004, code == websocket.CloseTLSHandshake:
		return websocket.CloseGoingAway
	case code < 1000 || code > 4999:
		return websocket.CloseGoingAway
	default:
		return code
	}
}

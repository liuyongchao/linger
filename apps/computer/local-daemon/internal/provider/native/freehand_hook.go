package native

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/permission"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
)

const freehandHookLimit = 1 << 20

type freehandHookRequest struct {
	Event   string `json:"event"`
	Session string `json:"session"`
	CWD     string `json:"cwd"`
	Command string `json:"command"`
}

type freehandHook struct {
	ctx     context.Context
	spec    RunSpec
	mu      sync.Mutex
	session string
	server  *http.Server
	path    string
}

func newFreehandHook(ctx context.Context, spec RunSpec) (*freehandHook, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	var secret [32]byte
	if _, err = rand.Read(secret[:]); err != nil {
		_ = listener.Close()
		return nil, err
	}
	path := "/freehand-hook/" + hex.EncodeToString(secret[:])
	h := &freehandHook{ctx: ctx, spec: spec, path: filepath.Join(spec.RuntimeHome, "freehand-hook.json")}
	data, _ := json.Marshal(map[string]string{"url": "http://" + listener.Addr().String() + path})
	if err = privatefs.WriteFile(h.path, data, false); err != nil {
		_ = listener.Close()
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc(path, h.handle)
	h.server = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 115 * time.Second}
	go func() { _ = h.server.Serve(listener) }()
	return h, nil
}

func (h *freehandHook) close() {
	_ = h.server.Close()
	_ = os.Remove(h.path)
}

func (h *freehandHook) bind(session string) { h.mu.Lock(); h.session = session; h.mu.Unlock() }

func (h *freehandHook) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || h.ctx.Err() != nil {
		http.Error(w, "Permission denied", http.StatusForbidden)
		return
	}
	var request freehandHookRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, freehandHookLimit))
	if decoder.Decode(&request) != nil {
		http.Error(w, "Invalid hook request", http.StatusBadRequest)
		return
	}
	h.mu.Lock()
	session := h.session
	h.mu.Unlock()
	if request.Event != "pre_bash" || session == "" || request.Session != session || request.CWD != h.spec.Dir || request.Command == "" {
		http.Error(w, "Permission denied", http.StatusForbidden)
		return
	}
	if h.spec.ShellTextHook != "" && permission.ShellTextRewritten(request.Command) {
		http.Error(w, permission.ShellTextMessage, http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(h.ctx, 110*time.Second)
	defer cancel()
	stop := context.AfterFunc(r.Context(), cancel)
	defer stop()
	if h.spec.PermissionReviewer != nil {
		verdict := h.spec.PermissionReviewer.Review(ctx, permission.Request{Action: permission.Action{Runtime: "freehand", Surface: permission.Surface("Bash", request.Command), Tool: "Bash", Command: request.Command}})
		if verdict.Decision != permission.Allow || ctx.Err() != nil {
			http.Error(w, "Permission denied", http.StatusForbidden)
			return
		}
	}
	if ctx.Err() != nil {
		http.Error(w, "Permission denied", http.StatusForbidden)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func freehandHookCommand(executable string) string {
	return "'" + strings.ReplaceAll(executable, "'", `'\''`) + "' freehand-hook \"$LINGER_FREEHAND_HOOK\""
}

// FreeHandRunHook forwards the official pre_bash JSON input to the operation's
// private loopback reviewer. Every unavailable or rejected review fails closed.
func FreeHandRunHook(stdin io.Reader, stderr io.Writer, endpointFile string) int {
	if err := forwardFreeHandHook(stdin, endpointFile); err != nil {
		_, _ = io.WriteString(stderr, "Linger could not approve this command. It was not executed.\n")
		return 1
	}
	return 0
}

func forwardFreeHandHook(stdin io.Reader, endpointFile string) error {
	if !filepath.IsAbs(endpointFile) {
		return errors.New("invalid hook endpoint file")
	}
	data, err := privatefs.ReadFile(endpointFile, 4096)
	if err != nil {
		return err
	}
	var endpoint struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(data, &endpoint) != nil {
		return errors.New("invalid hook endpoint")
	}
	u, err := url.Parse(endpoint.URL)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !strings.HasPrefix(u.Path, "/freehand-hook/") {
		return errors.New("invalid hook endpoint")
	}
	body, err := io.ReadAll(io.LimitReader(stdin, freehandHookLimit+1))
	if err != nil || len(body) > freehandHookLimit || !json.Valid(body) {
		return errors.New("invalid hook input")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 115*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return errors.New("command was not approved")
	}
	return nil
}

package localmodels

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

const (
	libraryActions   = "/v1/library/actions"
	lifecycleActions = "/v1/library/lifecycle"
)

// Select once from the installed package. A broken handshake or lost HTTP
// response must not start a second operation using the old CLI.
func (t *Tool) hasManagement() bool { return t.hasModule("model_management.py") }

// Share one process across a stateless command without sweeping the resident
// Daemon's job directory or unloading models at the end of setup.
func oneShotLibrary(t *Tool, env map[string]string, dir string) *Library {
	l := New(Options{Tool: t, Environment: env, IdleUnloadTTL: -1})
	l.jobDirectory = dir
	return l
}

// Stateless setup and offline shutdown borrow the same supervisor as a
// resident Daemon. Closing this session never unloads a running model.
func (t *Tool) managementSession(ctx context.Context, env map[string]string) (*KitClient, func(), error) {
	if !t.hasManagement() {
		return nil, func() {}, nil
	}
	l := oneShotLibrary(t, env, "")
	c, err := l.modelClient(ctx, t, l.toolHandle.Generation())
	if err != nil || c == nil || c.management == "" {
		l.Close()
		return nil, func() {}, errors.New("Kit management unavailable")
	}
	return c, l.Close, nil
}

type kitJob struct {
	client *KitClient
	path   string
}

func (c *KitClient) startJob(ctx context.Context, path string, action any) (*kitJob, error) {
	if c == nil || c.management == "" {
		return nil, errors.New("Kit management unavailable")
	}
	var key [16]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, err
	}
	id := hex.EncodeToString(key[:])
	data, err := json.Marshal(action)
	if err != nil {
		return nil, err
	}
	resp, err := c.manage(ctx, http.MethodPost, path, id, data)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var reply struct {
		ID string `json:"job_id"`
	}
	if resp.StatusCode != http.StatusAccepted || json.NewDecoder(io.LimitReader(resp.Body, 1024)).Decode(&reply) != nil || reply.ID != id {
		return nil, fmt.Errorf("invalid Kit job response (HTTP %d)", resp.StatusCode)
	}
	return &kitJob{client: c, path: "/v1/jobs/" + id}, nil
}

func (c *KitClient) manage(ctx context.Context, method, path, id string, data []byte) (*http.Response, error) {
	req, err := c.newRequest(ctx, method, path, c.management, data)
	if err != nil {
		return nil, err
	}
	if id != "" {
		req.Header.Set("X-LocalModels-Request", id)
		if c.region != nil {
			req.Header.Set("X-LocalModels-Region", c.region())
		}
	}
	return c.http.Do(req)
}

func (j *kitJob) cancel(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	resp, err := j.client.manage(ctx, http.MethodPost, j.path+"/cancel", "", []byte("{}"))
	if err == nil {
		_ = resp.Body.Close()
	}
}

// Reconnect only the event read, never the mutation. On a server restart
// the authoritative library snapshot rediscovers live jobs.
func (j *kitJob) follow(ctx context.Context, onData func([]byte)) (int, error) {
	seen := 0
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			return -1, ctx.Err()
		}
		var code int
		code, err = j.read(ctx, &seen, onData)
		if err == nil {
			return code, nil
		}
	}
	return -1, err
}

func (j *kitJob) read(ctx context.Context, seen *int, onData func([]byte)) (int, error) {
	resp, err := j.client.manage(ctx, http.MethodGet, j.path+"/events", "", nil)
	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return -1, fmt.Errorf("Kit event stream HTTP %d", resp.StatusCode)
	}
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(nil, maxSetupBytes+1024)
	index := 0
	for lines.Scan() {
		var frame struct {
			Data json.RawMessage `json:"data"`
			Code *int            `json:"exit_code"`
		}
		if json.Unmarshal(lines.Bytes(), &frame) != nil || (frame.Code == nil) == (len(frame.Data) == 0) {
			return -1, errors.New("invalid Kit event")
		}
		if frame.Code != nil {
			return *frame.Code, nil
		}
		index++
		if index > *seen {
			onData(frame.Data)
			*seen = index
		}
	}
	if err := lines.Err(); err != nil {
		return -1, err
	}
	return -1, io.ErrUnexpectedEOF
}

func (c *KitClient) runManagement(ctx context.Context, path string, action any) ([]byte, int, error) {
	var out []byte
	code, err := c.streamManagement(ctx, path, action, func(data []byte) { out = data })
	return out, code, err
}

func (c *KitClient) streamManagement(ctx context.Context, path string, action any, consume func([]byte)) (int, error) {
	j, err := c.startJob(ctx, path, action)
	if err != nil {
		return -1, err
	}
	code, err := j.follow(ctx, consume)
	if ctx.Err() != nil {
		j.cancel(context.Background())
		return -1, ctx.Err()
	}
	return code, err
}

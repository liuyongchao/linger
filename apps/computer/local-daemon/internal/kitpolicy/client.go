package kitpolicy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/process"
)

const schema = "localmodels.inference/v1"

var active atomic.Pointer[Policy]

func init() {
	active.Store(offlineBinding())
}

// Current returns the process's immutable policy. No CLI is started on a Pi turn.
func Current() *Policy { return active.Load() }

// Prepared pairs a validated policy with the operation that publishes its matching adapter.
type Prepared struct {
	Policy   *Policy
	Activate func()
}

func (p *Policy) prepared() *Prepared {
	return &Prepared{Policy: p, Activate: func() { active.Store(p) }}
}

// Snapshot captures the current adapter and policy for rollback.
func Snapshot() *Prepared { return active.Load().prepared() }

// Prepare verifies a native projection before a daemon switches Kits.
func Prepare(ctx context.Context, python, module string) (*Prepared, error) {
	if !filepath.IsAbs(python) || !filepath.IsAbs(module) {
		return nil, errors.New("missing Kit location")
	}
	for _, name := range []string{"__init__.py", "inference.py"} {
		info, err := os.Lstat(filepath.Join(module, "localmodels", name))
		if err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("missing native LocalModels Kit inference adapter")
		}
	}
	b := new(Policy)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := readPolicy(ctx, python, module, b); err != nil {
		return nil, err
	}
	if err := validatePolicy(b); err != nil {
		return nil, err
	}
	return b.prepared(), nil
}

func validatePolicy(p *Policy) error {
	if p.PrefetchExclusions == nil {
		return errors.New("missing Kit engine capabilities")
	}
	if p.Schema != "localmodels.inference-policy/v1" || len(p.Levels) == 0 || len(p.Levels) > 8 {
		return errors.New("invalid Kit inference policy")
	}
	if !p.Catalog.valid() {
		return errors.New("invalid Kit catalog policy")
	}
	var fields map[string]map[string]string
	if len(p.StreamFields) > 4096 || json.Unmarshal(p.StreamFields, &fields) != nil || len(fields["usage"]) == 0 || len(fields["progress"]) == 0 {
		return errors.New("invalid Kit stream fields")
	}
	for i, level := range p.Levels {
		if !token.MatchString(level) || level == "off" || level == "none" || slices.Contains(p.Levels[:i], level) {
			return errors.New("invalid Kit reasoning level")
		}
	}
	return nil
}

// Read a single bounded export during installation or activation. Runtime
// observations use the authenticated Model Runtime HTTP client.
func readPolicy(ctx context.Context, python, module string, policy *Policy) error {
	cmd := exec.CommandContext(ctx, python, "-I", "-B", "-S", "-X", "utf8", "-c",
		"import sys; sys.path.insert(0,sys.argv[1]); from localmodels.inference import main; sys.exit(main())", module)
	process.HideWindow(cmd)
	cmd.Env = []string{}
	cmd.WaitDelay = time.Second
	cmd.Stdin = strings.NewReader(`{"schema":"localmodels.inference/v1","op":"policy"}` + "\n")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	const limit = 32 << 20
	data, readErr := io.ReadAll(io.LimitReader(out, limit+1))
	_ = out.Close()
	err = cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if readErr != nil {
		return readErr
	}
	reply := struct {
		Schema string
		Result *Policy
	}{Result: policy}
	if len(data) > limit || json.Unmarshal(data, &reply) != nil || reply.Schema != schema || reply.Result == nil {
		return errors.New("invalid Kit policy response")
	}
	return nil
}

// Package ccdtconnection keeps each owner's CC Desk Tunnel service for the
// CCDT runtime, its credential sealed with TEAMHUB_SECRET_ENCRYPTION_KEY, and
// signs the owner's Computers in to it as they come online.
package ccdtconnection

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentruntimestate"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/roomagent"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/secretbox"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
)

// CommandTimeout bounds one Computer's sign-in and check session.
const CommandTimeout = 110 * time.Second

// ErrStorageUnavailable means the deployment has no secret encryption key.
var ErrStorageUnavailable = errors.New("CCDT credential storage is unavailable")

// Connection is a saved service without its credential.
type Connection struct {
	ServerURL, Fingerprint string
	Revision               int64
	UpdatedAt              time.Time
	sealed                 []byte
}

// Service stores connections and signs Computers in.
type Service struct {
	queries *store.Queries
	box     *secretbox.Box
	manager func() roomagent.CcdtManagement
	logger  *slog.Logger
	mu      sync.Mutex
	// pushed remembers the revision each Computer last signed in with and
	// when, so the online hook signs a Computer in once, not per heartbeat.
	pushed map[string]push
}

type push struct {
	revision int64
	at       time.Time
}

// New builds the Service; box is nil when nothing can be saved.
func New(queries *store.Queries, box *secretbox.Box, manager func() roomagent.CcdtManagement, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{queries: queries, box: box, manager: manager, logger: logger, pushed: map[string]push{}}
}

// StorageAvailable reports whether a credential can be saved.
func (s *Service) StorageAvailable() bool { return s != nil && s.box != nil }

func fromRow(row store.CcdtConnection) Connection {
	connection := Connection{ServerURL: row.ServerUrl, Fingerprint: row.Fingerprint, Revision: row.Revision, sealed: row.TokenCiphertext}
	if row.UpdatedAt.Valid {
		connection.UpdatedAt = row.UpdatedAt.Time
	}
	return connection
}

// Get returns the owner's connection, or nil.
func (s *Service) Get(ctx context.Context, tenantID, ownerID string) (*Connection, error) {
	row, err := s.queries.GetCcdtConnection(ctx, store.GetCcdtConnectionParams{TenantID: tenantID, OwnerActorID: ownerID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	connection := fromRow(row)
	return &connection, nil
}

// Save seals the credential and saves the connection at the next revision.
func (s *Service) Save(ctx context.Context, tenantID, ownerID, serverURL, fingerprint, token string) (Connection, error) {
	if !s.StorageAvailable() {
		return Connection{}, ErrStorageUnavailable
	}
	sealed, err := s.box.Seal([]byte(token))
	if err != nil {
		return Connection{}, err
	}
	row, err := s.queries.UpsertCcdtConnection(ctx, store.UpsertCcdtConnectionParams{
		TenantID: tenantID, OwnerActorID: ownerID, ServerUrl: serverURL, Fingerprint: fingerprint, TokenCiphertext: sealed,
	})
	if err != nil {
		return Connection{}, err
	}
	return fromRow(row), nil
}

// Delete forgets the owner's connection.
func (s *Service) Delete(ctx context.Context, tenantID, ownerID string) error {
	return s.queries.DeleteCcdtConnection(ctx, store.DeleteCcdtConnectionParams{TenantID: tenantID, OwnerActorID: ownerID})
}

// Disabled returns the Computers the owner switched CCDT off for.
func (s *Service) Disabled(ctx context.Context, tenantID, ownerID string) (map[string]bool, error) {
	ids, err := s.queries.ListCcdtDisabledComputers(ctx, store.ListCcdtDisabledComputersParams{TenantID: tenantID, OwnerActorID: ownerID})
	if err != nil {
		return nil, err
	}
	disabled := make(map[string]bool, len(ids))
	for _, id := range ids {
		disabled[id] = true
	}
	return disabled, nil
}

// SetDisabled switches CCDT off or on for one Computer. A Computer that is
// switched off is not signed in when it comes online or when the connection is
// saved.
func (s *Service) SetDisabled(ctx context.Context, tenantID, ownerID, computerID string, disabled bool) error {
	if disabled {
		return s.queries.DisableCcdtComputer(ctx, store.DisableCcdtComputerParams{TenantID: tenantID, OwnerActorID: ownerID, ComputerID: computerID})
	}
	return s.queries.EnableCcdtComputer(ctx, store.EnableCcdtComputerParams{TenantID: tenantID, OwnerActorID: ownerID, ComputerID: computerID})
}

// Command opens the credential for a Computer.
func (s *Service) Command(connection Connection) (*roomagent.CcdtConnection, error) {
	if !s.StorageAvailable() {
		return nil, ErrStorageUnavailable
	}
	token, err := s.box.Open(connection.sealed)
	if err != nil {
		return nil, err
	}
	return &roomagent.CcdtConnection{ServerURL: connection.ServerURL, Fingerprint: connection.Fingerprint, Token: string(token), Revision: connection.Revision}, nil
}

// Remember notes that a Computer signed in with revision.
func (s *Service) Remember(computerID string, revision int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pushed[computerID] = push{revision: revision, at: time.Now()}
}

// OnComputerOnline signs a Computer that comes online in to its owner's
// service when it has not signed in with the current revision, or reports
// CCDT unconfigured. It runs after the observation commits, once the Runner
// Gateway has welcomed the Computer.
func (s *Service) OnComputerOnline(_ context.Context, _ pgx.Tx, computer agentruntimestate.LocalComputer) error {
	if !s.StorageAvailable() || s.manager == nil || s.manager() == nil {
		return nil
	}
	var diagnostics []struct {
		Type   string `json:"type"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(computer.RuntimeDiagnostics, &diagnostics)
	carries, unconfigured := false, false
	for _, diagnostic := range diagnostics {
		if diagnostic.Type == "ccdt" {
			carries = true
			unconfigured = diagnostic.Status == "authentication_required"
		}
	}
	if !carries {
		return nil
	}
	s.mu.Lock()
	last, seen := s.pushed[computer.ComputerID]
	if seen && time.Since(last.at) < time.Minute {
		s.mu.Unlock()
		return nil
	}
	// Claim the slot so concurrent observations do not all push.
	s.pushed[computer.ComputerID] = push{revision: last.revision, at: time.Now()}
	s.mu.Unlock()
	tenantID, ownerID, computerID := computer.Owner.TenantID, computer.Owner.OwnerActorID, computer.ComputerID
	go func() {
		// Let the Runner Gateway finish welcoming the Computer first.
		time.Sleep(5 * time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), CommandTimeout+10*time.Second)
		defer cancel()
		disabled, err := s.Disabled(ctx, tenantID, ownerID)
		if err != nil {
			return
		}
		if disabled[computerID] {
			// Switched off: make sure it is signed out because it may have been
			// offline when its owner switched it off.
			if !unconfigured {
				if _, err := s.manager().LocalComputerCcdt(ctx, roomagent.LocalCcdtCommand{
					TenantID: tenantID, OwnerActorID: ownerID, ComputerID: computerID, Action: "clear",
				}); err != nil {
					s.logger.Warn("ccdt.online_clear_failed", "computer_id", computerID, "error", err)
				}
			}
			return
		}
		connection, err := s.Get(ctx, tenantID, ownerID)
		if err != nil || connection == nil {
			return
		}
		if seen && last.revision == connection.Revision && !unconfigured {
			return
		}
		command, err := s.Command(*connection)
		if err != nil {
			s.logger.Warn("ccdt.open_credential_failed", "computer_id", computerID, "error", err)
			return
		}
		_, err = s.manager().LocalComputerCcdt(ctx, roomagent.LocalCcdtCommand{
			TenantID: tenantID, OwnerActorID: ownerID, ComputerID: computerID, Action: "configure", Connection: command,
		})
		if err != nil {
			s.logger.Warn("ccdt.online_configure_failed", "computer_id", computerID, "error", err)
			return
		}
		s.Remember(computerID, connection.Revision)
	}()
	return nil
}

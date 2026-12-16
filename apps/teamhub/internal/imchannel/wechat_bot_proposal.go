package imchannel

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentcredential"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/ids"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/reminder"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
	node "github.com/simplexai-labs/linger/contracts-go/nodeservicesinternal"
	"github.com/simplexai-labs/linger/contracts-go/teamhubagentapi"
)

// A proposal needs one direct conversation input. A scheduled tool call
// instead needs one server-created Routine input linked to a live dispatch.
func (b *WeChatBot) singleInput(ctx context.Context, principal agentcredential.Principal, roomID, runID string, scheduled bool) (string, error) {
	return weChatInput(ctx, b.queries, principal, roomID, runID, scheduled)
}

func weChatInput(ctx context.Context, q *store.Queries, principal agentcredential.Principal, roomID, runID string, scheduled bool) (string, error) {
	source, err := q.GetWeChatBotSingleInput(ctx, store.GetWeChatBotSingleInputParams{
		TenantID: principal.TenantID, RoomID: roomID, AgentID: principal.AgentActorID, RuntimeAgentID: principal.AgentID,
		RunID: runID, RequireRunning: true, Scheduled: scheduled,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrForbidden
	}
	return source, err
}

func (b *WeChatBot) propose(ctx context.Context, principal agentcredential.Principal, roomID, runID string, req node.WeChatBotAgentRequest) (teamhubagentapi.WeChatBotAgentResponse, error) {
	var out teamhubagentapi.WeChatBotAgentResponse
	if req.Proposal == nil || req.Group != nil || req.After != nil || req.Day != nil || req.Files != nil ||
		req.MessageId != nil || req.SourceKey != nil || req.Text != nil {
		return out, ErrInvalid
	}
	proposal := *req.Proposal
	if _, err := validateWeChatProposal(&proposal, false); err != nil {
		return out, err
	}
	body, err := json.Marshal(proposal)
	if err != nil {
		return out, err
	}
	source, err := b.singleInput(ctx, principal, roomID, runID, false)
	if err != nil {
		return out, err
	}
	_, err = b.queries.ProposeWeChatBotGrant(ctx, store.ProposeWeChatBotGrantParams{
		ID: ids.New("wxgrant"), SourceMessageID: source, Proposal: body, TenantID: principal.TenantID, RoomID: roomID,
		AgentID: principal.AgentActorID, RuntimeAgentID: principal.AgentID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrConflict
	}
	if err != nil {
		return out, err
	}
	out.Status = "proposed"
	return out, nil
}

func validWeChatField(text string, limit int) bool {
	return strings.TrimSpace(text) != "" && !strings.ContainsRune(text, 0) && utf8.RuneCountInString(text) <= limit
}

// Only suggestions get defaults. An approval must carry the exact daily clock,
// timezone and content the owner saw. Recipient hints cannot confer access.
func validateWeChatProposal(p *node.WeChatBotProposal, confirming bool) (reminder.Cadence, error) {
	var empty reminder.Cadence
	if !confirming && p.Flexible != nil {
		return empty, ErrInvalid
	}
	if p.Mode == "manage" && !confirming && p.Names == nil && p.Time == nil && p.Timezone == nil && p.Text == nil && p.RoutineId == nil {
		return empty, nil
	}
	switch p.Mode {
	case "text":
		if p.Text == nil || !validWeChatField(*p.Text, 2000) {
			return empty, ErrInvalid
		}
	case "digest":
		if p.Text != nil {
			return empty, ErrInvalid
		}
	default:
		return empty, ErrInvalid
	}
	if confirming && (p.Names != nil || p.RoutineId != nil || p.Time == nil || p.Timezone == nil) {
		return empty, ErrInvalid
	}
	if p.Names != nil {
		if len(*p.Names) > 32 {
			return empty, ErrInvalid
		}
		for _, name := range *p.Names {
			if !validWeChatField(name, 256) {
				return empty, ErrInvalid
			}
		}
	}
	if p.RoutineId != nil && !validWeChatField(*p.RoutineId, 128) {
		return empty, ErrInvalid
	}
	clock, zone := "15:00", "Asia/Shanghai"
	if p.Time == nil {
		p.Time = &clock
	}
	if p.Timezone == nil {
		p.Timezone = &zone
	}
	if !validWeChatField(*p.Timezone, 96) || strings.TrimSpace(*p.Timezone) != *p.Timezone || len(*p.Time) != 5 {
		return empty, ErrInvalid
	}
	cadence, err := reminder.ParseSchedule(reminder.Schedule{Kind: "daily", Time: *p.Time, Timezone: *p.Timezone})
	if err != nil {
		return empty, ErrInvalid
	}
	return cadence, nil
}

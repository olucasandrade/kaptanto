package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/olucasandrade/kaptanto/internal/event"
)

const (
	toolWaitForChange  = "wait_for_change"
	defaultWaitTimeout = 30 * time.Second
	maxWaitTimeout     = 120 * time.Second
	defaultWaitMax     = 10
	maxWaitMax         = 100
)

type waitForChangeInput struct {
	SubscriptionID string   `json:"subscription_id,omitempty" jsonschema:"existing subscription id; omit to create/reuse one from filters"`
	Tables         []string `json:"tables,omitempty" jsonschema:"table globs when creating a subscription"`
	Operations     []string `json:"operations,omitempty" jsonschema:"insert|update|delete|read"`
	Where          string   `json:"where,omitempty" jsonschema:"row filter expression"`
	TimeoutMS      int      `json:"timeout_ms,omitempty" jsonschema:"max wait in milliseconds (default 30000, max 120000)"`
	MaxEvents      int      `json:"max_events,omitempty" jsonschema:"max events to drain (default 10, max 100)"`
}

type waitForChangeOutput struct {
	SubscriptionID string           `json:"subscription_id"`
	Events         []map[string]any `json:"events"`
	Dropped        int              `json:"dropped"`
	Remaining      int              `json:"remaining"`
	TimedOut       bool             `json:"timed_out"`
}

func (s *Server) registerWaitForChangeTool() {
	sdk.AddTool(s.sdk, &sdk.Tool{
		Name: toolWaitForChange,
		Description: "Block until at least one matching CDC event arrives or timeout expires. " +
			"Pass subscription_id (returned on first call) to reuse the same subscription without missing events between calls. " +
			"No polling required.",
	}, s.handleWaitForChange)
}

func (s *Server) handleWaitForChange(
	ctx context.Context,
	req *sdk.CallToolRequest,
	in waitForChangeInput,
) (*sdk.CallToolResult, waitForChangeOutput, error) {
	start := time.Now()
	key := PrincipalFromContext(ctx)
	keyName := "unknown"
	if key != nil {
		keyName = key.Name
	}
	sessionID := ""
	if req != nil && req.Session != nil {
		sessionID = req.Session.ID()
	}

	if s.metrics != nil {
		s.metrics.MCPWaitActive.Inc()
		defer s.metrics.MCPWaitActive.Dec()
	}
	out, tables, outcome, err := s.waitForChange(ctx, key, sessionID, in)
	dur := time.Since(start)
	if s.metrics != nil {
		s.metrics.MCPWaitCallsTotal.WithLabelValues(outcome).Inc()
		s.metrics.MCPWaitDuration.Observe(dur.Seconds())
	}
	params := []string{}
	if strings.TrimSpace(in.SubscriptionID) != "" {
		params = append(params, "subscription_id")
	}
	if len(in.Tables) > 0 {
		params = append(params, "tables")
	}
	if len(in.Operations) > 0 {
		params = append(params, "operations")
	}
	if strings.TrimSpace(in.Where) != "" {
		params = append(params, "where")
	}
	s.RecordToolCall(keyName, toolWaitForChange, params, tables, outcome, dur)
	if err != nil {
		return nil, waitForChangeOutput{}, err
	}
	return nil, out, nil
}

func (s *Server) waitForChange(ctx context.Context, key *ResolvedKey, sessionID string, in waitForChangeInput) (waitForChangeOutput, []string, string, error) {
	if key == nil {
		return waitForChangeOutput{}, nil, OutcomeError, fmt.Errorf("unauthenticated")
	}
	timeout := defaultWaitTimeout
	if in.TimeoutMS > 0 {
		timeout = time.Duration(in.TimeoutMS) * time.Millisecond
	}
	if timeout > maxWaitTimeout {
		timeout = maxWaitTimeout
	}
	maxEvents := in.MaxEvents
	if maxEvents <= 0 {
		maxEvents = defaultWaitMax
	}
	if maxEvents > maxWaitMax {
		maxEvents = maxWaitMax
	}

	var sub *subscription
	id := strings.TrimSpace(in.SubscriptionID)
	if id == "" {
		// Reuse a session subscription with the same filter, or create one.
		sub = s.findReusableSubscription(key, sessionID, in)
		if sub == nil {
			out, tables, outcome, err := s.subscribeToChanges(key, sessionID, subscribeInput{
				Tables: in.Tables, Operations: in.Operations, Where: in.Where,
			})
			if err != nil {
				return waitForChangeOutput{}, tables, outcome, err
			}
			id = out.SubscriptionID
			s.subsMu.RLock()
			sub = s.subs[id]
			s.subsMu.RUnlock()
			if sub == nil {
				return waitForChangeOutput{}, tables, OutcomeError, fmt.Errorf("subscription disappear after create")
			}
		} else {
			id = sub.id
		}
	} else {
		s.subsMu.RLock()
		sub = s.subs[id]
		s.subsMu.RUnlock()
		if sub == nil {
			return waitForChangeOutput{}, nil, OutcomeError, fmt.Errorf("subscription not found")
		}
		if sub.keyName != key.Name {
			return waitForChangeOutput{}, nil, OutcomeDenied, fmt.Errorf("subscription not found")
		}
	}
	if !sub.waiting.CompareAndSwap(false, true) {
		return waitForChangeOutput{}, sub.match.Tables, OutcomeError, fmt.Errorf("another wait_for_change is already active on subscription %s", id)
	}
	defer sub.waiting.Store(false)

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		events, dropped, remaining := sub.drain(maxEvents)
		if len(events) > 0 {
			return waitForChangeOutput{
				SubscriptionID: id,
				Events:         eventsToMaps(events),
				Dropped:        dropped,
				Remaining:      remaining,
				TimedOut:       false,
			}, sub.match.Tables, OutcomeOK, nil
		}
		select {
		case <-ctx.Done():
			return waitForChangeOutput{}, sub.match.Tables, OutcomeError, ctx.Err()
		case <-timer.C:
			// Final drain to avoid losing an event that raced the timer.
			events, dropped, remaining = sub.drain(maxEvents)
			out := waitForChangeOutput{
				SubscriptionID: id,
				Events:         eventsToMaps(events),
				Dropped:        dropped,
				Remaining:      remaining,
				TimedOut:       len(events) == 0,
			}
			outcome := OutcomeOK
			if len(events) == 0 {
				outcome = OutcomeTimeout
			}
			return out, sub.match.Tables, outcome, nil
		case <-sub.notify:
			// Loop and drain.
		}
	}
}

func (s *Server) findReusableSubscription(key *ResolvedKey, sessionID string, in waitForChangeInput) *subscription {
	s.subsMu.RLock()
	defer s.subsMu.RUnlock()
	for _, sub := range s.subs {
		if sub.keyName != key.Name {
			continue
		}
		if sessionID != "" && sub.sessionID != "" && sub.sessionID != sessionID {
			continue
		}
		if equalStrings(sub.match.Tables, in.Tables) && equalStrings(sub.match.Operations, in.Operations) && strings.TrimSpace(sub.match.Where) == strings.TrimSpace(in.Where) {
			return sub
		}
	}
	return nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func eventsToMaps(events []*event.ChangeEvent) []map[string]any {
	out := make([]map[string]any, 0, len(events))
	for _, ev := range events {
		if ev == nil {
			continue
		}
		b, err := json.Marshal(ev)
		if err != nil {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			continue
		}
		out = append(out, m)
	}
	return out
}

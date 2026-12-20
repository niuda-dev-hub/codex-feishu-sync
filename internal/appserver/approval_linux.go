package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"time"
)

const (
	CommandApproval     = "item/commandExecution/requestApproval"
	FileApproval        = "item/fileChange/requestApproval"
	PermissionsApproval = "item/permissions/requestApproval"
)

// Approval is an immutable snapshot. Decisions are constructed from the
// original server request, never from fields supplied by the chat client.
type Approval struct {
	ThreadID, TurnID, ItemID, Reason, Command, CWD, GrantRoot, EnvironmentID string
	StartedAtMs                                                              int64
	Kind, NetworkApprovalContext, AdditionalPermissions, Permissions         json.RawMessage
	AvailableDecisions                                                       []json.RawMessage
	Method                                                                   string          `json:"-"`
	Changes                                                                  json.RawMessage `json:"-"`
	Expires                                                                  time.Time       `json:"-"`
	requestID                                                                string
}

func (a *Approval) Allows(decision string) bool {
	switch a.Method {
	case PermissionsApproval, FileApproval:
		return decision == "accept" || decision == "decline"
	case CommandApproval:
		if decision != "accept" && decision != "decline" && decision != "cancel" {
			return false
		}
		if a.AvailableDecisions == nil {
			return decision != "cancel"
		}
		for _, d := range a.AvailableDecisions {
			if string(d) == strconv.Quote(decision) {
				return true
			}
		}
	}
	return false
}

type approvalBook struct {
	mu           sync.Mutex
	thread, turn string
	pending      map[string]*Approval
	files        map[string]json.RawMessage
	wake         chan struct{}
}

func newApprovalBook(id string) *approvalBook {
	return &approvalBook{thread: id, pending: map[string]*Approval{}, files: map[string]json.RawMessage{}, wake: make(chan struct{}, 1)}
}

func rpcKey(id json.RawMessage) string {
	var n int64
	if len(id) == 0 || string(id) == "null" {
		return ""
	}
	if id[0] == '"' {
		var s string
		if json.Unmarshal(id, &s) != nil || s == "" {
			return ""
		}
		b, _ := json.Marshal(s)
		return string(b)
	}
	if json.Unmarshal(id, &n) != nil {
		return ""
	}
	return strconv.FormatInt(n, 10)
}

func (b *approvalBook) observe(m rpcMessage) {
	if b == nil {
		return
	}
	switch m.Method {
	case CommandApproval, FileApproval, PermissionsApproval, "serverRequest/resolved", "turn/completed", "item/started":
	default:
		return
	}
	var p struct {
		ThreadID, TurnID string
		RequestID        json.RawMessage
		Turn             struct{ ID string }
		Item             struct {
			ID, Type string
			Changes  json.RawMessage
		}
	}
	if json.Unmarshal(m.Params, &p) != nil || p.ThreadID != b.thread {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch m.Method {
	case "serverRequest/resolved":
		if len(m.ID) != 0 {
			return
		}
		delete(b.pending, rpcKey(p.RequestID))
	case "turn/completed":
		if len(m.ID) != 0 {
			return
		}
		for k, a := range b.pending {
			if a.TurnID == p.Turn.ID {
				delete(b.pending, k)
			}
		}
	case "item/started":
		if p.Item.Type == "fileChange" && len(p.Item.Changes) <= 4000 && len(b.files) < 16 {
			b.files[p.TurnID+"\x00"+p.Item.ID] = p.Item.Changes
		}
		return
	default:
		k := rpcKey(m.ID)
		var a Approval
		if k == "" || len(b.pending) >= 32 || len(m.Params) > 128<<10 || json.Unmarshal(m.Params, &a) != nil || a.TurnID == "" || a.ItemID == "" || a.StartedAtMs <= 0 {
			return
		}
		if b.pending[k] != nil {
			return
		}
		a.requestID = k
		a.Method = m.Method
		a.Expires = time.UnixMilli(a.StartedAtMs).Add(5 * time.Minute)
		if a.Expires.After(time.Now().Add(5 * time.Minute)) {
			a.Expires = time.Now().Add(5 * time.Minute)
		}
		if m.Method == FileApproval {
			a.Changes = b.files[p.TurnID+"\x00"+a.ItemID]
		}
		b.pending[k] = &a
	}
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// FollowApprovals is only used after a successful turn/start on this socket.
// An already loaded desktop thread needs a subscription to receive requests.
func (s *Session) FollowApprovals(ctx context.Context, turn string) error {
	b := s.approvals
	if b == nil || turn == "" || turn != s.submitted {
		return ErrUnavailable
	}
	if !s.subscribed {
		// turn/start can be acknowledged before thread/read shows active.
		// Never attempt to resume an idle or unloaded thread for approvals.
		wait, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer cancel()
		for {
			status, err := s.Status(wait)
			if err != nil || (status != "active" && status != "idle") {
				return ErrUnavailable
			}
			if status == "active" {
				break
			}
			select {
			case <-wait.Done():
				return ErrUnavailable
			case <-time.After(75 * time.Millisecond):
			}
		}
		raw, err := s.call(ctx, "thread/resume", map[string]any{"threadId": s.id, "excludeTurns": true})
		var r struct {
			Thread Thread
			CWD    string
		}
		if err != nil || json.Unmarshal(raw, &r) != nil || r.Thread.ID != s.id || r.CWD != s.sharedCWD || r.Thread.CWD != s.sharedCWD {
			return ErrUnavailable
		}
		s.subscribed = true
	}
	b.mu.Lock()
	b.turn = turn
	b.mu.Unlock()
	select {
	case b.wake <- struct{}{}:
	default:
	}
	return nil
}

func (s *Session) ApprovalUpdates() <-chan struct{} {
	if s == nil || s.approvals == nil {
		return nil
	}
	return s.approvals.wake
}

func (s *Session) Approvals(turn string) []*Approval {
	if s == nil || s.approvals == nil || turn == "" {
		return nil
	}
	select {
	case <-s.Done():
		return nil
	default:
	}
	b := s.approvals
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []*Approval
	for _, a := range b.pending {
		if a.TurnID == turn && turn == b.turn {
			out = append(out, a)
		}
	}
	return out
}

// Serialize the final liveness check and response with incoming resolutions.
// A failed write has an unknown outcome and must never be retried.
func (s *Session) Decide(a *Approval, decision string) error {
	b := s.approvals
	if b == nil || a == nil || !a.Allows(decision) {
		return ErrUnavailable
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pending[a.requestID] != a || a.ThreadID != s.id || a.TurnID != b.turn || !time.Now().Before(a.Expires) {
		return ErrUnavailable
	}
	select {
	case <-s.Done():
		return ErrUnavailable
	default:
	}
	result := map[string]any{"decision": decision}
	if a.Method == PermissionsApproval {
		result = map[string]any{"scope": "turn", "permissions": map[string]any{}}
		if decision == "accept" {
			if len(a.Permissions) == 0 || a.Permissions[0] != '{' {
				return ErrUnavailable
			}
			result["permissions"] = a.Permissions
		}
	}
	raw, err := json.Marshal(map[string]any{"id": json.RawMessage(a.requestID), "result": result})
	if err != nil {
		return err
	}
	delete(b.pending, a.requestID)
	s.client.writeMu.Lock()
	defer s.client.writeMu.Unlock()
	sock, ok := s.client.stdin.(sessionSocket)
	if !ok || sock.mode != sharedAccess {
		return errors.New("not a shared socket")
	}
	_, err = writeFrame(sock.Conn, raw)
	return err
}

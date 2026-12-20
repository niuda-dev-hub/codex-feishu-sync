package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeApprovalSocket struct {
	active    []*appserver.Approval
	decisions []string
}

func (s *fakeApprovalSocket) Approvals(string) []*appserver.Approval { return s.active }
func (s *fakeApprovalSocket) Decide(a *appserver.Approval, decision string) error {
	s.decisions = append(s.decisions, decision)
	s.active = nil
	return nil
}

func TestPrivateApprovals(t *testing.T) {
	for _, mode := range []string{"owner", "desktop", "expired", "off", "disconnect"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			j, err := openJournal(filepath.Join(base, "private"), binding{"app", "private", "owner", "private"})
			if err != nil {
				t.Fatal(err)
			}
			defer j.lock.Close()
			h := &privateHistory{Current: 1, Threads: []privateThread{{ID: "t"}}, Shared: map[string]appserver.Entry{"t": {ID: "t", CWD: base, Status: "active"}}}
			j.Private = h
			j.AwaitTurn = "ours"
			a := &appserver.Approval{ThreadID: "t", TurnID: "ours", Method: appserver.CommandApproval, Command: "echo example", CWD: base, Expires: time.Now().Add(time.Minute)}
			s := &fakeApprovalSocket{active: []*appserver.Approval{a, {ThreadID: "t", TurnID: "other", Expires: a.Expires}}}
			var sends, edits int
			d := approvalDesk{cards: map[*appserver.Approval]*approvalCard{}, write: func(_ context.Context, key, id, body string) (string, error) {
				if !json.Valid([]byte(body)) {
					t.Fatal("bad card")
				}
				if id == "" {
					sends++
					if !strings.Contains(body, "confirm") || !strings.Contains(body, "echo example") || strings.Contains(body, "acceptForSession") {
						t.Fatal("missing or unsafe decision")
					}
				} else {
					edits++
					if id != "card" || strings.Contains(body, "approval_action") {
						t.Fatal("live button")
					}
				}
				return "card", nil
			}}
			ctx := t.Context()
			if err := d.sync(ctx, j, s); err != nil || sends != 0 {
				t.Fatal("must opt in")
			}
			j.privateCommand("/approvals on")
			if err := d.sync(ctx, j, s); err != nil || sends != 1 {
				t.Fatal(err)
			}
			var token string
			for k, v := range d.cards[a].choices {
				if v == "accept" {
					token = k
				}
			}
			m := incoming{Type: cardEvent, EventID: "event", ID: "wrong", CardOperator: "owner", ActionTag: "button", Timestamp: "1000", ActionValue: fmt.Sprintf(`{"approval_action":"%s"}`, token)}
			click := func() {
				if handled, err := d.click(ctx, j, &lark{binding: j.Binding}, s, m, 1); err != nil || !handled {
					t.Fatal(err)
				}
			}
			click()
			m.ID = "card"
			m.CardOperator = "other"
			click()
			if len(s.decisions) != 0 {
				t.Fatal("unauthorized")
			}
			m.CardOperator = "owner"
			switch mode {
			case "desktop":
				s.active = nil
			case "expired":
				a.Expires = time.Now().Add(-time.Second)
			case "off":
				j.privateCommand("/approvals off")
			case "disconnect":
				if err := d.sync(ctx, j, nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := d.sync(ctx, j, s); err != nil {
				t.Fatal(err)
			}
			click()
			click()
			if (mode == "owner") != (len(s.decisions) == 1) || edits != 1 || len(h.Approval.Open) != 0 {
				t.Fatal(s.decisions, edits)
			}
			if len(h.Approval.Log) < 2 {
				t.Fatal("audit")
			}
		})
	}
}

func TestIncompleteApprovalHidden(t *testing.T) {
	for _, a := range []*appserver.Approval{
		{Method: appserver.CommandApproval, Command: "echo SECRET=example", CWD: "/test"},
		{Method: appserver.CommandApproval, Command: strings.Repeat("x", 4000), CWD: "/test"},
		{Method: appserver.CommandApproval, Command: "send", Kind: json.RawMessage(`"writeStdin"`), CWD: "/test"},
		{Method: appserver.FileApproval, GrantRoot: "/test"},
		{Method: appserver.PermissionsApproval, CWD: "/test"},
	} {
		body, err := approvalView(a, &approvalCard{})
		if err != nil || strings.Contains(body, "approval_action") || strings.Contains(body, "SECRET") {
			t.Fatal("incomplete scope offered")
		}
	}
}

func TestApprovalDetails(t *testing.T) {
	for _, a := range []*appserver.Approval{
		{Method: appserver.FileApproval, GrantRoot: "/test", Changes: json.RawMessage(`[{"path":"/test/a","diff":"+line","kind":{"type":"add"}}]`)},
		{Method: appserver.PermissionsApproval, CWD: "/test", Permissions: json.RawMessage(`{"network":{"enabled":true},"fileSystem":{"read":["/test"]}}`)},
	} {
		c := &approvalCard{}
		body, err := approvalView(a, c)
		if err != nil || len(c.choices) != 2 || !strings.Contains(body, "/test") || strings.Contains(body, "acceptForSession") {
			t.Fatal("scope missing")
		}
	}
}

func TestApprovalOptIn(t *testing.T) {
	j := journal{snapshot: snapshot{Private: &privateHistory{Current: 1, Threads: []privateThread{{ID: "private"}, {ID: "shared"}}, Shared: map[string]appserver.Entry{"shared": {ID: "shared"}}}}}
	j.privateCommand("/approvals on")
	if j.Private.Approval.EnabledThread != "" {
		t.Fatal("enabled for independent thread")
	}
	j.privateCommand("/use 2")
	j.privateCommand("/approvals on")
	if j.Private.Approval.EnabledThread != "shared" {
		t.Fatal("not enabled")
	}
	j.privateCommand("/new")
	if j.Private.Approval.EnabledThread != "" {
		t.Fatal("survived switch")
	}
}

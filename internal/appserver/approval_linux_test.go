package appserver

import (
	"encoding/json"
	"github.com/gorilla/websocket"
	"testing"
	"time"
)

func TestApprovalIsolation(t *testing.T) {
	b := newApprovalBook("t")
	b.turn = "own"
	s := &Session{id: "t", approvals: b, client: &Client{done: make(chan struct{})}}
	request := func(thread, turn, id string) {
		data, _ := json.Marshal(map[string]any{"threadId": thread, "turnId": turn, "itemId": "item", "startedAtMs": time.Now().UnixMilli(), "availableDecisions": []string{"accept", "cancel"}})
		b.observe(rpcMessage{ID: json.RawMessage(id), Method: CommandApproval, Params: data})
	}
	request("other", "own", "1")
	request("t", "external", "2")
	request("t", "own", "3")
	list := s.Approvals("own")
	if len(list) != 1 || len(s.Approvals("external")) != 0 {
		t.Fatal("wrong turn or thread")
	}
	a := list[0]
	if a.Allows("decline") || a.Allows("acceptForSession") || !a.Allows("cancel") || !a.Allows("accept") {
		t.Fatal("invalid decisions")
	}
	resolve := func(raw string) {
		b.observe(rpcMessage{Method: "serverRequest/resolved", Params: json.RawMessage(raw)})
	}
	resolve(`{"threadId":"x","requestId":3}`)
	resolve(`{"threadId":"t","requestId":"3"}`)
	if len(s.Approvals("own")) != 1 {
		t.Fatal("unrelated resolution")
	}
	resolve(`{"threadId":"t","requestId":3}`)
	if len(s.Approvals("own")) != 0 || s.Decide(a, "accept") == nil {
		t.Fatal("late click")
	}
	request("t", "own", "3")
	if s.Decide(a, "accept") == nil {
		t.Fatal("reused request id")
	}
	b.observe(rpcMessage{Method: "turn/completed", Params: json.RawMessage(`{"threadId":"t","turn":{"id":"own"}}`)})
	if len(s.Approvals("own")) != 0 {
		t.Fatal("not closed")
	}
}

func TestApprovalWire(t *testing.T) {
	for _, method := range []string{CommandApproval, PermissionsApproval, FileApproval} {
		for _, decision := range []string{"decline", "accept"} {
			t.Run(method[5:10]+decision, func(t *testing.T) {
				received := make(chan rpcMessage, 1)
				path := mockObserver(t, func(ws *websocket.Conn) {
					data := map[string]any{"threadId": "t", "turnId": "own", "itemId": "item", "startedAtMs": time.Now().UnixMilli(), "permissions": map[string]any{"network": map[string]bool{"enabled": true}}}
					ws.WriteJSON(map[string]any{"id": "request-1", "method": method, "params": data})
					var r rpcMessage
					if ws.ReadJSON(&r) == nil {
						received <- r
					}
					ws.ReadMessage()
				})
				s, err := connect(t.Context(), path, "t", sharedAccess)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				s.approvals.mu.Lock()
				s.approvals.turn = "own"
				s.approvals.mu.Unlock()
				select {
				case <-s.ApprovalUpdates():
				case <-time.After(2 * time.Second):
					t.Fatal("no request")
				}
				a := s.Approvals("own")[0]
				if s.Decide(a, "acceptForSession") == nil {
					t.Fatal("session-wide grant")
				}
				if err := s.Decide(a, decision); err != nil {
					t.Fatal(err)
				}
				if s.Decide(a, decision) == nil {
					t.Fatal("duplicate response")
				}
				select {
				case r := <-received:
					if string(r.ID) != `"request-1"` {
						t.Fatal("id")
					}
					var result struct {
						Decision, Scope string
						Permissions     map[string]any
					}
					if json.Unmarshal(r.Result, &result) != nil {
						t.Fatal("response")
					}
					if method == PermissionsApproval {
						if result.Scope != "turn" || result.Permissions == nil || (len(result.Permissions) > 0) != (decision == "accept") {
							t.Fatal(result)
						}
					} else if result.Decision != decision {
						t.Fatal("wrong decision")
					}
				case <-time.After(2 * time.Second):
					t.Fatal("timeout")
				}
			})
		}
	}
}

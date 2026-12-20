package appserver

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestPrivateDeltas(t *testing.T) {
	s := Session{live: &liveOutput{thread: "thread", turn: "own"}}
	for _, e := range []struct{ method, thread, turn, text string }{
		{"item/agentMessage/delta", "thread", "own", "public"},
		{"item/reasoning/textDelta", "thread", "own", "hidden"},
		{"item/agentMessage/delta", "thread", "other", "foreign"},
		{"item/agentMessage/delta", "other", "own", "foreign"},
		{"item/agentMessage/delta", "thread", "own", " reply"},
	} {
		params, _ := json.Marshal(map[string]string{"threadId": e.thread, "turnId": e.turn, "itemId": "id", "delta": e.text})
		s.live.observe(rpcMessage{Method: e.method, Params: params})
	}
	if s.LiveText("own") != "public reply" || s.LiveText("other") != "" {
		t.Fatal("unscoped stream")
	}
}
func TestPrivateOptionsWire(t *testing.T) {
	path := mockObserver(t, func(ws *websocket.Conn) {
		expectRPC(t, ws, "thread/start", `{"thread":{"id":"dm"}}`)
		raw := expectRPC(t, ws, "turn/start", `{"turn":{"id":"own"}}`)
		var req struct {
			ThreadID, Model, Effort, ApprovalPolicy string
			Input                                   []struct{ Type, URL, Text string }
			SandboxPolicy                           struct {
				Type          string
				NetworkAccess bool
			}
		}
		if json.Unmarshal([]byte(raw), &req) != nil || req.ThreadID != "dm" || req.Model != "m" || req.Effort != "high" || req.ApprovalPolicy != "never" || req.SandboxPolicy.Type != "readOnly" || req.SandboxPolicy.NetworkAccess || len(req.Input) != 3 || req.Input[1].Type != "image" || req.Input[2].Type != "text" {
			t.Error("wrong payload or policy")
		}
		ws.ReadMessage()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	s, _, err := OpenPrivate(ctx, path, "", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.SubmitWith(ctx, "read", TurnOptions{Images: []string{"https://invalid"}}); err == nil {
		t.Fatal("external URL")
	}
	id, err := s.SubmitWith(ctx, "read", TurnOptions{Images: []string{"data:image/png;base64,AA=="}, FileText: "doc", Model: "m", Effort: "high"})
	if err != nil || id != "own" {
		t.Fatal("submission", err)
	}
}

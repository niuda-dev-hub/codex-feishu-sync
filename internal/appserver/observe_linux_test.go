package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestObserverBlocksWrites(t *testing.T) {
	for _, data := range []string{`{"method":"thread/resume"}`, `{"method":"turn/start"}`, `{"method":"turn/interrupt"}`, `{"id":1,"result":{}}`, `{"id":1,"error":{}}`} {
		if _, err := (observerSocket{}).Write([]byte(data)); err == nil {
			t.Fatalf("allowed %s", data)
		}
	}
}

func TestObserverRejectsSharedSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := os.Chmod(path, 0660); err != nil {
		t.Fatal(err)
	}
	if c, err := dialLocal(t.Context(), path); err == nil {
		c.Close()
		t.Fatal("shared socket accepted")
	}
}

func mockObserver(t *testing.T, run func(*websocket.Conn)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		l.Close()
		t.Fatal(err)
	}
	done := make(chan struct{})
	server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		u := websocket.Upgrader{}
		ws, err := u.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		ws.SetReadDeadline(time.Now().Add(2 * time.Second))
		expectRPC(t, ws, "initialize", `{}`)
		expectRPC(t, ws, "initialized", "")
		run(ws)
	})}
	go server.Serve(l)
	t.Cleanup(func() {
		server.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("mock did not finish")
		}
	})
	return path
}

func expectRPC(t *testing.T, ws *websocket.Conn, method, result string) string {
	t.Helper()
	var msg rpcMessage
	if err := ws.ReadJSON(&msg); err != nil {
		t.Error(err)
		return ""
	}
	if msg.Method != method {
		t.Errorf("expected %s, got %s", method, msg.Method)
	}
	if result != "" {
		if err := ws.WriteJSON(rpcMessage{ID: msg.ID, Result: json.RawMessage(result)}); err != nil {
			t.Error(err)
		}
	}
	return string(msg.Params)
}

func TestObserverList(t *testing.T) {
	path := mockObserver(t, func(ws *websocket.Conn) {
		p := expectRPC(t, ws, "thread/list", `{"data":[{"id":"a","source":"cli","preview":"private","status":{"type":"idle"}}],"nextCursor":"next"}`)
		var params struct {
			UseStateDbOnly bool
			Cursor         string
		}
		if json.Unmarshal([]byte(p), &params) != nil || !params.UseStateDbOnly {
			t.Error(p)
		}
		p = expectRPC(t, ws, "thread/list", `{"data":[]}`)
		if json.Unmarshal([]byte(p), &params) != nil || params.Cursor != "next" {
			t.Error(p)
		}
		// Keep the socket open until the observer disconnects.
		if _, _, err := ws.ReadMessage(); err == nil {
			t.Error("unexpected request")
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var got []ThreadSummary
	err := Observe(ctx, path, "", func(item ThreadSummary) error { got = append(got, item); return nil })
	if err != nil || !reflect.DeepEqual(got, []ThreadSummary{{"a", "cli", "idle"}}) {
		t.Fatal(got, err)
	}
}

func TestObserverWatch(t *testing.T) {
	path := mockObserver(t, func(ws *websocket.Conn) {
		p := expectRPC(t, ws, "thread/read", `{"thread":{"id":"a","status":{"type":"idle"}}}`)
		if p != `{"includeTurns":false,"threadId":"a"}` {
			t.Error(p)
		}
		for _, msg := range []string{
			`{"id":4,"method":"item/commandExecution/requestApproval"}`,
			`{"method":"thread/status/changed","params":{"threadId":"a"}}`,
		} {
			if err := ws.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
				t.Error(err)
			}
		}
		expectRPC(t, ws, "thread/read", `{"thread":{"id":"a","status":{"type":"active"}}}`)
		if _, _, err := ws.ReadMessage(); err == nil {
			t.Error("unexpected request")
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var got []string
	err := Observe(ctx, path, "a", func(item ThreadSummary) error {
		got = append(got, item.Status)
		if len(got) == 2 {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(got, []string{"idle", "active"}) {
		t.Fatal(got, err)
	}
}

func TestObserverDisconnect(t *testing.T) {
	path := mockObserver(t, func(ws *websocket.Conn) { expectRPC(t, ws, "thread/read", "") })
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err := Observe(ctx, path, "a", func(ThreadSummary) error { t.Fatal("unexpected output"); return nil })
	if err == nil || ctx.Err() != nil {
		t.Fatal("expected prompt disconnect", err)
	}
}

func TestBoundSession(t *testing.T) {
	path := mockObserver(t, func(ws *websocket.Conn) {
		expectRPC(t, ws, "thread/read", `{"thread":{"id":"a","status":{"type":"idle"}}}`)
		expectRPC(t, ws, "thread/turns/list", `{"data":[{"id":"old","status":"completed","items":[]}]}`)
		ws.WriteMessage(websocket.TextMessage, []byte(`{"id":101,"method":"item/commandExecution/requestApproval"}`))
		p := expectRPC(t, ws, "turn/start", `{"turn":{"id":"new"}}`)
		var params struct {
			ThreadID string
			Input    []struct{ Text string }
		}
		if json.Unmarshal([]byte(p), &params) != nil || params.ThreadID != "a" || len(params.Input) != 1 || params.Input[0].Text != "hello" {
			t.Error("wrong request")
		}
		if _, _, err := ws.ReadMessage(); err == nil {
			t.Error("unexpected write")
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	s, err := ConnectSession(ctx, path, "a")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if status, err := s.Status(ctx); err != nil || status != "idle" {
		t.Fatal(err)
	}
	if turns, _, err := s.Page(ctx, ""); err != nil || len(turns) != 1 || turns[0].ID != "old" {
		t.Fatal(err)
	}
	if _, err := s.client.StartTurn(ctx, "b", "no"); err == nil {
		t.Fatal("wrong thread allowed")
	}
	if err := s.client.InterruptTurn(ctx, "a", "old"); err == nil {
		t.Fatal("interrupt allowed")
	}
	if id, err := s.Submit(ctx, "hello"); err != nil || id != "new" {
		t.Fatal(id, err)
	}
}

func TestPrivateSession(t *testing.T) {
	path := mockObserver(t, func(ws *websocket.Conn) {
		start := expectRPC(t, ws, "thread/start", `{"thread":{"id":"new"}}`)
		var cfg struct {
			Sandbox        string
			ApprovalPolicy string
		}
		if json.Unmarshal([]byte(start), &cfg) != nil || cfg.Sandbox != "read-only" || cfg.ApprovalPolicy != "never" {
			t.Error("wrong policy")
		}
		p := expectRPC(t, ws, "turn/start", `{"turn":{"id":"one"}}`)
		var params struct {
			ThreadID      string
			SandboxPolicy struct {
				Type          string
				NetworkAccess bool
			}
		}
		if json.Unmarshal([]byte(p), &params) != nil || params.ThreadID != "new" || params.SandboxPolicy.Type != "readOnly" || params.SandboxPolicy.NetworkAccess {
			t.Error("wrong turn policy")
		}
		ws.ReadMessage()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	s, id, err := OpenPrivate(ctx, path, "", t.TempDir())
	if err != nil || id != "new" {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.client.StartTurn(ctx, "other", "test"); err == nil {
		t.Fatal("cross-thread write")
	}
	if _, err = s.Submit(ctx, "test"); err != nil {
		t.Fatal(err)
	}
}

func TestReconnectLoadedPrivateSession(t *testing.T) {
	path := mockObserver(t, func(ws *websocket.Conn) {
		expectRPC(t, ws, "thread/read", `{"thread":{"id":"fresh","status":{"type":"idle"}}}`)
		expectRPC(t, ws, "turn/start", `{"turn":{"id":"one"}}`)
		ws.ReadMessage()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	s, id, err := OpenPrivate(ctx, path, "fresh", t.TempDir())
	if err != nil || id != "fresh" {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Submit(ctx, "test"); err != nil {
		t.Fatal(err)
	}
}

func TestPrivateInterruptScope(t *testing.T) {
	path := mockObserver(t, func(ws *websocket.Conn) {
		expectRPC(t, ws, "thread/start", `{"thread":{"id":"dm"}}`)
		expectRPC(t, ws, "turn/start", `{"turn":{"id":"own"}}`)
		for _, id := range []string{"desktop", "own"} {
			expectRPC(t, ws, "thread/read", `{"thread":{"id":"dm","status":{"type":"active"}}}`)
			expectRPC(t, ws, "thread/turns/list", `{"data":[{"id":"`+id+`","status":"inProgress"}]}`)
		}
		got := expectRPC(t, ws, "turn/interrupt", "{}")
		var p struct{ ThreadID, TurnID string }
		if json.Unmarshal([]byte(got), &p) != nil || p.ThreadID != "dm" || p.TurnID != "own" {
			t.Error("wrong target")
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
	if _, err = s.Submit(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	if s.client.InterruptTurn(ctx, "dm", "own") == nil || s.InterruptSubmitted(ctx, "other", "own") == nil || s.InterruptSubmitted(ctx, "dm", "other") == nil {
		t.Fatal("unbound interrupt")
	}
	if s.InterruptSubmitted(ctx, "dm", "own") == nil {
		t.Fatal("newer desktop turn")
	}
	if err = s.InterruptSubmitted(ctx, "dm", "own"); err != nil {
		t.Fatal(err)
	}
	if s.client.InterruptTurn(ctx, "dm", "own") == nil {
		t.Fatal("transport stayed open")
	}
}

package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Exercise the real CLI subprocess contract and socket loop without a tenant.
// Drop the first connection after initialization, then deliver the same event twice.
func TestReconnectAndRelay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "socket")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	var starts, connections atomic.Int32
	ready := filepath.Join(dir, "ready")
	delivered := filepath.Join(dir, "sent")
	server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := websocket.Upgrader{}
		ws, err := u.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		n := connections.Add(1)
		for {
			var m struct {
				ID     int
				Method string
				Params struct {
					ThreadID string
					Input    []struct{ Text string }
				}
			}
			if ws.ReadJSON(&m) != nil {
				return
			}
			if m.Method == "initialized" {
				continue
			}
			if m.Method != "initialize" && m.Params.ThreadID != "test" {
				t.Error("unbound method")
				return
			}
			result := `{}`
			switch m.Method {
			case "initialize":
			case "thread/read":
				if n == 1 {
					return
				}
				result = `{"thread":{"id":"test","status":{"type":"idle"}}}`
			case "thread/turns/list":
				if starts.Load() == 0 {
					result = `{"data":[{"id":"base","status":"completed"}]}`
					os.WriteFile(ready, nil, 0600)
				} else {
					result = `{"data":[{"id":"turn","status":"completed","items":[{"type":"agentMessage","text":"OK"}]},{"id":"base","status":"completed"}]}`
				}
			case "turn/start":
				if len(m.Params.Input) != 1 || m.Params.Input[0].Text != "ping" {
					t.Error("bad input")
				}
				starts.Add(1)
				result = `{"turn":{"id":"turn"}}`
			default:
				t.Errorf("unexpected %s", m.Method)
				return
			}
			if ws.WriteJSON(map[string]any{"id": m.ID, "result": json.RawMessage(result)}) != nil {
				return
			}
			if m.Method == "turn/start" {
				ws.WriteMessage(websocket.TextMessage, []byte(`{"method":"thread/status/changed","params":{"threadId":"test"}}`))
			}
		}
	})}
	go server.Serve(listener)
	defer server.Close()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("TEST_DIR", dir)
	script := `#!/bin/sh
if [ "$3" = whoami ];then echo '{"appId":"app"}';exit 0;fi
case "$4" in
consume)
 echo '[event] ready event_key=im.message.receive_v1' >&2
 while [ ! -f "$TEST_DIR/ready" ];do sleep .03;done
 for i in 1 2;do
 echo '{"type":"im.message.receive_v1","message_id":"om_1","sender_type":"user","sender_id":"owner","message_type":"post","content":"@Bot /codex ping","chat_type":"group","chat_id":"c","create_time":"9999999999999","mentions":[{"id":"bot","name":"Bot"}]}'
 done
 exec sleep 10;;
+chat-members-list)
 echo '{"ok":true,"data":{"users":[{"member_id":"owner"}],"bots":[{"app_id":"app","member_id":"bot"}]}}';;
+messages-send)
 cat >> "$TEST_DIR/sent"
 echo '{"ok":true}';;
*) exit 1;;
esac
`
	if err = os.WriteFile(filepath.Join(dir, "lark-cli"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	l := lark{binding: binding{"app", "c", "owner", "test"}, botID: "bot", profile: "test"}
	j, err := openJournal(filepath.Join(dir, "state"), l.binding)
	if err != nil {
		t.Fatal(err)
	}
	defer j.lock.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(delivered); err == nil {
				time.Sleep(100 * time.Millisecond)
				cancel()
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	if err = serve(ctx, path, j, &l); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(delivered)
	if err != nil || strings.Count(string(body), "Codex：OK") != 1 || starts.Load() != 1 || connections.Load() != 2 || j.Cursor != "turn" {
		t.Fatal(err, string(body), starts.Load(), connections.Load(), j.Cursor)
	}
}

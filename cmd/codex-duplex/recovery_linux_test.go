package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
)

// Exercise a persisted acknowledgement after the original socket disappeared.
// The server deliberately supports no write methods, including thread/resume.
func TestReplyRecovery(t *testing.T) {
	for _, status := range []string{"active", "notLoaded", "idle"} {
		t.Run(status, func(t *testing.T) {
			base := t.TempDir()
			path := filepath.Join(base, "s")
			listener, err := net.Listen("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.Chmod(path, 0600); err != nil {
				t.Fatal(err)
			}
			row := map[string]any{"id": "original", "cwd": base, "source": "cli", "status": map[string]string{"type": status}}
			server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				u := websocket.Upgrader{}
				ws, err := u.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer ws.Close()
				for {
					var req struct {
						ID     int
						Method string
						Params struct{ ThreadID string }
					}
					if ws.ReadJSON(&req) != nil {
						return
					}
					result := map[string]any{}
					switch req.Method {
					case "initialize":
					case "initialized":
						continue
					case "thread/list":
						result["data"] = []any{row}
					case "thread/read", "thread/turns/list":
						if req.Params.ThreadID != "original" {
							t.Error("wrong target")
							return
						}
						if req.Method == "thread/read" {
							result["thread"] = row
						} else {
							result["data"] = []appserver.Turn{
								{ID: "desktop", Status: "completed", Items: []map[string]any{{"type": "agentMessage", "text": "external"}}},
								{ID: "accepted", Status: "completed", Items: []map[string]any{{"type": "agentMessage", "text": "answer"}}},
							}
						}
					default:
						t.Errorf("unexpected method %s", req.Method)
						return
					}
					if ws.WriteJSON(map[string]any{"id": req.ID, "result": result}) != nil {
						return
					}
				}
			})}
			go server.Serve(listener)
			defer server.Close()
			dir := filepath.Join(base, "private")
			b := binding{"app", "private", "owner", "private"}
			j, err := openJournal(dir, b)
			if err != nil {
				t.Fatal(err)
			}
			j.Initialized = true
			j.Private = &privateHistory{Current: 1, Threads: []privateThread{{ID: "original"}}}
			if status != "idle" {
				j.Private.Shared = map[string]appserver.Entry{"original": {ID: "original", CWD: base, Status: status}}
			}
			j.AwaitTurn = "accepted"
			if err = j.enqueue(request{"next", "later"}); err != nil {
				t.Fatal(err)
			}
			j.lock.Close()
			var sentKey string
			for attempt := 0; attempt < 2; attempt++ {
				j, err = openJournal(dir, b)
				if err != nil {
					t.Fatal(err)
				}
				if j.AwaitTurn != "accepted" {
					t.Fatal("missing acknowledgement")
				}
				s, err := j.openReplyReader(t.Context(), path, base)
				if err != nil {
					t.Fatal(err)
				}
				called := false
				err = j.sync(t.Context(), s, func(_ context.Context, key, body string) error {
					called = true
					if !strings.Contains(body, "answer") || strings.Contains(body, "external") {
						t.Fatal("wrong reply")
					}
					if attempt == 0 {
						sentKey = key
						return errors.New("unconfirmed delivery")
					}
					if sentKey != key {
						t.Error("unstable delivery key")
					}
					return nil
				})
				s.Close()
				j.lock.Close()
				if !called || len(j.Queue) != 1 || j.Pending != "" {
					t.Fatal("lost reply or submitted next task")
				}
				if attempt == 0 && (err == nil || j.AwaitTurn != "accepted") {
					t.Fatal("lost confirmation")
				}
				if attempt == 1 && (err != nil || j.AwaitTurn != "" || j.Cursor != "accepted") {
					t.Fatal("failed recovery", err)
				}
			}
		})
	}
}

func TestNoRecoveryOfUncertainSubmission(t *testing.T) {
	j := journal{snapshot: snapshot{Pending: "unknown", Private: &privateHistory{Current: 1, Threads: []privateThread{{ID: "original"}}}}}
	if _, err := j.openReplyReader(t.Context(), "missing", "/"); !errors.Is(err, appserver.ErrUnavailable) {
		t.Fatal(err)
	}
}

func TestResumePrivateChunks(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	b := binding{"app", "private", "owner", "private"}
	j, err := openJournal(dir, b)
	if err != nil {
		t.Fatal(err)
	}
	j.Initialized = true
	j.Private = &privateHistory{}
	j.AwaitTurn = "accepted"
	item := map[string]any{"type": "agentMessage", "text": strings.Repeat("好", 6100)}
	s := &fakeSession{status: "idle", turns: []appserver.Turn{{ID: "accepted", Status: "completed", Items: []map[string]any{item}}}}
	var keys []string
	send := func(_ context.Context, key, body string) error {
		keys = append(keys, key)
		if len(keys) == 2 {
			return errors.New("timeout")
		}
		return nil
	}
	if j.sync(t.Context(), s, send) == nil {
		t.Fatal("missing failure")
	}
	j.lock.Close()
	j, err = openJournal(dir, b)
	if err != nil {
		t.Fatal(err)
	}
	defer j.lock.Close()
	if j.Private.Delivery == nil || j.Private.Delivery.Sent != 1 {
		t.Fatal("no checkpoint")
	}
	old := item["text"]
	item["text"] = "changed"
	if j.sync(t.Context(), s, send) == nil || len(keys) != 2 {
		t.Fatal("mixed replies")
	}
	item["text"] = old
	if err = j.sync(t.Context(), s, send); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 4 || keys[1] != keys[2] || keys[0] == keys[2] || keys[3] == keys[2] || j.Private.Delivery != nil || j.AwaitTurn != "" {
		t.Fatal("incorrect chunk resumption")
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
)

type fakeSession struct {
	turns     []appserver.Turn
	status    string
	submitted []string
	fail      bool
}

func (s *fakeSession) Status(context.Context) (string, error) { return s.status, nil }
func (s *fakeSession) Page(context.Context, string) ([]appserver.Turn, string, error) {
	return s.turns, "", nil
}
func (s *fakeSession) Submit(_ context.Context, text string) (string, error) {
	s.submitted = append(s.submitted, text)
	if s.fail {
		return "", errors.New("disconnected")
	}
	return "new", nil
}

func TestRoute(t *testing.T) {
	l := lark{binding: binding{Chat: "c", Owner: "u", App: "app"}, botID: "bot"}
	var m incoming
	if err := json.Unmarshal([]byte(`{"type":"im.message.receive_v1","message_id":"m","chat_id":"c","chat_type":"group","sender_id":"u","sender_type":"user","message_type":"text","content":"@Bot /codex hello","mentions":[{"id":"bot","name":"Bot"}],"create_time":"1200"}`), &m); err != nil {
		t.Fatal(err)
	}
	if req, ok := l.parse(m, 1100); !ok || req.Text != "hello" {
		t.Fatal(req)
	}
	for _, change := range []func(*incoming){
		func(m *incoming) { m.Chat = "other" }, func(m *incoming) { m.Sender = "other" }, func(m *incoming) { m.SenderType = "bot" }, func(m *incoming) { m.Created = "1" }, func(m *incoming) { m.Content = "/interrupt now" }, func(m *incoming) { m.Content = "/codex /interrupt now" }, func(m *incoming) { m.Content = "hello" }, func(m *incoming) { m.Kind = "interactive" },
	} {
		bad := m
		change(&bad)
		if _, ok := l.parse(bad, 1100); ok {
			t.Fatal(bad)
		}
	}
}

func TestDurableDelivery(t *testing.T) {
	for _, fail := range []bool{true, false} {
		dir := filepath.Join(t.TempDir(), "journal")
		b := binding{"app", "chat", "user", "thread"}
		j, err := openJournal(dir, b)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = openJournal(dir, b); err == nil {
			t.Fatal("concurrent writer")
		}
		ctx := t.Context()
		s := &fakeSession{turns: []appserver.Turn{{ID: "old", Status: "completed"}}, status: "idle", fail: fail}
		var sent []string
		send := func(_ context.Context, key, text string) error { sent = append(sent, text); return nil }
		step := func() {
			t.Helper()
			if err := j.sync(ctx, s, send); err != nil {
				t.Fatal(err)
			}
		}
		step()
		if len(sent) != 0 {
			t.Fatal("baseline leaked")
		}
		j.Queue = []request{{"id", "private text"}, {"id2", "next"}}
		j.Seen["id"] = true
		s.status = "active"
		step()
		if len(s.submitted) > 0 {
			t.Fatal("submitted while busy")
		}
		s.status = "idle"
		if err := j.sync(ctx, s, send); (err != nil) != fail {
			t.Fatal(err)
		}
		j.lock.Close()
		raw, err := os.ReadFile(filepath.Join(dir, "state"))
		if err != nil || bytes.Contains(raw, []byte("private text")) {
			t.Fatal("queue not encrypted")
		}
		other := b
		other.Chat = "other"
		if _, err = openJournal(dir, other); err == nil {
			t.Fatal("binding change accepted")
		}
		j, err = openJournal(dir, b)
		if err != nil {
			t.Fatal(err)
		}
		step()
		if len(s.submitted) != 1 || !j.Seen["id"] {
			t.Fatal("duplicate submission")
		}
		if fail {
			if j.Pending != "id" || len(j.Queue) != 2 {
				t.Fatal("uncertain message lost")
			}
		} else {
			turn := appserver.Turn{ID: "new", Status: "interrupted", Items: []map[string]any{
				{"type": "reasoning", "text": "private"}, {"type": "commandExecution", "aggregatedOutput": "private"},
				{"type": "userMessage", "content": []any{map[string]any{"type": "text", "text": "private"}}},
				{"type": "agentMessage", "text": "visible"},
			}}
			s.turns = append([]appserver.Turn{turn}, s.turns...)
			var key string
			if err = j.sync(ctx, s, func(_ context.Context, k, text string) error { key = k; return errors.New("timeout") }); err == nil || j.Cursor != "old" {
				t.Fatal("premature cursor")
			}
			send = func(_ context.Context, k, text string) error {
				if key != k {
					t.Fatal("key changed")
				}
				sent = append(sent, text)
				return nil
			}
			step()
			step()
			if len(sent) != 1 || strings.Contains(sent[0], "private") || !strings.Contains(sent[0], "visible") || j.Interrupted != "new" || len(s.submitted) != 1 {
				t.Fatal(sent, j.Interrupted)
			}
		}
		j.lock.Close()
	}
}

func TestPostAndRedelivery(t *testing.T) {
	b := binding{"app", "chat", "user", "thread"}
	l := lark{binding: b, botID: "bot"}
	var m incoming
	err := json.Unmarshal([]byte(`{"type":"im.message.receive_v1","message_id":"m","chat_id":"chat","chat_type":"group","sender_id":"user","sender_type":"user","message_type":"post","content":"@Bot /codex hello","mentions":[{"id":"app","name":"Bot"}],"create_time":"1200"}`), &m)
	if err != nil {
		t.Fatal(err)
	}
	req, ok := l.parse(m, 1100)
	if !ok || req.Text != "hello" {
		t.Fatal("post failed")
	}
	dir := filepath.Join(t.TempDir(), "test")
	for i := 0; i < 2; i++ {
		j, err := openJournal(dir, b)
		if err != nil {
			t.Fatal(err)
		}
		if err := j.enqueue(req); err != nil {
			t.Fatal(err)
		}
		if len(j.Queue) != 1 {
			t.Fatal("duplicate")
		}
		j.lock.Close()
	}
	var members members
	if err = json.Unmarshal([]byte(`{"users":[{"member_id":"user"}],"bots":[{"app_id":"app","member_id":"bot"}]}`), &members); err != nil || !members.valid(b) {
		t.Fatal("valid members rejected")
	}
	members.Users = append(members.Users, members.Users[0])
	if members.valid(b) {
		t.Fatal("extra user accepted")
	}
}

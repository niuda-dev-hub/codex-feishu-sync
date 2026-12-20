package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
)

func TestPrivateIdentity(t *testing.T) {
	l := lark{binding: binding{"app", "private", "owner", "private"}}
	dm := incoming{ID: "msg", Type: "im.message.receive_v1", ChatType: "p2p", Sender: "owner", SenderType: "user", Kind: "text", Content: "你好", Created: "42"}
	if r, ok := l.privateInput(dm, 40); !ok || r.Text != "你好" {
		t.Fatal("ordinary private message rejected")
	}
	for _, change := range []func(*incoming){
		func(m *incoming) { m.Sender = "other" }, func(m *incoming) { m.SenderType = "bot" }, func(m *incoming) { m.ChatType = "group" }, func(m *incoming) { m.Created = "30" },
	} {
		bad := dm
		change(&bad)
		if _, ok := l.privateInput(bad, 40); ok {
			t.Fatal("accepted invalid event")
		}
	}
	for _, cmd := range []string{"new", "history", "status", "help"} {
		m := incoming{Type: menuEvent, AppID: "app", EventID: "42", EventKey: "codex_" + cmd, Operator: "owner", Timestamp: "42"}
		if r, ok := l.privateInput(m, 40); !ok || r.Text != "/"+cmd {
			t.Fatal(cmd)
		}
		m.Operator = "other"
		if _, ok := l.privateInput(m, 40); ok {
			t.Fatal("other operator")
		}
	}
}
func TestPrivateHistoryAndIsolation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	b := binding{"app", "private", "owner", "private"}
	j, err := openJournal(dir, b)
	if err != nil {
		t.Fatal(err)
	}
	j.Initialized = true
	j.Private = &privateHistory{Threads: []privateThread{{"thread1", "first", "old"}, {"thread2", "second", ""}}, Current: 2}
	j.Cursor = "two"
	if _, ok := j.privateCommand("/use thread1"); ok {
		t.Fatal("raw ID accepted")
	}
	if _, ok := j.privateCommand("/use 1"); !ok || j.Cursor != "old" || j.Private.Threads[1].Cursor != "two" {
		t.Fatal("switch failed")
	}
	j.AwaitTurn = "reply"
	if _, ok := j.privateCommand("/new"); ok {
		t.Fatal("busy switch")
	}
	s := &fakeSession{status: "idle", turns: []appserver.Turn{
		{ID: "reply", Status: "completed", Items: []map[string]any{{"type": "agentMessage", "text": "mine"}}},
		{ID: "other", Status: "completed", Items: []map[string]any{{"type": "agentMessage", "text": "unrelated"}}},
		{ID: "old", Status: "completed"},
	}}
	var sent []string
	send := func(_ context.Context, key, text string) error { sent = append(sent, text); return nil }
	if err = j.sync(t.Context(), s, send); err != nil || len(sent) != 1 || !strings.Contains(sent[0], "mine") || strings.Contains(sent[0], "unrelated") {
		t.Fatal(err, sent)
	}
	for i := 0; i < 2; i++ {
		if _, err = j.receivePrivate(t.Context(), request{"new", "/new"}, send, &directory{}, nil, nil); err != nil {
			t.Fatal(err)
		}
		j.lock.Close()
		j, err = openJournal(dir, b)
		if err != nil {
			t.Fatal(err)
		}
	}
	defer j.lock.Close()
	if len(sent) != 2 || j.Private.Current != 0 || j.Private.Threads[0].Title != "first" {
		t.Fatal("menu redelivery or lost history")
	}
}

type unmaterialized struct{ fakeSession }

func (s *unmaterialized) Page(context.Context, string) ([]appserver.Turn, string, error) {
	panic("Codex does not have a rollout before the first accepted turn")
}

func TestFirstPrivateMessageAfterRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	b := binding{"app", "private", "owner", "private"}
	j, err := openJournal(dir, b)
	if err != nil {
		t.Fatal(err)
	}
	j.Initialized = true
	j.Private = &privateHistory{Threads: []privateThread{{ID: "fresh"}}, Current: 1}
	if err := j.enqueue(request{ID: "msg", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	j.lock.Close()
	j, err = openJournal(dir, b)
	if err != nil {
		t.Fatal(err)
	}
	defer j.lock.Close()
	s := &unmaterialized{fakeSession{status: "idle"}}
	if err = j.sync(t.Context(), s, nil); err != nil || len(s.submitted) != 1 || j.AwaitTurn != "new" || len(j.Queue) != 0 {
		t.Fatal(err, s.submitted)
	}
}

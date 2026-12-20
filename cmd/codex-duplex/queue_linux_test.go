package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
)

func TestPrivateQueueLifecycle(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	b := binding{"app", "private", "owner", "private"}
	open := func() *journal {
		j, err := openJournal(dir, b)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { j.lock.Close() })
		return j
	}
	j := open()
	j.Private = &privateHistory{}
	j.Initialized = true
	var last string
	send := func(_ context.Context, _, text string) error { last = text; return nil }
	d := &directory{list: func(context.Context, string) ([]appserver.Entry, error) { return nil, errors.New("offline") }}
	run := func(id, text string) string {
		last = ""
		if _, err := j.receivePrivate(t.Context(), request{id, text}, send, d, nil, nil); err != nil {
			t.Fatal(err)
		}
		return last
	}
	run("pause", "/pause")
	for i := 0; i < 9; i++ {
		id := fmt.Sprintf("msg-%d", i)
		reply := run(id, fmt.Sprintf("task %d", i))
		if !strings.Contains(reply, queueRef(id)) {
			t.Fatal(reply)
		}
	}
	j.lock.Close()
	j = open()
	if !j.Private.Paused || len(j.Queue) != 9 {
		t.Fatal("lost queue on restart")
	}
	s := &fakeSession{status: "idle"}
	if err := j.sync(t.Context(), s, send); err != nil || len(s.submitted) > 0 {
		t.Fatal("submitted while paused")
	}
	if v := run("list", "/queue 2"); !strings.Contains(v, "task 8") || strings.Contains(v, "task 0") || strings.Contains(v, "msg-8") {
		t.Fatal(v)
	}
	run("cancel1", "/cancel "+queueRef("msg-0"))
	run("cancel2", "/cancel "+queueRef("msg-8"))
	run("cancel3", "/cancel "+queueRef("msg-0"))
	run("cancel4", "/cancel 1")
	run("msg-0", "repeat")
	if len(j.Queue) != 7 || j.Queue[0].ID != "msg-1" || j.Queue[6].ID != "msg-7" {
		t.Fatal("wrong task removed")
	}
	j.lock.Close()
	j = open()
	if run("msg-8", "repeat") != "" || len(j.Queue) != 7 {
		t.Fatal("cancelled task revived")
	}
	run("resume", "/resume")
	if j.Private.Paused {
		t.Fatal("did not resume")
	}
	if err := j.sync(t.Context(), s, send); err != nil || len(s.submitted) != 1 || s.submitted[0] != "task 1" {
		t.Fatal(err, s.submitted)
	}
	run("pause-again", "/pause")
	run("late", "/cancel "+queueRef("msg-1"))
	if j.AwaitTurn != "new" || len(j.Queue) != 6 {
		t.Fatal("cancel changed accepted turn")
	}
	s.turns = []appserver.Turn{{ID: "new", Status: "completed"}}
	if err := j.sync(t.Context(), s, send); err != nil || j.AwaitTurn != "" || len(s.submitted) != 1 || !j.Private.Paused {
		t.Fatal("reply blocked or next task started")
	}
}

func TestQueueGuards(t *testing.T) {
	j := journal{snapshot: snapshot{Private: &privateHistory{Paused: true, Current: 1, Threads: []privateThread{{ID: "thread"}}}, Pending: "maybe", Queue: []request{{"maybe", "pending"}, {"safe", "waiting"}}}}
	d := directory{list: func(context.Context, string) ([]appserver.Entry, error) { return nil, errors.New("offline") }}
	run := func(text string) string { msg, _ := d.command(t.Context(), &j, text); return msg }
	if !strings.Contains(run("/status"), "待核对") || !strings.Contains(run("/queue"), "不能撤回") {
		t.Fatal("unknown state hidden")
	}
	run("/cancel " + queueRef("maybe"))
	run("/resume")
	if !j.Private.Paused || len(j.Queue) != 2 || j.Pending != "maybe" {
		t.Fatal("overrode uncertain submission")
	}
	run("/cancel " + queueRef("safe"))
	if len(j.Queue) != 1 || j.Queue[0].ID != "maybe" {
		t.Fatal("incorrect cancellation")
	}
	j.Pending = ""
	j.Interrupted = "stopped"
	run("/resume")
	if !j.Private.Paused || j.Interrupted != "stopped" {
		t.Fatal("bypassed interrupt")
	}
	j.Interrupted = ""
	j.Private.Shared = map[string]appserver.Entry{"thread": {ID: "thread", CWD: t.TempDir(), Status: "idle"}}
	j.Private.Review = map[string]bool{"thread": true}
	run("/resume")
	if !j.Private.Paused || !j.Private.Review["thread"] {
		t.Fatal("bypassed review")
	}
}

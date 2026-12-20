package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
)

func TestCommandMenu(t *testing.T) {
	base := t.TempDir()
	b := binding{"app", "private", "owner", "private"}
	j, err := openJournal(filepath.Join(base, "private"), b)
	if err != nil {
		t.Fatal(err)
	}
	defer j.lock.Close()
	e := appserver.Entry{ID: "desktop", Name: "项目", CWD: base, Status: "idle", Source: "Desktop"}
	j.Private = &privateHistory{Current: 1, Threads: []privateThread{{ID: e.ID}}, Shared: map[string]appserver.Entry{e.ID: e}}
	h := j.Private
	l := lark{binding: b}
	d := &directory{list: func(context.Context, string) ([]appserver.Entry, error) { return []appserver.Entry{e}, nil }}
	count := 0
	var card string
	write := func(_ context.Context, key, id, body string) (string, error) {
		if !json.Valid([]byte(body)) || len(body) > 30000 || (count > 0 && id != "menu") {
			t.Fatal("invalid card or duplicate send")
		}
		count++
		card = body
		return "menu", nil
	}
	run := func(r request) {
		if _, err := j.receivePrivate(t.Context(), r, nil, d, write, nil); err != nil {
			t.Fatal(err)
		}
	}
	for k, cmd := range menuCommands {
		m := incoming{Type: menuEvent, Timestamp: "50", EventID: "event", EventKey: k, AppID: "app", Operator: "owner"}
		if r, ok := l.privateInput(m, 1); !ok || r.Text != cmd {
			t.Fatal(k)
		}
		if menuMutation(cmd) && cmd != "/new" {
			t.Fatal("direct mutation")
		}
	}
	run(request{"menu:open", "/menu"})
	for _, label := range []string{"任务队列", "审批管理", "会话管理", "搜索会话", "模型设置", "最近对话", "漏收检查"} {
		if !strings.Contains(card, label) {
			t.Fatal(label)
		}
	}
	action := func(target string) incoming {
		m := incoming{Type: cardEvent, ActionTag: "button", CardOperator: "owner", Timestamp: fmt.Sprint(time.Now().UnixMicro()), ID: "menu", EventID: fmt.Sprint(count)}
		for tok, cmd := range h.Actions.Commands {
			if cmd == target {
				m.ActionValue = fmt.Sprintf(`{"history_action":"%s"}`, tok)
				return m
			}
		}
		t.Fatal("missing action", target)
		return m
	}
	click := func(m incoming) {
		r, ok := h.callback(&l, m, 1)
		if !ok {
			t.Fatal("rejected callback")
		}
		run(r)
	}
	click(action("/queue"))
	pause := action("/pause")
	foreign := pause
	foreign.CardOperator = "other"
	if _, ok := h.callback(&l, foreign, 1); ok {
		t.Fatal("foreign click")
	}
	click(pause)
	if !h.Paused {
		t.Fatal("not paused")
	}
	if _, ok := h.callback(&l, pause, 1); ok {
		t.Fatal("replayed button")
	}
	resume := action("/resume")
	if err := j.enqueue(request{"test", "sensitive queue entry"}); err != nil {
		t.Fatal(err)
	}
	click(resume)
	if !h.Paused || !strings.Contains(card, "未执行") {
		t.Fatal("stale resume")
	}
	click(action("/queue"))
	if !strings.Contains(card, "confirm") {
		t.Fatal("missing confirmation")
	}
	click(action("/cancel " + queueRef("test")))
	if len(j.Queue) != 0 {
		t.Fatal("cancel failed")
	}
	click(action("/resume"))
	click(action("/menu"))
	click(action("/approvals"))
	if !strings.Contains(card, "confirm") {
		t.Fatal("missing approval confirmation")
	}
	click(action("/approvals on"))
	if h.Approval.EnabledThread != e.ID {
		t.Fatal("approval switch")
	}
	click(action("/approvals off"))
	click(action("/menu"))
	click(action("/search"))
	m := incoming{Type: cardEvent, ActionTag: "button", ActionName: h.Actions.Search, FormValue: `{"keyword":"项目"}`, CardOperator: "owner", ID: "menu", EventID: "search", Timestamp: fmt.Sprint(time.Now().UnixMicro())}
	click(m)
	if !strings.Contains(card, "项目") || h.Actions.Query != "项目" || h.Actions.Stamp != "" {
		t.Fatal("search failed")
	}
	click(action("/menu"))
	if h.Actions.Stamp == "" {
		t.Fatal("missing return")
	}
}

type testControl struct{ calls int }

func (c *testControl) OwnsTurn(thread, turn string) bool {
	return thread == "thread" && turn == "active"
}
func (c *testControl) InterruptSubmitted(ctx context.Context, thread, turn string) error {
	c.calls++
	return context.DeadlineExceeded
}
func TestStopConfirmation(t *testing.T) {
	j, err := openJournal(filepath.Join(t.TempDir(), "private"), binding{"app", "private", "owner", "private"})
	if err != nil {
		t.Fatal(err)
	}
	defer j.lock.Close()
	j.Private = &privateHistory{Current: 1, Threads: []privateThread{{ID: "thread"}}}
	j.AwaitTurn = "active"
	d := &directory{list: func(context.Context, string) ([]appserver.Entry, error) { return nil, nil }}
	c := &testControl{}
	var card string
	write := func(_ context.Context, _, _, body string) (string, error) { card = body; return "om", nil }
	run := func(id, cmd string) {
		if _, err := j.receivePrivate(t.Context(), request{id, cmd}, func(context.Context, string, string) error { return nil }, d, write, c); err != nil {
			t.Fatal(err)
		}
	}
	run("msg", "/stop")
	if c.calls != 0 || !strings.Contains(card, "停止本轮") || !strings.Contains(card, "confirm") {
		t.Fatal("missing confirmation")
	}
	run("text", "/stop-confirm")
	if c.calls != 0 {
		t.Fatal("text bypass")
	}
	j.AwaitTurn = "new"
	run("card:old", "/stop-confirm")
	if c.calls != 0 || !strings.Contains(card, "未执行") {
		t.Fatal("stale stop")
	}
	j.AwaitTurn = "active"
	run("refresh", "/status")
	run("card:ok", "/stop-confirm")
	if c.calls != 1 || !j.Private.StopRequested || !strings.Contains(card, "结果未知") || strings.Contains(card, "停止本轮") {
		t.Fatal("uncertain stop")
	}
	run("card:ok", "/stop-confirm")
	run("card:again", "/stop-confirm")
	if c.calls != 1 || j.AwaitTurn != "active" {
		t.Fatal("replayed stop")
	}
}

func TestFinishOnlyWatchedStatus(t *testing.T) {
	j, err := openJournal(filepath.Join(t.TempDir(), "private"), binding{"app", "private", "owner", "private"})
	if err != nil {
		t.Fatal(err)
	}
	defer j.lock.Close()
	j.Private = &privateHistory{}
	j.AwaitTurn = "turn"
	a := &j.Private.Actions
	a.MessageID = "om"
	if _, err = j.panel(a, "/status", "running", true); err != nil {
		t.Fatal(err)
	}
	navigated := *a
	if _, err = (historyPage{Page: 1}).card(&navigated); err != nil || navigated.WatchTurn != "" {
		t.Fatal("history still watching status")
	}
	calls := 0
	write := func(_ context.Context, _, id, body string) (string, error) {
		calls++
		if id != "om" || strings.Contains(body, "停止本轮") || !strings.Contains(body, "本轮已结束") {
			t.Fatal("wrong card")
		}
		return id, nil
	}
	j.Cursor = "turn"
	j.AwaitTurn = ""
	for _, id := range []string{"other", "turn", "turn"} {
		if err = j.finishStatus(t.Context(), id, write); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 || a.WatchTurn != "" {
		t.Fatal("duplicate or missed completion")
	}
}

func TestDistinctPrivatePanels(t *testing.T) {
	j := featureJournal(t)
	j.AwaitTurn = "active"
	j.Private.Threads[0].ID = "thread"
	j.Private.HasPrevious = true
	d := &directory{list: func(context.Context, string) ([]appserver.Entry, error) { return nil, nil }}
	var title string
	count := 0
	write := func(_ context.Context, _, id, body string) (string, error) {
		if count > 0 && id != "same" {
			t.Fatal("navigation created another card")
		}
		count++
		var card struct {
			Header struct{ Title struct{ Content string } }
		}
		if err := json.Unmarshal([]byte(body), &card); err != nil {
			t.Fatal(err)
		}
		title = card.Header.Title.Content
		return "same", nil
	}
	for _, tc := range []struct {
		cmd, title string
		buttons    []string
	}{
		{"/help", "使用帮助", []string{"/commands"}},
		{"/commands", "命令说明", []string{"/help"}},
		{"/status", "会话状态", []string{"/status", "/stop-confirm"}},
		{"/menu", "更多功能", []string{"/queue", "/approvals", "/search", "/recent", "/model", "/manage", "/missed", "/back"}},
	} {
		if _, err := j.receivePrivate(t.Context(), request{"menu:" + tc.cmd, tc.cmd}, nil, d, write, &testControl{}); err != nil {
			t.Fatal(err)
		}
		want := map[string]bool{}
		for _, cmd := range tc.buttons {
			want[cmd] = true
		}
		for _, cmd := range j.Private.Actions.Commands {
			if !want[cmd] {
				t.Fatalf("%s: unexpected or duplicate %s", tc.cmd, cmd)
			}
			delete(want, cmd)
		}
		if title != tc.title || len(want) > 0 {
			t.Fatalf("%s: got %s, missing %v", tc.cmd, title, want)
		}
	}
	if j.Private.Actions.WatchTurn != "" {
		t.Fatal("leaving status must stop watching")
	}
}

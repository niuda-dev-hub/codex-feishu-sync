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
		if _, err := j.receivePrivate(t.Context(), r, nil, d, write); err != nil {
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
	run(request{"menu:open", "/help"})
	for _, label := range []string{"任务队列", "审批管理", "会话状态", "搜索会话", "历史会话", "最近对话", "命令说明"} {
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

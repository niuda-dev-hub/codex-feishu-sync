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

func TestHistoryStableNumbersAndSelection(t *testing.T) {
	base := t.TempDir()
	group, err := openJournal(filepath.Join(base, "duplex"), binding{"app", "group", "owner", "blocked"})
	if err != nil {
		t.Fatal(err)
	}
	defer group.lock.Close()
	if err = group.save(); err != nil {
		t.Fatal(err)
	}
	b := binding{"app", "private", "owner", "private"}
	dir := filepath.Join(base, "private")
	j, err := openJournal(dir, b)
	if err != nil {
		t.Fatal(err)
	}
	j.Private = &privateHistory{Threads: []privateThread{{ID: "dm", Title: "local"}}, Current: 1}
	rows := []appserver.Entry{
		{ID: "desktop", Name: "采购", Source: "Desktop", CWD: base, Status: "active"},
		{ID: "cli", Name: "Linux", Source: "CLI", CWD: base, Status: "notLoaded"},
		{ID: "blocked", Source: "Desktop", CWD: base, Status: "idle"},
		{ID: "lost", Source: "CLI", CWD: filepath.Join(base, "gone"), Status: "idle"},
	}
	d := directory{list: func(context.Context, string) ([]appserver.Entry, error) { return rows, nil }}
	cmd := func(text string) (string, bool) { return d.command(t.Context(), j, text) }
	if msg, _ := cmd("/history"); d.page.Count != 5 || !strings.Contains(msg, "已绑定群") || !strings.Contains(msg, "原目录不可用") {
		t.Fatal(msg)
	}
	rows[0], rows[1] = rows[1], rows[0]
	if msg, _ := cmd("/search 采购"); d.page.Count != 1 || d.page.Rows[0].Number != 2 {
		t.Fatal(msg)
	}
	if msg, _ := cmd("/history cli"); d.page.Count != 2 || d.page.Rows[0].Number != 3 {
		t.Fatal(msg)
	}
	for _, bad := range []string{"/use 4", "/use 5", "/use desktop", "/use 0"} {
		if _, ok := cmd(bad); ok || j.Private.Current != 1 {
			t.Fatal(bad)
		}
	}
	if msg, ok := cmd("/use 2"); !ok || !strings.Contains(msg, "沿用原权限") {
		t.Fatal(msg)
	}
	if err = j.save(); err != nil {
		t.Fatal(err)
	}
	j.lock.Close()
	j, err = openJournal(dir, b)
	if err != nil {
		t.Fatal(err)
	}
	defer j.lock.Close()
	if e, ok := j.Private.shared(j.Private.Current); !ok || e.ID != "desktop" {
		t.Fatal("lost shared binding")
	}
	if err := j.requireReview("desktop"); err != nil {
		t.Fatal(err)
	}
	if _, ok := cmd("/confirm 2"); ok {
		t.Fatal("busy")
	}
	rows[1].Status = "idle"
	if _, ok := cmd("/confirm 2"); !ok || j.Private.Review["desktop"] {
		t.Fatal("confirmation")
	}
	if msg, ok := cmd("/back"); !ok || j.Private.Current != 1 {
		t.Fatal(msg)
	}
	rows = rows[1:]
	if _, ok := cmd("/use 3"); ok {
		t.Fatal("archived accepted")
	}
}

func TestCardActions(t *testing.T) {
	l := lark{binding: binding{Owner: "owner"}}
	h := privateHistory{}
	p := makePage([]historyRow{{Number: 4, Title: "title", Source: "CLI"}, {Number: 7, Block: "blocked"}}, "all", "", 1)
	raw, err := p.card(&h.Actions)
	if err != nil || !json.Valid([]byte(raw)) || strings.Contains(raw, "/use 4") {
		t.Fatal("invalid card or raw commands")
	}
	var token string
	for key, v := range h.Actions.Commands {
		if v == "/use 4" {
			token = key
		}
		if v == "/use 7" {
			t.Fatal("blocked entry selectable")
		}
	}
	if token == "" {
		t.Fatal("no action")
	}
	m := incoming{ID: "message", Type: cardEvent, EventID: "event", CardOperator: "owner", Timestamp: "10", ActionTag: "button", ActionValue: fmt.Sprintf(`{"history_action":"%s"}`, token)}
	if req, ok := h.callback(&l, m, 1); !ok || req.Text != "/use 4" {
		t.Fatal(req)
	}
	m.CardOperator = "other"
	if _, ok := h.callback(&l, m, 1); ok {
		t.Fatal("not owner")
	}
	m.CardOperator = "owner"
	h.Actions.Until = time.Now().Unix() - 5
	if _, ok := h.callback(&l, m, 1); ok {
		t.Fatal("stale action")
	}
}

type historyPages struct{ fakeSession }

func (*historyPages) Page(_ context.Context, cursor string) ([]appserver.Turn, string, error) {
	if cursor == "" {
		return []appserver.Turn{{ID: "external", Status: "completed"}}, "next", nil
	}
	return []appserver.Turn{{ID: "mine", Status: "completed"}, {ID: "other", Status: "completed"}}, "", nil
}
func TestPrivateHistoryPagination(t *testing.T) {
	j := journal{snapshot: snapshot{Private: &privateHistory{}, AwaitTurn: "mine", Initialized: true}}
	turns, err := j.changes(t.Context(), &historyPages{})
	if err != nil || len(turns) != 1 || turns[0].ID != "mine" {
		t.Fatal(turns, err)
	}
	rows := []historyRow{}
	for n := 1; n <= 9; n++ {
		rows = append(rows, historyRow{Number: n, Source: "CLI"})
	}
	p := makePage(rows, "cli", "", 3)
	if p.Count != 9 || len(p.Rows) != 1 || p.Rows[0].Number != 9 {
		t.Fatal(p)
	}
}

func TestOneHistoryMessage(t *testing.T) {
	j, err := openJournal(filepath.Join(t.TempDir(), "private"), binding{"app", "chat", "owner", "dm"})
	if err != nil {
		t.Fatal(err)
	}
	defer j.lock.Close()
	j.Private = &privateHistory{}
	l := lark{binding: j.Binding}
	cwd := t.TempDir()
	reads := 0
	d := directory{list: func(context.Context, string) ([]appserver.Entry, error) {
		reads++
		var rows []appserver.Entry
		for n := 1; n <= 6; n++ {
			rows = append(rows, appserver.Entry{ID: fmt.Sprint(n), Source: "CLI", Status: "idle", CWD: cwd})
		}
		return rows, nil
	}}
	var creates, updates, texts int
	fail := false
	write := func(ctx context.Context, key, id, body string) (string, error) {
		if !json.Valid([]byte(body)) || len(body) > 30000 {
			t.Fatal("invalid card")
		}
		if id == "" {
			creates++
		} else if id == "om_test" {
			updates++
		} else {
			t.Fatal("wrong target")
		}
		if fail {
			return "", fmt.Errorf("unavailable")
		}
		return "om_test", nil
	}
	send := func(context.Context, string, string) error { texts++; return nil }
	run := func(r request) {
		if _, err := j.receivePrivate(t.Context(), r, send, &d, write, nil); err != nil {
			t.Fatal(err)
		}
	}
	run(request{"menu:1", "/history"})
	seq := 0
	click := func(cmd string) string {
		seq++
		for tok, action := range j.Private.Actions.Commands {
			if action != cmd {
				continue
			}
			m := incoming{ID: "om_test", Type: cardEvent, Timestamp: fmt.Sprint(time.Now().UnixMicro()), EventID: fmt.Sprint(seq), ActionTag: "button", CardOperator: "owner", ActionValue: fmt.Sprintf(`{"history_action":"%s"}`, tok)}
			req, ok := j.Private.callback(&l, m, 1)
			if !ok {
				t.Fatal("rejected", cmd)
			}
			run(req)
			run(req)
			return tok
		}
		t.Fatal("button missing", cmd)
		return ""
	}
	previous := j.Private.Actions.Commands
	tok := click("/history cli")
	for token, cmd := range previous {
		m := incoming{ID: "om_test", Type: cardEvent, Timestamp: "10", EventID: "delayed", ActionTag: "button", CardOperator: "owner", ActionValue: fmt.Sprintf(`{"history_action":"%s"}`, token)}
		if _, ok := j.Private.callback(&l, m, 1); ok {
			t.Fatal("queued action replayed", cmd)
		}
	}
	if j.Private.Actions.Commands[tok] != "/history cli" {
		t.Fatal("lost stable navigation")
	}
	if reads != 1 {
		t.Fatal("unexpected index read", reads)
	}
	click("/page 2")
	if reads != 2 {
		t.Fatal("page should load fresh data")
	}
	click("/info 5")
	click("/page 2")
	if d.page.Page != 2 || d.page.Filter != "cli" {
		t.Fatal("lost list position")
	}
	click("/use 5")
	if j.Private.Current != 5 || creates != 1 || updates != 5 || texts != 1 {
		t.Fatal(creates, updates, texts)
	}
	run(request{"menu:2", "/history"})
	if creates != 1 || updates != 6 {
		t.Fatal("menu sent duplicate")
	}
	fail = true
	click("/page 1")
	if creates != 1 || texts != 2 || j.Private.Actions.MessageID != "" {
		t.Fatal("bad recovery")
	}
	fail = false
	run(request{"menu:3", "/history"})
	if creates != 2 {
		t.Fatal("no recovery")
	}
}

func TestReturnToAllFromStaleDesktopCard(t *testing.T) {
	l := lark{binding: binding{Owner: "owner"}}
	h := privateHistory{Actions: cardActions{MessageID: "om_card"}}
	page := historyPage{Filter: "desktop", Page: 1, Pages: 3, Rows: []historyRow{{Number: 5}}}
	if _, err := page.card(&h.Actions); err != nil {
		t.Fatal(err)
	}
	prev := h.Actions.Commands
	page.Page = 2
	if _, err := page.card(&h.Actions); err != nil {
		t.Fatal(err)
	}
	h.Actions.UpdatedMS = 1797737999000
	for tok, action := range prev {
		m := incoming{ID: "om_card", Type: cardEvent, Timestamp: "1797737998999999", EventID: "test", ActionTag: "button", CardOperator: "owner", ActionValue: fmt.Sprintf(`{"history_action":"%s"}`, tok)}
		if _, ok := h.callback(&l, m, 1); ok {
			t.Fatalf("queued click %s", action)
		}
		for _, ts := range []string{"1797738000000", "1797738000000000"} {
			m.Timestamp = ts
			req, ok := h.callback(&l, m, 1)
			if strings.HasPrefix(action, "/history ") {
				if !ok || req.Text != action {
					t.Fatalf("lost %s", action)
				}
			} else if ok {
				t.Fatal("stale selection accepted")
			}
		}
		m.ID = "other"
		if _, ok := h.callback(&l, m, 1); ok {
			t.Fatal("wrong card")
		}
	}
}

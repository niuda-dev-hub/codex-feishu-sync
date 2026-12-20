package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
)

func featureJournal(t *testing.T) *journal {
	t.Helper()
	j, err := openJournal(filepath.Join(t.TempDir(), "private"), binding{"app", "private", "owner", "private"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.lock.Close() })
	j.Initialized = true
	j.Private = &privateHistory{Current: 1, Threads: []privateThread{{ID: "a", Title: "first"}, {ID: "b", Title: "second"}}}
	return j
}
func TestProgressReceipt(t *testing.T) {
	j := featureJournal(t)
	j.AwaitTurn = "own"
	turn := appserver.Turn{ID: "own", Status: "inProgress", Items: []map[string]any{{"type": "commandExecution", "command": "hidden command"}, {"type": "reasoning", "text": "hidden thought"}, {"type": "agentMessage", "phase": "commentary", "text": "visible"}}}
	s := &fakeSession{turns: []appserver.Turn{turn}, status: "active"}
	sent, patches, final := 0, 0, 0
	j.progress = &progressWriter{write: func(_ context.Context, key, id, body string) (string, error) {
		if strings.Contains(body, "hidden") || !json.Valid([]byte(body)) {
			t.Fatal("invalid preview")
		}
		if id == "" {
			sent++
			if !strings.Contains(body, "visible") {
				t.Fatal("no stream")
			}
		} else if id == "progress" {
			patches++
		} else {
			t.Fatal("wrong card")
		}
		return "progress", nil
	}}
	sync := func() {
		t.Helper()
		if err := j.sync(t.Context(), s, func(_ context.Context, _, body string) error {
			final++
			if strings.Contains(body, "visible") {
				t.Fatal("commentary repeated")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	sync()
	sync()
	if sent != 1 || patches != 0 || j.Private.Progress.Token == "" {
		t.Fatal("no throttling")
	}
	j.progress.next = time.Time{}
	s.turns[0].Items[2]["text"] = "updated"
	sync()
	s.turns[0].Status = "completed"
	sync()
	if sent != 1 || patches != 2 || final != 1 || j.Private.Progress.Message != "" {
		t.Fatal("failed retirement")
	}
	if strings.Contains(progressText(turn, "secret=1234"), "1234") {
		t.Fatal("secret preview")
	}
}
func TestManageModels(t *testing.T) {
	j := featureJournal(t)
	h := j.Private
	for _, cmd := range []string{"/favorite 2", "/pin 2", "/rename 2 new name"} {
		h.manage(strings.Fields(cmd))
	}
	rows := h.refresh(nil, "")
	fav := makePage(rows, "favorites", "", 1)
	if rows[0].Number != 2 || len(fav.Rows) != 1 || fav.Rows[0].Title != "new name" || h.Threads[1].Title != "second" {
		t.Fatal("local alias or stable number")
	}
	d := directory{models: func(context.Context, string) ([]appserver.Model, error) {
		var list []appserver.Model
		err := json.Unmarshal([]byte(`[{"model":"m","supportedReasoningEfforts":[{"reasoningEffort":"high"}]}]`), &list)
		return list, err
	}}
	c := cardActions{MessageID: "msg"}
	for _, test := range []struct {
		cmd   string
		click bool
		want  string
	}{
		{"/model m", true, ""}, {"/applymodel m high", false, ""}, {"/applymodel m invalid", true, ""}, {"/applymodel m high", true, "m"},
	} {
		body, _, err := j.optionsCard(t.Context(), &d, &c, test.cmd, test.click)
		if err != nil || !json.Valid([]byte(body)) || h.Selection.Model != test.want {
			t.Fatal(test.cmd, err)
		}
	}
	j.privateCommand("/use 2")
	if h.Selection.Model != "" {
		t.Fatal("model override crossed threads")
	}
}
func TestInboxAndAttachments(t *testing.T) {
	j := featureJournal(t)
	now := time.Now()
	m := inboxMessage{ID: "om_a", Chat: "oc_dm", ChatType: "p2p", Created: fmt.Sprint(now.UnixMilli()), Kind: "post"}
	m.Sender.Type = "user"
	m.Sender.ID = "owner"
	m.Body.Content = `{"content":[[{"tag":"text","text":"explain"},{"tag":"img","image_key":"img_a"}]]}`
	text, res, err := m.parse()
	if err != nil || text != "explain" || len(res) != 1 || !m.candidate(j, "oc_dm", now) {
		t.Fatal("post")
	}
	for _, change := range []func(*inboxMessage){func(x *inboxMessage) { x.ChatType = "group" }, func(x *inboxMessage) { x.Sender.ID = "other" }, func(x *inboxMessage) { x.Deleted = true }, func(x *inboxMessage) { x.Updated = true }, func(x *inboxMessage) { x.Body.Content = `{"content":[[{"tag":"text","text":"/resume"}]]}` }} {
		other := m
		change(&other)
		if other.candidate(j, "oc_dm", now) {
			t.Fatal("unsafe recovery")
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	a, err := decodeAttachment(buf.Bytes(), "image")
	if err != nil || !strings.HasPrefix(a.Image, "data:image/png;") {
		t.Fatal("image")
	}
	if _, err = decodeAttachment([]byte{0, 1}, "file"); err == nil {
		t.Fatal("binary accepted")
	}
	j.Private.Staged = []attachment{a, {Text: "sample"}}
	if _, ok := j.privateCommand("/new"); ok {
		t.Fatal("staged attachment crossed threads")
	}
	if err = j.enqueue(request{m.ID, text}); err != nil {
		t.Fatal(err)
	}
	if m.candidate(j, "oc_dm", now) || len(j.Private.options(m.ID).Images) != 1 || len(j.Private.Staged) > 0 {
		t.Fatal("bad attachment binding")
	}
	j.privateCommand("/cancel " + queueRef(m.ID))
	if len(j.Private.Files) > 0 || m.candidate(j, "oc_dm", now) {
		t.Fatal("replayed canceled task")
	}
}

func TestExtractDocuments(t *testing.T) {
	for _, tool := range []string{"python3", "prlimit"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool)
		}
	}
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, err := w.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write([]byte(`<w:document xmlns:w="word"><w:p><w:t>示例正文</w:t></w:p></w:document>`)); err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	text, err := documentText(t.Context(), buf.Bytes())
	if err != nil || !strings.Contains(string(text), "示例正文") {
		t.Fatal("docx", err)
	}
	if _, err = documentText(t.Context(), []byte("PK invalid")); err == nil {
		t.Fatal("invalid document")
	}
}
func TestRestoreRequiresConfirmationAndPauses(t *testing.T) {
	j := featureJournal(t)
	dir := t.TempDir()
	now := time.Now().UnixMilli()
	script := fmt.Sprintf(`#!/bin/sh
if [ "$3" = whoami ];then echo '{"appId":"app"}';exit;fi
echo '{"ok":true,"data":{"items":[{"chat_type":"p2p","chat_id":"oc_dm","sender":{"sender_type":"user","id":"owner"},"create_time":"%d","message_id":"om_first","msg_type":"text","body":{"content":"{\"text\":\"example\"}"}}]}}'
`, now)
	if err := os.WriteFile(filepath.Join(dir, "lark-cli"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	l := &lark{binding: j.Binding}
	j.Private.Chat = "oc_dm"
	a := &j.Private.Actions
	a.MessageID = "om_card"
	run := func(cmd string, cb bool) {
		_, _, err := j.missedCard(t.Context(), l, a, cmd, cb)
		if err != nil {
			t.Fatal(err)
		}
	}
	run("/missed", false)
	var cmd string
	for _, v := range a.Commands {
		if strings.HasPrefix(v, "/restore ") {
			cmd = v
		}
	}
	if cmd == "" || len(j.Queue) != 0 {
		t.Fatal("scan must only offer")
	}
	run(cmd, false)
	if len(j.Queue) != 0 {
		t.Fatal("no callback")
	}
	run(cmd, true)
	run(cmd, true)
	if len(j.Queue) != 1 || j.Queue[0].Text != "example" || !j.Private.Paused {
		t.Fatal("unsafe restore")
	}
}

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func (m inboxMessage) candidate(j *journal, chat string, now time.Time) bool {
	created, err := strconv.ParseInt(m.Created, 10, 64)
	if err != nil || created < now.Add(-24*time.Hour).UnixMilli() || created > now.UnixMilli() || !messageID.MatchString(m.ID) || chat == "" || m.Chat != chat || m.ChatType != "p2p" || m.Sender.ID != j.Binding.Owner || m.Sender.Type != "user" || m.Deleted || m.Updated || j.Seen[m.ID] {
		return false
	}
	text, res, err := m.parse()
	return err == nil && (text != "" || len(res) > 0) && !strings.HasPrefix(text, "/")
}

// Discover the DM via a card sent to this owner, never a caller supplied chat ID.
func (l *lark) scanMissed(ctx context.Context, j *journal, now time.Time) ([]inboxMessage, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if err := l.verifyProfile(ctx); err != nil {
		return nil, false, err
	}
	h := j.Private
	chat := h.Chat
	if chat == "" {
		id := h.Actions.MessageID
		if !messageID.MatchString(id) {
			return nil, false, errResource
		}
		raw, err := l.command(ctx, "api", "GET", "/open-apis/im/v1/messages/"+id, "--as", "bot").Output()
		var one struct {
			OK   bool
			Data struct{ Items []inboxMessage }
		}
		if err != nil || json.Unmarshal(raw, &one) != nil || !one.OK || len(one.Data.Items) != 1 || one.Data.Items[0].ID != id {
			return nil, false, errResource
		}
		chat = one.Data.Items[0].Chat
	}
	if !strings.HasPrefix(chat, "oc_") {
		return nil, false, errResource
	}
	params := map[string]any{"container_id_type": "chat", "container_id": chat, "sort_type": "ByCreateTimeDesc", "user_id_type": "open_id", "page_size": 50, "start_time": strconv.FormatInt(now.Add(-24*time.Hour).Unix(), 10)}
	var missing []inboxMessage
	for range 5 {
		p, _ := json.Marshal(params)
		raw, err := l.command(ctx, "api", "GET", "/open-apis/im/v1/messages", "--params", string(p), "--as", "bot").Output()
		var page struct {
			OK   bool
			Data struct {
				Items []inboxMessage
				More  bool   `json:"has_more"`
				Token string `json:"page_token"`
			}
		}
		if err != nil || json.Unmarshal(raw, &page) != nil || !page.OK {
			return nil, false, errResource
		}
		for _, m := range page.Data.Items {
			if m.candidate(j, chat, now) {
				missing = append(missing, m)
			}
		}
		if !page.Data.More {
			return missing, false, nil
		}
		params["page_token"] = page.Data.Token
	}
	return missing, true, nil
}

func (m inboxMessage) restoreCommand() string {
	sum := sha256.Sum256([]byte(m.ID + "\x00" + m.Kind + "\x00" + m.Body.Content))
	return fmt.Sprintf("/restore %x", sum[:16])
}

func (j *journal) restore(ctx context.Context, l *lark, m inboxMessage) (string, error) {
	h := j.Private
	if len(h.Staged) > 0 || j.Pending != "" || j.Interrupted != "" || j.AwaitTurn != "" || len(j.Queue) > 0 {
		return "请先处理已有任务和暂存附件。", nil
	}
	fresh, err := l.fetchDM(ctx, m.ID, m.Chat)
	if err != nil || fresh.Updated || fresh.Body.Content != m.Body.Content || fresh.Kind != m.Kind || !m.candidate(j, m.Chat, time.Now()) {
		return "原消息已变化，未补回。", nil
	}
	text, res, err := fresh.parse()
	if err != nil || (len(res) > 0 && h.attach(ctx, l, m.ID, res) != nil) {
		return "无法读取原消息或附件，未补回。", nil
	}
	if text == "" {
		j.Seen[m.ID] = true
		return "已暂存附件，请发送处理要求或 /discard 清空。", j.save()
	}
	h.Paused = true
	return "已补入当前会话队列并暂停。用 /queue 核对，确认后再恢复。", j.enqueue(request{m.ID, text})
}
func (j *journal) missedCard(ctx context.Context, l *lark, c *cardActions, cmd string, callback bool) (string, string, error) {
	h := j.Private
	old := *c
	list, more, err := l.scanMissed(ctx, j, time.Now())
	note := "近 24 小时内未入队的私聊消息，不含命令和已编辑消息。"
	if more {
		note += "仅检查了最近 250 条记录。"
	}
	if err != nil {
		note = "暂时无法核对私聊记录，请稍后再试。"
	} else if strings.HasPrefix(cmd, "/restore ") && callback && old.Stamp == j.menuStamp() && old.MessageID != "" {
		note = "原消息已处理或不可用。"
		for _, m := range list {
			if cmd == m.restoreCommand() {
				note, err = j.restore(ctx, l, m)
				if err != nil {
					return "", "", err
				}
				break
			}
		}
	} else if len(list) == 0 {
		note = "未发现可补回的消息。" + note
	}
	*c = cardActions{MessageID: old.MessageID, Commands: map[string]string{}, Until: time.Now().Add(15 * time.Minute).Unix(), Stamp: j.menuStamp()}
	els := []component{menuText(note)}
	fields := strings.Fields(cmd)
	page := 1
	if fields[0] == "/missed" && len(fields) == 2 {
		page = parseNumber(fields)
	}
	pages := max(1, (len(list)+4)/5)
	if page < 1 || page > pages {
		page = 1
	}
	start := (page - 1) * 5
	for _, m := range list[start:min(start+5, len(list))] {
		if j.Seen[m.ID] {
			continue
		}
		text, res, _ := m.parse()
		ms, _ := strconv.ParseInt(m.Created, 10, 64)
		label := time.UnixMilli(ms).Format("15:04") + " · " + clipped(text, 64)
		if len(res) > 0 {
			label += fmt.Sprintf(" · %d 个附件", len(res))
		}
		name := "新对话"
		if h.Current > 0 {
			name = h.label(h.Current)
		}
		els = append(els, menuText(label), c.confirm("补回", m.restoreCommand(), "补回到「"+name+"」。文字任务先暂停，单独的附件仅暂存。"))
	}
	nav := []component{c.button("更多功能", "/menu", false), c.button("任务队列", "/queue", false)}
	if page > 1 {
		nav = append(nav, c.button("上一页", fmt.Sprintf("/missed %d", page-1), false))
	}
	if page < pages {
		nav = append(nav, c.button("下一页", fmt.Sprintf("/missed %d", page+1), false))
	}
	els = append(els, columns(nav...))
	body, e := renderCard("漏收检查", fmt.Sprintf("第 %d/%d 页 · 仅限本人私聊", page, pages), els)
	return body, note, e
}

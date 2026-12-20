package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const cardEvent = "card.action.trigger"

type component map[string]any

type cardActions struct {
	Rename        int
	Until         int64
	Commands      map[string]string
	MessageID     string
	Page          int
	Filter, Query string
	Tabs          map[string]string
	UpdatedMS     int64
	Stamp, Search string
	WatchTurn     string
}

func (c *cardActions) button(label, cmd string, primary bool) component {
	var nonce [16]byte
	rand.Read(nonce[:])
	token := hex.EncodeToString(nonce[:])
	// Source tabs are safe navigation within this message. A client can
	// still display an earlier revision after a successful patch. Never
	// reuse tokens for thread selection, preview or page-relative actions.
	if strings.HasPrefix(cmd, "/history ") {
		if c.Tabs == nil {
			c.Tabs = make(map[string]string)
		}
		if old := c.Tabs[cmd]; old != "" {
			token = old
		}
		c.Tabs[cmd] = token
	}
	c.Commands[token] = cmd
	style := "default"
	if primary {
		style = "primary_filled"
	}
	return component{"tag": "button", "type": style, "size": "small", "width": "fill", "text": plain(label),
		"behaviors": []component{{"type": "callback", "value": component{"history_action": token}}}}
}
func plain(text string) component { return component{"tag": "plain_text", "content": text} }
func columns(items ...component) component {
	var cols []component
	for _, it := range items {
		cols = append(cols, component{"tag": "column", "width": "weighted", "weight": 1, "vertical_align": "center", "elements": []component{it}})
	}
	return component{"tag": "column_set", "flex_mode": "none", "columns": cols, "horizontal_spacing": "4px"}
}
func (p historyPage) card(actions *cardActions) (string, error) {
	actions.Until = time.Now().Add(30 * time.Minute).Unix()
	actions.Commands = map[string]string{}
	actions.Stamp, actions.Search, actions.WatchTurn = "", "", ""
	actions.Rename = 0
	actions.Page, actions.Filter, actions.Query = p.Page, p.Filter, p.Query
	labels := []string{"全部", "桌面", "CLI", "飞书", "收藏"}
	filters := []string{"all", "desktop", "cli", "private", "favorites"}
	var buttons []component
	for i, f := range filters {
		selected := p.Filter == f && p.Query == ""
		btn := actions.button(labels[i], "/history "+f, selected)
		if selected && p.Page == 1 {
			btn["disabled"] = true
			btn["disabled_tips"] = plain("已是当前分类，请使用下方刷新")
		}
		buttons = append(buttons, btn)
	}
	els := []component{columns(buttons...)}
	if len(p.Rows) == 0 {
		els = append(els, component{"tag": "div", "text": plain("没有匹配的会话。")})
	}
	for _, r := range p.Rows {
		title := plain(fmt.Sprintf("%d　%s", r.Number, r.Title))
		title["lines"] = 2
		bg := "grey-50"
		if r.Current {
			bg = "green-50"
			title["text_color"] = "green"
			title["content"] = "当前 · " + title["content"].(string)
		}
		state := r.State
		if r.Pin {
			state = "置顶 · " + state
		}
		if r.Favorite {
			state = "★ " + state
		}
		if r.Block != "" {
			state = r.Block
		}
		if p.Filter == "all" {
			state = r.Source + " · " + state
		}
		if r.Updated != 0 {
			state += " · " + time.Unix(r.Updated, 0).Format("01-02 15:04")
		}
		meta := plain(state)
		meta["text_size"] = "notation"
		meta["text_color"] = "grey"
		cols := []component{{"tag": "column", "width": "weighted", "weight": 1, "vertical_spacing": "4px", "padding": "8px", "elements": []component{{"tag": "div", "text": title}, {"tag": "div", "text": meta}}}}
		if r.Block == "" {
			add := func(label, cmd string) {
				btn := actions.button(label, fmt.Sprintf("%s %d", cmd, r.Number), false)
				btn["width"] = "default"
				cols = append(cols, component{"tag": "column", "width": "auto", "vertical_align": "center", "padding": "4px", "elements": []component{btn}})
			}
			add("摘要", "/info")
			if !r.Current {
				add("进入", "/use")
			}
		}
		els = append(els, component{"tag": "column_set", "flex_mode": "none", "horizontal_spacing": "4px", "background_style": bg, "columns": cols})
	}
	nav := []component{actions.button("更多功能", "/menu", false)}
	if p.Page > 1 {
		nav = append(nav, actions.button("上一页", fmt.Sprintf("/page %d", p.Page-1), false))
	}
	nav = append(nav, actions.button("刷新", fmt.Sprintf("/page %d", p.Page), false))
	if p.Page < p.Pages {
		nav = append(nav, actions.button("下一页", fmt.Sprintf("/page %d", p.Page+1), false))
	}
	els = append(els, columns(nav...))
	subtitle := fmt.Sprintf("第 %d/%d 页 · 共 %d 条", p.Page, p.Pages, p.Count)
	if p.Query != "" {
		subtitle += " · " + p.Query
	}
	return renderCard("历史会话", subtitle, els)
}

func (c *cardActions) summaryCard(n int, text string, canEnter bool) (string, error) {
	c.Commands = map[string]string{}
	nav := []component{c.button("返回列表", fmt.Sprintf("/page %d", max(1, c.Page)), false)}
	nav = append(nav, c.button("管理", fmt.Sprintf("/manage %d", n), false))
	if canEnter {
		nav = append(nav, c.button("进入会话", fmt.Sprintf("/use %d", n), true))
	}
	return renderCard("会话摘要", fmt.Sprintf("编号 %d · 进入后沿用原权限", n), []component{{"tag": "div", "text": plain(text)}, columns(nav...)})
}
func renderCard(title, subtitle string, els []component) (string, error) {
	raw, err := json.Marshal(component{"schema": "2.0", "config": component{"update_multi": true, "enable_forward": false, "width_mode": "default"},
		"header": component{"title": plain(title), "subtitle": plain(subtitle), "template": "blue"},
		"body":   component{"direction": "vertical", "elements": els}})
	return string(raw), err
}

// The event stream can carry microseconds despite the millisecond schema.
func eventMillis(value string) (int64, error) {
	ts, err := strconv.ParseInt(value, 10, 64)
	if err == nil && ts >= 1_000_000_000_000_000 {
		ts /= 1000
	}
	return ts, err
}

func (h *privateHistory) callback(l *lark, m incoming, since int64) (request, bool) {
	ts, err := eventMillis(m.Timestamp)
	if err != nil || ts < since || (m.AppID != "" && m.AppID != l.App) || m.Type != cardEvent || m.EventID == "" || m.CardOperator == "" || m.CardOperator != l.Owner || m.ActionTag != "button" {
		return request{}, false
	}
	a := h.Actions
	if m.ID != "" && a.MessageID == m.ID && a.Search != "" && m.ActionName == a.Search && ts >= a.UpdatedMS && a.Until >= time.Now().Unix() {
		var form struct{ Keyword string }
		if json.Unmarshal([]byte(m.FormValue), &form) != nil || strings.TrimSpace(form.Keyword) == "" {
			return request{}, false
		}
		if a.Rename > 0 {
			return request{"card:" + m.EventID, fmt.Sprintf("/rename %d %s", a.Rename, clipped(form.Keyword, 48))}, true
		}
		return request{"card:" + m.EventID, "/search " + clipped(form.Keyword, 80)}, true
	}
	var v struct {
		Token string `json:"history_action"`
	}
	if json.Unmarshal([]byte(m.ActionValue), &v) != nil || v.Token == "" {
		return request{}, false
	}
	if m.ID != "" && h.Progress.Message == m.ID && h.Progress.Token == v.Token {
		return request{"card:" + m.EventID, "/status"}, true
	}
	if m.ID == "" || (h.Actions.MessageID != "" && m.ID != h.Actions.MessageID) {
		return request{}, false
	}
	cmd := h.Actions.Commands[v.Token]
	if cmd == "" && m.ID == h.Actions.MessageID {
		for action, token := range h.Actions.Tabs {
			if token == v.Token && strings.HasPrefix(action, "/history ") {
				cmd = action
				break
			}
		}
	}
	if cmd == "" || h.Actions.Until < time.Now().Unix() {
		return request{}, false
	}
	// Suppress duplicate clicks made before the previous update finished.
	// A new click from an earlier displayed revision must still work.
	if ts < h.Actions.UpdatedMS {
		return request{}, false
	}
	h.Actions.MessageID = m.ID
	return request{"card:" + m.EventID, cmd}, true
}

type cardWriter func(ctx context.Context, key, id, card string) (string, error)

// The only patch targets are a bot send receipt or an authenticated callback
// with a matching private action. Keep card content out of process arguments.
func (l *lark) writeCard(ctx context.Context, key, id, card string) (string, error) {
	if err := l.verifyProfile(ctx); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := []string{"im", "+messages-send", "--as", "bot", "--user-id", l.Owner, "--idempotency-key", key, "--msg-type", "interactive", "--content", "-"}
	if id != "" {
		args = []string{"im", "messages", "patch", "--as", "bot", "--message-id", id, "--data", "-"}
		data, err := json.Marshal(map[string]string{"content": card})
		if err != nil {
			return "", err
		}
		card = string(data)
	}
	cmd := l.command(ctx, args...)
	cmd.Stdin = strings.NewReader(card)
	data, err := cmd.Output()
	var result struct {
		OK   bool
		Data struct {
			ID string `json:"message_id"`
		}
	}
	if err != nil || json.Unmarshal(data, &result) != nil || !result.OK {
		return "", errors.New("私聊卡片操作未确认")
	}
	if id == "" {
		id = result.Data.ID
	}
	return id, nil
}

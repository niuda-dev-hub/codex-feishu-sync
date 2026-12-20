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
	Until    int64
	Commands map[string]string
}

func (c *cardActions) button(label, cmd string, primary bool) component {
	var nonce [16]byte
	rand.Read(nonce[:])
	token := hex.EncodeToString(nonce[:])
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
	labels := []string{"全部", "桌面", "CLI", "飞书"}
	filters := []string{"all", "desktop", "cli", "private"}
	var buttons []component
	for i, f := range filters {
		buttons = append(buttons, actions.button(labels[i], "/history "+f, p.Filter == f))
	}
	els := []component{columns(buttons...)}
	for _, r := range p.Rows {
		title := plain(fmt.Sprintf("%d　%s", r.Number, r.Title))
		title["lines"] = 2
		details := plain(r.detail())
		details["text_size"] = "notation"
		details["text_color"] = "grey"
		body := []component{{"tag": "div", "text": title}, {"tag": "div", "text": details}}
		if r.Block == "" {
			body = append(body, columns(actions.button("摘要", fmt.Sprintf("/info %d", r.Number), false),
				actions.button("进入会话", fmt.Sprintf("/use %d", r.Number), false)))
		}
		els = append(els, component{"tag": "column_set", "background_style": "grey-50", "columns": []component{
			{"tag": "column", "width": "weighted", "weight": 1, "padding": "8px", "elements": body},
		}})
	}
	var nav []component
	if p.Page > 1 {
		nav = append(nav, actions.button("上一页", fmt.Sprintf("/page %d", p.Page-1), false))
	}
	if p.Page < p.Pages {
		nav = append(nav, actions.button("下一页", fmt.Sprintf("/page %d", p.Page+1), false))
	}
	if len(nav) > 0 {
		els = append(els, columns(nav...))
	}
	els = append(els, component{"tag": "div", "text": plain("/use 编号 继续原权限会话 · /search 关键词")})
	subtitle := fmt.Sprintf("第 %d/%d 页 · 共 %d 条", p.Page, p.Pages, p.Count)
	if p.Query != "" {
		subtitle += " · " + p.Query
	}
	raw, err := json.Marshal(component{"schema": "2.0", "config": component{"update_multi": true, "enable_forward": false, "width_mode": "default"},
		"header": component{"title": plain("历史会话"), "subtitle": plain(subtitle), "template": "blue"},
		"body":   component{"direction": "vertical", "elements": els}})
	return string(raw), err
}

func (h *privateHistory) callback(l *lark, m incoming, since int64) (request, bool) {
	ts, err := strconv.ParseInt(m.Timestamp, 10, 64)
	if err != nil || ts < since || m.Type != cardEvent || m.EventID == "" || m.CardOperator == "" || m.CardOperator != l.Owner || m.ActionTag != "button" {
		return request{}, false
	}
	var v struct {
		Token string `json:"history_action"`
	}
	if json.Unmarshal([]byte(m.ActionValue), &v) != nil || v.Token == "" {
		return request{}, false
	}
	cmd := h.Actions.Commands[v.Token]
	if cmd == "" || h.Actions.Until < time.Now().Unix() {
		cmd = "/expired"
	}
	return request{"card:" + m.EventID, cmd}, true
}

func (l *lark) sendCard(ctx context.Context, key, card string) error {
	if err := l.verifyProfile(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := l.command(ctx, "im", "+messages-send", "--as", "bot", "--user-id", l.Owner, "--idempotency-key", key, "--msg-type", "interactive", "--content", "-")
	cmd.Stdin = strings.NewReader(card)
	data, err := cmd.Output()
	var result struct{ OK bool }
	if err != nil || json.Unmarshal(data, &result) != nil || !result.OK {
		return errors.New("历史卡片发送未确认")
	}
	return nil
}

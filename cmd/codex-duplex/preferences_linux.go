package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
)

type preference struct {
	Pin, Favorite bool
	Alias         string
}
type selection struct{ Model, Effort string }

func (h *privateHistory) label(n int) string {
	t := h.Threads[n-1]
	if a := h.Prefs[t.ID].Alias; a != "" {
		return a
	}
	return t.Title
}
func (h *privateHistory) modelLabel() string {
	if h.Selection.Model == "" {
		return "沿用会话设置"
	}
	return h.Selection.Model + " · " + h.Selection.Effort
}
func (h *privateHistory) manage(f []string) (int, string) {
	n := h.Current
	if len(f) >= 2 {
		n, _ = strconv.Atoi(f[1])
	}
	if n < 1 || n > len(h.Threads) {
		return 0, "请在历史会话中选择编号。"
	}
	id := h.Threads[n-1].ID
	if h.Prefs == nil {
		h.Prefs = map[string]preference{}
	}
	p := h.Prefs[id]
	switch f[0] {
	case "/pin":
		p.Pin = !p.Pin
	case "/favorite":
		p.Favorite = !p.Favorite
	case "/rename":
		if len(f) < 3 {
			return n, "请填写新名称。"
		}
		p.Alias = clipped(strings.Join(f[2:], " "), 48)
	case "/unalias":
		p.Alias = ""
	}
	h.Prefs[id] = p
	return n, fmt.Sprintf("会话 %d · %s", n, h.label(n))
}

func (j *journal) optionsCard(ctx context.Context, d *directory, c *cardActions, cmd string, callback bool) (string, string, error) {
	h := j.Private
	f := strings.Fields(cmd)
	old := *c
	*c = cardActions{MessageID: old.MessageID, Until: time.Now().Add(30 * time.Minute).Unix(), Commands: map[string]string{}, Stamp: j.menuStamp(), Filter: old.Filter, Query: old.Query, Page: old.Page}
	title := "会话管理"
	var els []component
	var note string
	home := c.button("返回更多功能", "/menu", false)
	switch f[0] {
	case "/manage", "/pin", "/favorite", "/rename", "/unalias":
		n, msg := h.manage(f)
		note = msg
		els = append(els, menuText(msg))
		if n > 0 {
			p := h.Prefs[h.Threads[n-1].ID]
			suffix := " " + strconv.Itoa(n)
			pin, fav := "置顶", "收藏"
			if p.Pin {
				pin = "取消置顶"
			}
			if p.Favorite {
				fav = "取消收藏"
			}
			els = append(els, columns(c.button(pin, "/pin"+suffix, p.Pin), c.button(fav, "/favorite"+suffix, p.Favorite)))
			c.Search = "name_" + newToken()[:12]
			c.Rename = n
			els = append(els, component{"tag": "form", "name": "rename", "elements": []component{
				{"tag": "input", "name": "keyword", "required": true, "max_length": 48, "placeholder": plain("仅修改飞书私聊中的名称")},
				{"tag": "button", "name": c.Search, "form_action_type": "submit", "type": "primary", "width": "fill", "text": plain("保存名称")}}})
			if p.Alias != "" {
				els = append(els, c.button("恢复原名称", "/unalias"+suffix, false))
			}
		}
		els = append(els, columns(home, c.button("返回列表", fmt.Sprintf("/page %d", max(1, c.Page)), false)))
	case "/model", "/applymodel":
		title = "模型与推理强度"
		models := d.models
		if models == nil {
			models = appserver.Models
		}
		list, err := models(ctx, d.path)
		note = "选择模型后再选择强度。变更将在下一次提交时应用，可能影响桌面和 CLI 后续轮次。"
		if err != nil || len(list) == 0 {
			note = "暂时无法获取可用模型，设置未变。"
		}
		if f[0] == "/applymodel" {
			note = "设置未变，请重新选择。"
			if !callback || old.Stamp == "" || old.MessageID == "" || len(f) != 3 {
				note = "请使用模型卡片确认。"
			} else if j.AwaitTurn != "" || len(j.Queue) > 0 || j.Interrupted != "" || j.Pending != "" {
				note = "请等待当前任务和队列处理完毕后再切换。"
			} else if f[1] == "-" && f[2] == "-" {
				h.Selection = selection{}
				note = "已取消飞书覆盖，沿用服务端当前设置。"
			} else if err == nil {
				for _, m := range list {
					if m.Model == f[1] {
						for _, e := range m.SupportedReasoningEfforts {
							if e.ReasoningEffort == f[2] {
								h.Selection = selection{m.Model, f[2]}
								note = "已选择，将从下一条消息开始使用。"
							}
						}
					}
				}
			}
		}
		els = append(els, menuText("当前 · "+h.modelLabel()+"\n"+note))
		if f[0] == "/model" && len(f) > 1 {
			for _, m := range list {
				if m.Model == f[1] {
					els = append(els, menuText("选择推理强度 · "+m.Model))
					var row []component
					for _, e := range m.SupportedReasoningEfforts {
						v := e.ReasoningEffort
						row = append(row, c.confirm(v, "/applymodel "+m.Model+" "+v, "使用 "+m.Model+" · "+v+"。这可能改变原会话后续轮次的设置和用量。"))
						if len(row) == 3 {
							els = append(els, columns(row...))
							row = nil
						}
					}
					if len(row) > 0 {
						els = append(els, columns(row...))
					}
				}
			}
			els = append(els, columns(home, c.button("模型列表", "/model", false)))
		} else {
			for i := 0; i < len(list); i += 2 {
				var row []component
				for _, m := range list[i:min(i+2, len(list))] {
					row = append(row, c.button(m.Model, "/model "+m.Model, m.Model == h.Selection.Model))
				}
				els = append(els, columns(row...))
			}
			els = append(els, columns(home, c.confirm("沿用会话", "/applymodel - -", "停止在飞书提交时指定模型，不会恢复之前的服务端设置。")))
		}
	}
	c.Stamp = j.menuStamp()
	body, err := renderCard(title, "仅限本人私聊", els)
	return body, note, err
}
func optionsCommand(cmd string) bool {
	switch strings.Fields(cmd)[0] {
	case "/manage", "/pin", "/favorite", "/rename", "/unalias", "/model", "/applymodel":
		return true
	}
	return false
}

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"
)

// Native menu events can only navigate or start the existing new-chat flow.
// Queue changes and approval switches require a scoped confirmation button.
var menuCommands = map[string]string{
	"codex_new": "/new", "codex_history": "/history", "codex_status": "/status", "codex_help": "/help",
	"codex_menu": "/menu", "codex_queue": "/queue", "codex_approvals": "/approvals", "codex_recent": "/recent", "codex_search": "/search",
}

func (j *journal) menuStamp() string {
	h := j.Private
	ids := make([]string, len(j.Queue))
	for i, r := range j.Queue {
		ids[i] = r.ID
	}
	data, _ := json.Marshal([]any{h.Current, h.Selection, h.Prefs, h.Previous, h.HasPrevious, h.Paused, h.StopRequested, h.Approval.EnabledThread, j.Pending, j.AwaitTurn, j.Interrupted, ids})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func menuMutation(cmd string) bool {
	if optionsCommand(cmd) {
		return true
	}
	switch cmd {
	case "/stop-confirm", "/pause", "/resume", "/approvals on", "/approvals off", "/back", "/new":
		return true
	}
	return strings.HasPrefix(cmd, "/cancel ") || strings.HasPrefix(cmd, "/restore ")
}

func (c *cardActions) confirm(label, cmd, tip string) component {
	b := c.button(label, cmd, false)
	b["confirm"] = component{"title": plain("确认" + label + "？"), "text": plain(tip)}
	return b
}

func menuText(value string) component {
	return component{"tag": "div", "text": plain(value)}
}

func (j *journal) panel(c *cardActions, cmd, reply string, canStop bool) (string, error) {
	h := j.Private
	*c = cardActions{MessageID: c.MessageID, Until: time.Now().Add(30 * time.Minute).Unix(), Commands: map[string]string{}, Stamp: j.menuStamp()}
	title := "命令菜单"
	subtitle := "仅限本人私聊"
	home := func() component { return c.button("返回菜单", "/menu", false) }
	status, _ := j.privateCommand("/status")
	var els []component
	fields := strings.Fields(cmd)
	switch fields[0] {
	case "/queue", "/cancel", "/pause", "/resume":
		title = "任务队列"
		page := 1
		if fields[0] == "/queue" && len(fields) == 2 {
			page = parseNumber(fields)
		}
		pages := max(1, (len(j.Queue)+queuePageSize-1)/queuePageSize)
		if page < 1 || page > pages {
			page = 1
		}
		subtitle = fmt.Sprintf("第 %d/%d 页 · 共 %d 条", page, pages, len(j.Queue))
		if fields[0] != "/queue" {
			els = append(els, menuText(reply))
		}
		els = append(els, menuText(status))
		start := (page - 1) * queuePageSize
		for _, r := range j.Queue[start:min(start+queuePageSize, len(j.Queue))] {
			ref := queueRef(r.ID)
			text := ref + "　" + clipped(r.Text, 42)
			if n := len(h.Files[r.ID]); n > 0 {
				text += fmt.Sprintf(" · %d 个附件", n)
			}
			if j.Pending == r.ID {
				els = append(els, menuText(text+" · 结果未知，不能撤回"))
				continue
			}
			btn := c.confirm("撤回", "/cancel "+ref, "只移除尚未提交的任务 "+ref+"。\n"+clipped(r.Text, 80))
			line := columns(menuText(text), btn)
			line["columns"].([]component)[0]["weight"] = 4
			els = append(els, line)
		}
		if len(j.Queue) == 0 {
			els = append(els, menuText("没有等待提交的消息。"))
		}
		nav := []component{}
		if page > 1 {
			nav = append(nav, c.button("上一页", fmt.Sprintf("/queue %d", page-1), false))
		}
		nav = append(nav, c.button("刷新", fmt.Sprintf("/queue %d", page), false))
		if page < pages {
			nav = append(nav, c.button("下一页", fmt.Sprintf("/queue %d", page+1), false))
		}
		els = append(els, columns(nav...))
		toggle := c.confirm("暂停队列", "/pause", "暂停后续提交，已提交任务继续运行。")
		if h.Paused {
			toggle = c.confirm("恢复队列", "/resume", fmt.Sprintf("解除手动暂停，按顺序处理 %d 条消息。", len(j.Queue)))
		}
		els = append(els, columns(home(), toggle))
	case "/approvals":
		title = "审批管理"
		if len(fields) > 1 {
			els = append(els, menuText(reply))
		}
		els = append(els, menuText(status), menuText(h.approvalCommand([]string{"/approvals"})))
		if e, ok := h.shared(h.Current); ok {
			toggle := c.confirm("开启审批", "/approvals on", fmt.Sprintf("会话 %d 的命令和权限详情可能发送到私聊。仍需逐次确认。", h.Current))
			if h.Approval.EnabledThread == e.ID {
				toggle = c.confirm("关闭审批", "/approvals off", "关闭飞书审批，未处理的请求请在原客户端核对。")
			}
			els = append(els, columns(home(), toggle))
		} else {
			els = append(els, menuText("先进入桌面或 CLI 会话，即可设置审批。"), columns(home(), c.button("历史会话", "/history", false)))
		}
	case "/search":
		title = "搜索会话"
		c.Search = "find_" + newToken()[:12]
		els = []component{{"tag": "form", "name": "search", "elements": []component{
			{"tag": "input", "name": "keyword", "required": true, "max_length": 80, "placeholder": plain("输入会话标题或目录关键词")},
			{"tag": "button", "name": c.Search, "form_action_type": "submit", "type": "primary", "width": "fill", "text": plain("搜索")},
		}}, columns(home(), c.button("全部会话", "/history", false))}
	case "/recent":
		title = "最近对话"
		els = []component{menuText(reply), columns(home(), c.button("历史会话", "/history", false))}
	case "/commands":
		title = "命令说明"
		els = []component{menuText(helpText), columns(home())}
	default:
		if cmd == "/status" || cmd == "/current" {
			title = "会话状态"
			c.WatchTurn = j.AwaitTurn
			status = reply
		}
		if cmd == "/new" || cmd == "/back" {
			els = append(els, menuText(reply))
		}
		els = append(els, menuText(status),
			columns(c.button("历史会话", "/history", true), c.button("搜索会话", "/search", false), c.button("最近对话", "/recent", false)),
			columns(c.button("会话状态", "/status", false), c.button("任务队列", "/queue", false), c.button("审批管理", "/approvals", false)))
		els = append(els, columns(c.button("会话管理", "/manage", false), c.button("模型设置", "/model", false), c.button("漏收检查", "/missed", false)))
		nav := []component{c.confirm("新对话", "/new", "下一条消息将进入新的独立只读会话。")}
		if h.HasPrevious {
			nav = append(nav, c.confirm("上一会话", "/back", "返回上一会话，可能沿用原工作目录和写入权限。"))
		}
		nav = append(nav, c.button("命令说明", "/commands", false))
		els = append(els, columns(nav...))
	}
	if j.AwaitTurn != "" && (title == "会话状态" || title == "命令菜单" || title == "任务队列") {
		actions := []component{c.button("刷新状态", "/status", false)}
		if canStop {
			actions = append(actions, c.confirm("停止本轮", "/stop-confirm", fmt.Sprintf("仅停止会话 %d 中由本次私聊提交的这一轮。中断后队列会暂停，后台命令可能仍在运行。", h.Current)))
		} else if !h.StopRequested && h.Delivery == nil {
			els = append(els, menuText("无法从此连接停止，请在原客户端核对。"))
		}
		els = append(els, columns(actions...))
	}
	return renderCard(title, subtitle, els)
}

// Only update the status page that was open for this turn. Navigating away
// clears WatchTurn, and a failed edit must never cause reply redelivery.
func (j *journal) finishStatus(ctx context.Context, turn string, write cardWriter) error {
	h := j.Private
	old := h.Actions
	if turn == "" || old.WatchTurn != turn || old.MessageID == "" || old.Until < time.Now().Unix() || j.AwaitTurn != "" || j.Cursor != turn {
		return nil
	}
	status, _ := j.privateCommand("/status")
	next := cardActions{MessageID: old.MessageID}
	card, err := j.panel(&next, "/status", "本轮已结束。\n"+status, false)
	if err != nil {
		return err
	}
	if _, err = write(ctx, "", old.MessageID, card); err != nil {
		log.Print("任务已结束，状态卡片更新未确认")
		return nil
	}
	next.UpdatedMS = time.Now().UnixMilli()
	h.Actions = next
	return j.save()
}

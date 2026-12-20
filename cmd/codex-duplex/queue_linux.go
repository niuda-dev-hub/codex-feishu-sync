package main

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
)

// Use the immutable Feishu event ID, never a position that shifts as the
// queue drains. Only the scoped hash is displayed in a private conversation.
func queueRef(id string) string {
	sum := sha256.Sum256([]byte("private-queue:" + id))
	return fmt.Sprintf("q%x", sum[:5])
}

const queuePageSize = 8

func (j *journal) queueCommand(fields []string) string {
	h := j.Private
	switch fields[0] {
	case "/pause":
		if len(fields) != 1 {
			return "请单独发送 /pause。"
		}
		h.Paused = true
		return "已暂停私聊队列。新消息只排队，已提交的任务继续运行并回传回复。用 /queue 查看，/resume 恢复。"
	case "/resume":
		if len(fields) != 1 {
			return "请单独发送 /resume。"
		}
		if j.Pending != "" || j.Interrupted != "" {
			return "提交结果或中断状态待核对，不能恢复。请先核对原会话并在本机处理。"
		}
		if e, ok := h.shared(h.Current); ok && len(j.Queue) > 0 {
			if h.Review[e.ID] {
				return h.reviewNotice()
			}
			if err := j.checkShared(e); err != nil {
				return "原目录或群绑定无法核对，未恢复。"
			}
		}
		if !h.Paused {
			return "私聊队列没有手动暂停。用 /status 查看当前状态。"
		}
		h.Paused = false
		return fmt.Sprintf("已解除手动暂停。%d 条消息等待按顺序提交，仍会检查会话状态和权限。", len(j.Queue))
	case "/cancel":
		if len(fields) != 2 {
			return "用 /queue 找到任务编号，再发送 /cancel 任务编号。只能撤回未提交的消息。"
		}
		target := strings.ToLower(fields[1])
		match := -1
		for i, r := range j.Queue {
			if queueRef(r.ID) != target {
				continue
			}
			if r.ID == j.Pending {
				return "该消息的提交结果未知，不能撤回。请核对原会话。"
			}
			if match >= 0 {
				return "任务编号冲突，未撤回。请在本机核对。"
			}
			match = i
		}
		if match < 0 {
			return "未找到这个排队任务。已提交的任务不能撤回，请用 /queue 查看最新列表。"
		}
		// Retain Seen so that a replay of the original event cannot revive it.
		delete(h.Files, j.Queue[match].ID)
		j.Queue = slices.Delete(j.Queue, match, match+1)
		return "已撤回 " + target + "，不会提交给 Codex。"
	default:
		page := 1
		if len(fields) > 1 {
			page = parseNumber(fields)
		}
		const size = queuePageSize
		pages := max(1, (len(j.Queue)+size-1)/size)
		if page < 1 || page > pages {
			return fmt.Sprintf("请输入 1 到 %d 之间的页码，例如 /queue 1。", pages)
		}
		status, _ := j.privateCommand("/status")
		if len(j.Queue) == 0 {
			return status + "\n没有等待提交的消息。"
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%s\n\n私聊队列 · 第 %d/%d 页", status, page, pages)
		start := (page - 1) * size
		for _, r := range j.Queue[start:min(start+size, len(j.Queue))] {
			state := "未提交"
			if r.ID == j.Pending {
				state = "结果未知 · 不能撤回"
			}
			fmt.Fprintf(&b, "\n%s　%s\n%s\n", queueRef(r.ID), state, clipped(r.Text, 48))
		}
		b.WriteString("\n/cancel 任务编号 撤回未提交消息")
		if page < pages {
			fmt.Fprintf(&b, "\n/queue %d 下一页", page+1)
		}
		return b.String()
	}
}

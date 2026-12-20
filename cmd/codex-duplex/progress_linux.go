package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
	"github.com/zhangwei/codex-feishu-sync/internal/events"
)

// Persist the receipt and token, never the streamed text.
type progressCard struct{ Turn, Message, Token string }
type progressWriter struct {
	write      cardWriter
	last, next time.Time
	rendered   string
}

func progressText(t appserver.Turn, delta string) string {
	var text, stage string
	var commands, changes, tools int
	for _, it := range t.Items {
		switch it["type"] {
		case "agentMessage":
			if part, _ := it["text"].(string); part != "" {
				text = part
			}
		case "commandExecution":
			commands++
			stage = "执行命令"
		case "fileChange":
			changes++
			stage = "更新文件"
		case "mcpToolCall", "webSearch", "dynamicToolCall":
			tools++
			stage = "调用工具"
		default:
			continue
		}
	}
	if delta != "" && !strings.HasSuffix(text, delta) {
		text = delta
	}
	if text != "" {
		stage = "正在回复"
	}
	if stage == "" {
		stage = "正在处理"
	}
	if commands+changes+tools > 0 {
		stage += fmt.Sprintf(" · 命令 %d · 文件操作 %d · 工具 %d", commands, changes, tools)
	}
	if text != "" {
		if sensitiveApproval.MatchString(text) {
			text = "预览可能包含敏感信息，已隐藏。"
		}
		r := []rune(strings.TrimSpace(text))
		if len(r) > 1000 {
			text = "…" + string(r[len(r)-1000:])
		}
		stage += "\n\n" + text
	}
	return stage
}

func (j *journal) showProgress(ctx context.Context, s session, t appserver.Turn, done bool) error {
	p, h := j.progress, j.Private
	if p == nil || h == nil || t.ID == "" || t.ID != j.AwaitTurn {
		return nil
	}
	a := h.Progress
	if a.Turn != t.ID {
		a = progressCard{Turn: t.ID, Token: newToken()}
		h.Progress = a
		p.rendered = ""
		p.next = time.Time{}
	}
	if done && a.Message == "" {
		return nil
	}
	now := time.Now()
	if !done && now.Before(p.next) {
		return nil
	}
	var delta string
	if stream, ok := s.(interface{ LiveText(string) string }); ok {
		delta = stream.LiveText(t.ID)
	}
	title, body := "任务进行中", progressText(t, delta)
	if done {
		title = "本轮结束"
		body = events.TurnStatus(t.Status)
	} else if h.StopRequested {
		title = "正在确认停止状态"
	}
	if !done && p.rendered == title+body && now.Sub(p.last) < 15*time.Second {
		return nil
	}
	sub := fmt.Sprintf("会话 %d · 排队 %d", h.Current, len(j.Queue))
	if h.TaskStarted > 0 {
		sub += fmt.Sprintf(" · %s", max(time.Duration(0), now.Sub(time.Unix(h.TaskStarted, 0))).Truncate(time.Second))
	}
	els := []component{menuText(body)}
	if !done {
		btn := component{"tag": "button", "type": "default", "width": "fill", "text": plain("查看状态与停止选项"), "behaviors": []component{{"type": "callback", "value": component{"history_action": a.Token}}}}
		els = append(els, btn)
	}
	card, err := renderCard(title, sub, els)
	if err != nil {
		return err
	}
	key := sha256.Sum256([]byte("dm-progress:" + t.ID))
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	id, err := p.write(bounded, fmt.Sprintf("%x", key[:16]), a.Message, card)
	if err != nil || id == "" {
		p.next = now.Add(15 * time.Second)
		log.Print("进度卡片更新未确认，保留最终回复通道")
		return nil
	}
	p.last, p.next, p.rendered = now, now.Add(1800*time.Millisecond), title+body
	if a.Message == "" {
		a.Message = id
		h.Progress = a
		return j.save()
	}
	return nil
}

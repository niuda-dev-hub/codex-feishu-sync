package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
	"github.com/zhangwei/codex-feishu-sync/internal/events"
)

const replySize = 3000

// Do not retain another plaintext copy of the reply. Match the complete
// terminal rendering before resuming at a persisted chunk boundary.
type replyProgress struct {
	Turn        string
	Digest      [32]byte
	Sent, Total int
}

type session interface {
	Status(context.Context) (string, error)
	Page(context.Context, string) ([]appserver.Turn, string, error)
	Submit(context.Context, string) (string, error)
}
type sender func(context.Context, string, string) error

// Fetch newest first up to the last durable turn. Never replay a truncated
// or reset history into a group if the checkpoint cannot be found.
func (j *journal) changes(ctx context.Context, s session) ([]appserver.Turn, error) {
	// A newly created private thread has no persisted rollout until the
	// first turn is accepted. thread/turns/list rejects this empty thread.
	if j.Private != nil && j.AwaitTurn == "" {
		return nil, nil
	}
	var turns []appserver.Turn
	cursor := ""
	for n := 0; n < 100; n++ {
		data, next, err := s.Page(ctx, cursor)
		if err != nil {
			return nil, err
		}
		for _, t := range data {
			if t.ID == "" {
				return nil, errors.New("missing turn ID")
			}
			if j.Private != nil {
				// Only the acknowledged turn belongs to the DM. Do not scan back
				// beyond its checkpoint, or save other clients' content.
				if t.ID == j.AwaitTurn {
					return []appserver.Turn{t}, nil
				}
				if t.ID == j.Cursor {
					return nil, nil
				}
				continue
			}
			if t.ID == j.Cursor {
				slices.Reverse(turns)
				return turns, nil
			}
			turns = append(turns, t)
			if !j.Initialized {
				return turns, nil
			}
		}
		if next == "" {
			if j.Private == nil && j.Initialized && j.Cursor != "" {
				return nil, errors.New("checkpoint missing, sync suspended")
			}
			slices.Reverse(turns)
			return turns, nil
		}
		cursor = next
	}
	return nil, errors.New("too many history pages")
}

func render(t appserver.Turn, own bool) string {
	var lines []string
	for _, it := range t.Items {
		switch it["type"] {
		case "userMessage":
			if own {
				continue
			}
			content, _ := it["content"].([]any)
			for _, part := range content {
				p, _ := part.(map[string]any)
				if text, _ := p["text"].(string); p["type"] == "text" && text != "" {
					lines = append(lines, "用户："+text)
				}
			}
		case "agentMessage":
			if it["phase"] == "commentary" {
				continue
			}
			if text, _ := it["text"].(string); text != "" {
				lines = append(lines, "Codex："+text)
			}
		}
	}
	lines = append(lines, events.TurnStatus(t.Status))
	return strings.Join(lines, "\n")
}

func (j *journal) sync(ctx context.Context, s session, send sender) error {
	status, err := s.Status(ctx)
	if err != nil {
		return err
	}
	// A subsequent desktop turn may already be active, or the daemon
	// may have unloaded the thread. Read only the acknowledged DM turn.
	collecting := j.Private != nil && j.AwaitTurn != ""
	if status != "idle" && !(collecting && (status == "active" || status == "notLoaded")) {
		if !j.Initialized {
			return errors.New("first binding needs a loaded idle test thread")
		}
		if status != "active" {
			return errors.New("open the bound session in Desktop")
		}
		return nil
	}
	turns, err := j.changes(ctx, s)
	if err != nil {
		return err
	}
	if !j.Initialized {
		if len(turns) > 0 {
			j.Cursor = turns[0].ID
		}
		j.Initialized = true
		return j.save()
	}
	if collecting && len(turns) == 0 && status == "active" {
		if live, ok := s.(interface{ LiveText(string) string }); ok && live.LiveText(j.AwaitTurn) != "" {
			return j.showProgress(ctx, s, appserver.Turn{ID: j.AwaitTurn, Status: "inProgress"}, false)
		}
	}
	for _, t := range turns {
		switch t.Status {
		case "completed", "failed", "interrupted":
			if collecting && j.Private.Delivery == nil {
				if err := j.showProgress(ctx, s, t, true); err != nil {
					return err
				}
			}
		default:
			if collecting {
				return j.showProgress(ctx, s, t, false)
			}
			return nil
		}
		own := t.ID == j.AwaitTurn
		body := render(t, own)
		text := []rune(body)
		var delivery *replyProgress
		if collecting && own && (len(text) > replySize || j.Private.Delivery != nil) {
			digest := sha256.Sum256([]byte(body))
			total := (len(text) + replySize - 1) / replySize
			delivery = j.Private.Delivery
			if delivery == nil {
				delivery = &replyProgress{Turn: t.ID, Digest: digest, Total: total}
				j.Private.Delivery = delivery
				if err := j.save(); err != nil {
					return err
				}
			}
			if delivery.Turn != t.ID || delivery.Digest != digest || delivery.Total != total || delivery.Sent < 0 || delivery.Sent >= total {
				return errors.New("分段回复内容变化，暂停发送，请核对原会话")
			}
		}
		for n := 0; len(text) > 0; n++ {
			size := min(len(text), replySize)
			if delivery != nil && n < delivery.Sent {
				text = text[size:]
				continue
			}
			key := sha256.Sum256(fmt.Appendf(nil, "%s/%s/%s/%d", j.Binding.Chat, j.Binding.Thread, t.ID, n))
			if err := send(ctx, fmt.Sprintf("%x", key[:16]), string(text[:size])); err != nil {
				return err
			}
			text = text[size:]
			if delivery != nil && len(text) > 0 {
				delivery.Sent = n + 1
				if err := j.save(); err != nil {
					return err
				}
			}
		}
		j.Cursor = t.ID
		if own {
			j.AwaitTurn = ""
			if j.Private != nil {
				j.Private.Progress = progressCard{}
				j.Private.Delivery = nil
				j.Private.TaskStarted = 0
				j.Private.StopRequested = false
			}
		}
		if t.Status == "interrupted" {
			j.Interrupted = t.ID
			log.Printf("会话中断，检查后台进程后用 -ack-interrupt %s 解除暂停", t.ID)
		}
		if err := j.save(); err != nil {
			return err
		}
		log.Printf("已同步一轮，状态 %s", t.Status)
	}
	// A recovery reader cannot submit the next queued task.
	if collecting || (j.Private != nil && j.Private.Paused) || j.Pending != "" || j.AwaitTurn != "" || j.Interrupted != "" || len(j.Queue) == 0 {
		return nil
	}
	// Recheck after potentially slow Feishu sends.
	status, err = s.Status(ctx)
	if err != nil || status != "idle" {
		return err
	}
	msg := j.Queue[0]
	j.Pending = msg.ID
	if err := j.save(); err != nil {
		return err
	}
	var turn string
	if j.Private != nil && (len(j.Private.Files[msg.ID]) > 0 || j.Private.Selection.Model != "") {
		provider, ok := s.(interface {
			SubmitWith(context.Context, string, appserver.TurnOptions) (string, error)
		})
		if !ok {
			return errors.New("当前连接不支持指定的输入")
		}
		turn, err = provider.SubmitWith(ctx, msg.Text, j.Private.options(msg.ID))
	} else {
		turn, err = s.Submit(ctx, msg.Text)
	}
	if err != nil || turn == "" {
		return fmt.Errorf("提交结果未知，已冻结 %s，请核对会话，禁止自动重试", msg.ID)
	}
	j.AwaitTurn = turn
	if j.Private != nil {
		delete(j.Private.Files, msg.ID)
		j.Private.TaskStarted = time.Now().Unix()
		j.Private.StopRequested = false
	}
	j.Queue = j.Queue[1:]
	j.Pending = ""
	log.Print("Codex 已确认接收")
	return j.save()
}

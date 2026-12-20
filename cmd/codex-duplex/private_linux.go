package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
)

const menuEvent = "application.bot.menu_v6"
const helpText = `直接发文字即可开始私聊，不用 @ 或添加前缀。私聊不会同步到群，默认使用只读工作区。

/new　新对话，保留原记录
/history　历史会话，发送 /use 2 可切换到第 2 个会话
/status　查看当前会话和排队数量
/help　使用帮助

仅支持文字和富文本中的文字。请勿发送密码或密钥。`

type privateThread struct{ ID, Title, Cursor string }
type privateHistory struct {
	Threads []privateThread
	Current int
}

func (l *lark) privateInput(m incoming, since int64) (request, bool) {
	if l.Owner == "" || l.App == "" {
		return request{}, false
	}
	if m.Type == menuEvent {
		ts, err := strconv.ParseInt(m.Timestamp, 10, 64)
		if err != nil || ts < since || m.AppID != l.App || m.Operator != l.Owner || m.EventID == "" {
			return request{}, false
		}
		command := map[string]string{"codex_new": "/new", "codex_history": "/history", "codex_status": "/status", "codex_help": "/help"}[m.EventKey]
		return request{"menu:" + m.EventID, command}, command != ""
	}
	ts, err := strconv.ParseInt(m.Created, 10, 64)
	if err != nil || ts < since || m.Type != "im.message.receive_v1" || m.ChatType != "p2p" || m.SenderType != "user" || m.Sender != l.Owner || m.ID == "" {
		return request{}, false
	}
	text := strings.TrimSpace(m.Content)
	if m.Kind != "text" && m.Kind != "post" {
		text = "/help"
	}
	return request{m.ID, text}, text != ""
}

func (h *privateHistory) list(page int) string {
	if len(h.Threads) == 0 {
		return "还没有历史会话。直接发文字即可开始。"
	}
	end := len(h.Threads) - (page-1)*10
	if page < 1 || page > len(h.Threads) || end < 1 {
		return "没有这一页。请发送 /history 查看最近会话。"
	}
	var b strings.Builder
	b.WriteString("历史会话 · 仅限私聊\n")
	for i := end; i > max(0, end-10); i-- {
		fmt.Fprintf(&b, "\n%d　%s", i, h.Threads[i-1].Title)
		if i == h.Current {
			b.WriteString(" · 当前")
		}
	}
	b.WriteString("\n\n发送 /use 编号 继续，例如 /use 1")
	if end > 10 {
		fmt.Fprintf(&b, "\n下一页 /history %d", page+1)
	}
	return b.String()
}
func (j *journal) privateCommand(text string) (string, bool) {
	h := j.Private
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return helpText, false
	}
	number := func() int {
		if len(fields) != 2 {
			return 0
		}
		n, _ := strconv.Atoi(fields[1])
		return n
	}
	switch fields[0] {
	case "/new", "/use":
		if j.Pending != "" || j.AwaitTurn != "" || j.Interrupted != "" || len(j.Queue) > 0 {
			return "当前还有待处理任务，暂时无法切换。请查看 /status。", false
		}
		next := 0
		if fields[0] == "/use" {
			next = number()
			if next < 1 || next > len(h.Threads) {
				return "请用 /history 查看私聊编号，再发送 /use 编号。", false
			}
		}
		if h.Current != 0 {
			h.Threads[h.Current-1].Cursor = j.Cursor
		}
		h.Current = next
		j.Cursor = ""
		if next == 0 {
			return "已切换到新对话。直接发送第一条消息即可，旧对话可从历史会话找回。", true
		}
		j.Cursor = h.Threads[next-1].Cursor
		return fmt.Sprintf("已切换至会话 %d · %s", next, h.Threads[next-1].Title), true
	case "/status":
		name := "新对话"
		if h.Current != 0 {
			name = fmt.Sprintf("会话 %d · %s", h.Current, h.Threads[h.Current-1].Title)
		}
		state := "空闲"
		switch {
		case j.Pending != "":
			state = "提交结果待核对，已暂停"
		case j.Interrupted != "":
			state = "会话中断，后台命令待核对，已暂停"
		case j.AwaitTurn != "":
			state = "已提交，等待回复"
		case len(j.Queue) > 0:
			state = "等待提交"
		}
		return fmt.Sprintf("%s\n%s · 排队 %d 条\n私聊独立 · 只读工作区", name, state, len(j.Queue)), false
	case "/history":
		page := 1
		if len(fields) > 1 {
			page = number()
		}
		return h.list(page), false
	default:
		return helpText, false
	}
}

func (j *journal) receivePrivate(ctx context.Context, req request, send sender) (bool, error) {
	if j.Seen[req.ID] {
		return false, nil
	}
	if !strings.HasPrefix(req.Text, "/") {
		return false, j.enqueue(req)
	}
	reply, reset := j.privateCommand(req.Text)
	j.Seen[req.ID] = true
	if err := j.save(); err != nil {
		return false, err
	}
	key := sha256.Sum256([]byte("private:" + req.ID))
	if err := send(ctx, fmt.Sprintf("%x", key[:16]), reply); err != nil {
		log.Print("私聊菜单回复未确认，可重新点击")
	}
	return reset, nil
}

func servePrivate(ctx context.Context, path string, j *journal, l *lark) error {
	cwd := filepath.Join(j.dir, "workspace")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		return err
	}
	if j.Private == nil {
		j.Private = &privateHistory{}
		j.Initialized = true
	}
	h := j.Private
	ctx, cancel := context.WithCancel(ctx)
	inbox := make(chan incoming, 32)
	stopped := make(chan error, 2)
	for _, key := range []string{"im.message.receive_v1", menuEvent} {
		go func() { stopped <- l.consume(ctx, key, inbox) }()
	}
	var s *appserver.Session
	closeSession := func() {
		if s != nil {
			s.Close()
			s = nil
		}
	}
	defer closeSession()
	defer func() { cancel(); <-stopped; <-stopped }()
	timer := time.NewTimer(0)
	defer timer.Stop()
	since := time.Now().UnixMilli()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-stopped:
			stopped <- err
			if ctx.Err() != nil {
				return nil
			}
			return err
		case m := <-inbox:
			req, ok := l.privateInput(m, since)
			if !ok {
				continue
			}
			reset, err := j.receivePrivate(ctx, req, l.sendPrivate)
			if err != nil {
				return err
			}
			if reset {
				closeSession()
			}
			timer.Reset(0)
			continue
		case <-timer.C:
		}
		if j.Pending != "" || j.Interrupted != "" || (len(j.Queue) == 0 && j.AwaitTurn == "") {
			continue
		}
		if s != nil {
			select {
			case <-s.Done():
				closeSession()
			default:
			}
		}
		if s == nil {
			var id string
			if h.Current != 0 {
				id = h.Threads[h.Current-1].ID
			}
			opened, thread, err := appserver.OpenPrivate(ctx, path, id, cwd)
			if err != nil {
				log.Print("私聊会话连接失败，稍后重试")
				timer.Reset(10 * time.Second)
				continue
			}
			s = opened
			if h.Current == 0 {
				title := []rune(strings.Join(strings.Fields(j.Queue[0].Text), " "))
				h.Threads = append(h.Threads, privateThread{ID: thread, Title: string(title[:min(len(title), 24)])})
				h.Current = len(h.Threads)
				if err := j.save(); err != nil {
					return err
				}
			}
		}
		if err := j.sync(ctx, s, l.sendPrivate); err != nil {
			if errors.Is(err, errPersistence) {
				return err
			}
			log.Printf("私聊同步暂停：%v", err)
			closeSession()
			timer.Reset(8 * time.Second)
			continue
		}
		timer.Reset(2 * time.Second)
	}
}

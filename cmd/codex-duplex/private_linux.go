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
const helpText = `直接发文字即可继续当前对话。已有会话沿用原目录和权限，其他客户端可见，默认在原客户端审批。

/menu　打开更多功能
/help　查看使用帮助
/commands　查看全部命令
/missed　检查近 24 小时漏收消息
/discard　清空尚未提交的暂存附件
/manage 编号　收藏、置顶或重命名
/model　选择模型与推理强度
/history　查看桌面、CLI 和飞书会话
/page 2　查看历史列表第 2 页
/search 关键词　搜索标题和工作目录
/info 2　查看第 2 号会话摘要
/use 2　进入第 2 号会话
/current　当前会话和目录
/recent　最近三轮可见对话
/back　返回上一个会话
/new　新建独立只读私聊
/status　查看状态和排队数量
/stop　查看本次私聊任务，确认后请求停止
/approvals　审批记录与开关（仅共享会话）
/queue　查看排队任务和任务编号
/cancel 任务编号　撤回未提交消息
/pause　暂停私聊提交，已提交任务继续
/resume　恢复私聊队列

不要发送密码、密钥或敏感对话。`

type privateThread struct{ ID, Title, Cursor string }
type privateHistory struct {
	LastGap       string
	Chat          string
	Staged        []attachment
	Files         map[string][]attachment
	Prefs         map[string]preference
	Selection     selection
	Progress      progressCard
	Paused        bool
	TaskStarted   int64
	StopRequested bool
	Delivery      *replyProgress `json:",omitempty"`
	Approval      approvalState
	Threads       []privateThread
	Current       int
	Previous      int
	HasPrevious   bool
	Review        map[string]bool
	Shared        map[string]appserver.Entry
	Actions       cardActions
	Filter, Query string
}

func (l *lark) privateInput(m incoming, since int64) (request, bool) {
	if l.Owner == "" || l.App == "" {
		return request{}, false
	}
	if m.Type == menuEvent {
		ts, err := eventMillis(m.Timestamp)
		if err != nil || ts < since || m.AppID != l.App || m.Operator != l.Owner || m.EventID == "" {
			return request{}, false
		}
		command := menuCommands[m.EventKey]
		return request{"menu:" + m.EventID, command}, command != ""
	}
	ts, err := strconv.ParseInt(m.Created, 10, 64)
	if err != nil || ts < since || (m.AppID != "" && m.AppID != l.App) || m.Type != "im.message.receive_v1" || m.ChatType != "p2p" || m.SenderType != "user" || m.Sender != l.Owner || m.ID == "" {
		return request{}, false
	}
	text := strings.TrimSpace(m.Content)
	if m.Kind != "text" && m.Kind != "post" {
		text = "/help"
	}
	return request{m.ID, text}, text != ""
}

func (j *journal) privateCommand(text string) (string, bool) {
	h := j.Private
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return helpText, false
	}
	switch fields[0] {
	case "/approvals":
		return h.approvalCommand(fields), false
	case "/queue", "/cancel", "/pause", "/resume":
		return j.queueCommand(fields), false
	case "/discard":
		h.Staged = nil
		return "已清空暂存附件，排队任务不变。", false
	case "/new", "/use":
		if len(h.Staged) > 0 {
			return "有暂存附件，请先发送处理要求或 /discard 清空。", false
		}
		if j.Pending != "" || j.AwaitTurn != "" || j.Interrupted != "" || len(j.Queue) > 0 {
			return "当前还有待处理任务，暂时无法切换。请查看 /status。", false
		}
		next := 0
		if fields[0] == "/use" {
			next = parseNumber(fields)
			if next < 1 || next > len(h.Threads) {
				return "请用 /history 查看私聊编号，再发送 /use 编号。", false
			}
		}
		if h.Current != 0 {
			h.Threads[h.Current-1].Cursor = j.Cursor
		}
		if next == 0 {
			h.Selection = selection{}
		}
		if next != h.Current {
			h.Selection = selection{}
			h.Approval.EnabledThread = ""
			h.Previous = h.Current
			h.HasPrevious = true
		}
		h.Current = next
		j.Cursor = ""
		if next == 0 {
			return "已切换到新对话。直接发送第一条消息即可，旧对话可从历史会话找回。", true
		}
		j.Cursor = h.Threads[next-1].Cursor
		if e, ok := h.shared(next); ok {
			return fmt.Sprintf("已选中 %d · %s\n%s · %s\n%s\n消息会进入原会话，沿用原权限。运行中会排队，默认在原客户端审批。", next, h.label(next), e.Source, stateLabel(e.Status), e.CWD), true
		}
		return fmt.Sprintf("已切换至会话 %d · %s", next, h.label(next)), true
	case "/status":
		name := "新对话"
		if h.Current != 0 {
			name = fmt.Sprintf("会话 %d · %s", h.Current, h.label(h.Current))
		}
		state := "私聊队列空闲"
		switch {
		case j.Pending != "":
			state = "提交结果待核对，已暂停"
		case j.Interrupted != "":
			state = "会话中断，后台命令待核对，已暂停"
		case j.AwaitTurn != "":
			state = "已提交，等待回复"
			if h.StopRequested {
				state = "已请求停止，等待最终状态"
			}
			if h.Delivery != nil {
				state = fmt.Sprintf("回复发送中 · 已确认 %d/%d 段", h.Delivery.Sent, h.Delivery.Total)
			}
			if h.TaskStarted > 0 {
				state += fmt.Sprintf(" · 已提交 %s", max(time.Duration(0), time.Since(time.Unix(h.TaskStarted, 0))).Truncate(time.Second))
			}
		case h.Paused:
			state = "已手动暂停"
		case len(j.Queue) > 0:
			state = "等待提交"
		}
		mode := "独立私聊 · 只读工作区"
		if _, ok := h.shared(h.Current); ok {
			mode = "共享会话 · 沿用原权限"
			if h.Approval.EnabledThread != "" {
				mode += " · 私聊审批已开启"
			}
		}
		if e, ok := h.shared(h.Current); ok && h.Review[e.ID] {
			state += " · 权限待核对"
		}
		if h.Paused {
			mode += "\n提交已暂停 · /resume 恢复"
		}
		if len(h.Staged) > 0 {
			mode += fmt.Sprintf("\n已暂存 %d 个附件 · /discard 清空", len(h.Staged))
		}
		if h.Selection.Model != "" {
			mode += "\n模型 · " + h.modelLabel()
		}
		if len(j.Queue) > 0 {
			mode += "\n/queue 查看或撤回"
		}
		return fmt.Sprintf("%s\n%s · 队列 %d 条\n%s", name, state, len(j.Queue), mode), false
	default:
		return helpText, false
	}
}

type taskController interface {
	OwnsTurn(string, string) bool
	InterruptSubmitted(context.Context, string, string) error
}

func (j *journal) canStop(c taskController) bool {
	h := j.Private
	if c == nil || h.Current <= 0 || h.Current > len(h.Threads) || h.Delivery != nil || h.StopRequested || j.Pending != "" || j.Interrupted != "" || j.AwaitTurn == "" {
		return false
	}
	if e, ok := h.shared(h.Current); ok && (h.Review[e.ID] || j.checkShared(e) != nil) {
		return false
	}
	return c.OwnsTurn(h.Threads[h.Current-1].ID, j.AwaitTurn)
}

func (j *journal) receivePrivate(ctx context.Context, req request, send sender, d *directory, writeCard cardWriter, control taskController) (bool, error) {
	if j.Seen[req.ID] {
		return false, nil
	}
	if !strings.HasPrefix(req.Text, "/") {
		if err := j.enqueue(req); err != nil {
			return false, err
		}
		shared, ok := j.Private.shared(j.Private.Current)
		if j.Private.Paused || j.Pending != "" || j.Interrupted != "" || j.AwaitTurn != "" || len(j.Queue) > 1 || (ok && shared.Status == "active") {
			key := sha256.Sum256([]byte("queued:" + req.ID))
			ref := queueRef(req.ID)
			note := "已排队 " + ref + "，提交前可发送 /cancel " + ref
			if j.Private.Paused {
				note += "\n已手动暂停，发送 /resume 恢复。"
			}
			if j.Pending != "" || j.Interrupted != "" {
				note += "\n当前任务待核对，队列已暂停。"
			}
			if err := send(ctx, fmt.Sprintf("%x", key[:16]), note); err != nil {
				log.Print("排队提示发送未确认")
			}
		}
		return false, nil
	}
	d.page = nil
	d.canEnter = false
	h := j.Private
	callback := strings.HasPrefix(req.ID, "card:")
	prev := h.Actions
	panel := callback && prev.Stamp != ""
	openStop := req.Text == "/stop"
	if openStop {
		req.Text = "/status"
	}
	switch req.Text {
	case "/menu", "/help", "/search", "/queue", "/approvals", "/status", "/commands":
		panel = true
	case "/recent":
		panel = panel || strings.HasPrefix(req.ID, "menu:")
	}
	stale := callback && prev.Stamp != "" && menuMutation(req.Text) && prev.Stamp != j.menuStamp()
	if stale {
		req.Text = "/stale"
	}
	if callback {
		h.Filter, h.Query = prev.Filter, prev.Query
	}
	// Only source tabs may reuse recent index metadata. Refresh, previews
	// and all selection/submission paths always perform fresh checks.
	d.allowCache = callback && strings.HasPrefix(req.Text, "/history ")
	reply, reset := d.command(ctx, j, req.Text)
	if openStop && j.AwaitTurn == "" {
		reply = "当前没有可停止的私聊任务。\n" + reply
	}
	if req.Text == "/stop-confirm" && panel && prev.MessageID != "" {
		req.Text = "/status"
		reply = "当前任务无法停止，请回原客户端核对。"
		if j.canStop(control) {
			// Commit the intent before sending. Never replay an uncertain interrupt.
			h.StopRequested = true
			j.Seen[req.ID] = true
			if err := j.save(); err != nil {
				return false, err
			}
			err := control.InterruptSubmitted(ctx, h.Threads[h.Current-1].ID, j.AwaitTurn)
			reply = "停止请求已受理，请等待最终状态。后台命令可能仍在运行。"
			if errors.Is(err, appserver.ErrUnavailable) {
				h.StopRequested = false
				reply = "未能确认该轮仍在运行，未发送停止请求。请刷新状态。"
			} else if err != nil {
				reply = "停止结果未知，不会自动重试，请在原客户端核对。"
			}
		}
	}
	d.allowCache = false
	if reset && h.Paused {
		reply += "\n私聊仍处于手动暂停状态。发送 /resume 恢复。"
	}
	if stale {
		reply = "会话或队列已变化，本次操作未执行。请核对后重新选择。"
	}
	selecting := reset && !panel
	if selecting && prev.Stamp == "" && prev.MessageID != "" && prev.Until >= time.Now().Unix() {
		h.Filter, h.Query = prev.Filter, prev.Query
		d.command(ctx, j, fmt.Sprintf("/page %d", max(1, prev.Page)))
	}
	var card string
	var err error
	next := prev
	if prev.Until < time.Now().Unix() {
		next = cardActions{}
	}
	if writeCard != nil {
		switch {
		case d.lark != nil && (req.Text == "/missed" || strings.HasPrefix(req.Text, "/missed ") || callback && strings.HasPrefix(req.Text, "/restore ")):
			card, reply, err = j.missedCard(ctx, d.lark, &next, req.Text, callback)
		case optionsCommand(req.Text):
			card, reply, err = j.optionsCard(ctx, d, &next, req.Text, callback)
		case d.page != nil:
			card, err = d.page.card(&next)
		case panel:
			if strings.HasPrefix(req.Text, "/search ") || req.Text == "/history" {
				card, err = j.panel(&next, "/status", reply, j.canStop(control))
			} else {
				card, err = j.panel(&next, req.Text, reply, j.canStop(control))
			}
		case callback && strings.HasPrefix(req.Text, "/info "):
			n := parseNumber(strings.Fields(req.Text))
			next.Until = time.Now().Add(30 * time.Minute).Unix()
			card, err = next.summaryCard(n, reply, d.canEnter)
		}
		if err != nil {
			return false, err
		}
	}
	j.Seen[req.ID] = true
	// Save the choice before acknowledging it. Keep the previous buttons live
	// until the API confirms the replacement.
	if err := j.save(); err != nil {
		return false, err
	}
	key := sha256.Sum256([]byte("private:" + req.ID))
	if card != "" {
		id, err := writeCard(ctx, fmt.Sprintf("%x", key[:16]), next.MessageID, card)
		if err == nil {
			next.MessageID = id
			next.UpdatedMS = time.Now().UnixMilli()
			h.Actions = next
			if err := j.save(); err != nil {
				return false, err
			}
			if !selecting {
				return reset, nil
			}
		} else {
			log.Print("历史卡片操作未确认")
			if next.MessageID != "" {
				// Allow an explicit menu reopen to recover a recalled card.
				h.Actions = cardActions{}
				if err := j.save(); err != nil {
					return false, err
				}
				if !selecting && !menuMutation(req.Text) {
					reply = "卡片更新未确认，请从菜单重新打开。"
				}
			}
		}
	}
	if err := send(ctx, fmt.Sprintf("t%x", key[:16]), reply); err != nil {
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
	j.progress = &progressWriter{write: l.writeCard}
	desk := &approvalDesk{cards: map[*appserver.Approval]*approvalCard{}, write: l.writeCard}
	// Retire any orphan cards on the first pass and retry failed edits.
	defer func() {
		if len(h.Approval.Open) == 0 {
			return
		}
		cleanup, stop := context.WithTimeout(context.Background(), 4*time.Second)
		defer stop()
		for id := range h.Approval.Open {
			if cleanup.Err() != nil {
				break
			}
			if err := desk.retire(cleanup, j, id, "桥接已停止，请在原客户端核对。"); err != nil {
				break
			}
		}
	}()
	ctx, cancel := context.WithCancel(ctx)
	inbox := make(chan incoming, 32)
	d := &directory{lark: l, path: path, list: appserver.Catalog}
	stopped := make(chan error, 3)
	for _, key := range []string{"im.message.receive_v1", menuEvent, cardEvent} {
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
	defer func() { cancel(); <-stopped; <-stopped; <-stopped }()
	timer := time.NewTimer(0)
	defer timer.Stop()
	maintenance := time.NewTicker(time.Minute)
	defer maintenance.Stop()
	checkGap := time.NewTimer(12 * time.Second)
	defer checkGap.Stop()
	since := time.Now().UnixMilli()
	for {
		if ctx.Err() != nil {
			return nil
		}
		if err := desk.sync(ctx, j, s); err != nil {
			return err
		}
		select {
		case <-checkGap.C:
			if j.AwaitTurn == "" && len(j.Queue) == 0 && (h.Chat != "" || h.Actions.MessageID != "") {
				list, _, err := l.scanMissed(ctx, j, time.Now().Add(-10*time.Second))
				if err != nil {
					log.Print("私聊漏收检查未确认，可用 /missed 重试")
				} else if len(list) > 0 && h.LastGap != list[0].ID {
					h.LastGap = list[0].ID
					if err := j.save(); err != nil {
						return err
					}
					notifyPrivate(ctx, l, "gap:"+h.LastGap, "发现可能漏收的私聊消息。用 /missed 核对，未自动执行。")
				}
			}
			checkGap.Reset(5 * time.Minute)
			continue
		case <-maintenance.C:
			continue
		case <-s.ApprovalUpdates():
			continue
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
			if m.Type == cardEvent {
				handled, err := desk.click(ctx, j, l, s, m, since)
				if err != nil {
					return err
				}
				if handled {
					continue
				}
				req, ok = h.callback(l, m, since)
			}
			if !ok {
				continue
			}
			if j.Seen[req.ID] {
				continue
			}
			if e, shared := h.shared(h.Current); shared && !strings.HasPrefix(req.Text, "/") {
				if h.Review[e.ID] {
					notifyPrivate(ctx, l, req.ID, h.reviewNotice())
					continue
				}
				if err := j.checkShared(e); err != nil {
					notifyPrivate(ctx, l, req.ID, "原目录或群绑定已变化，未提交。请重新选择会话。")
					continue
				}
				if !h.Paused && s == nil && j.AwaitTurn == "" && j.Pending == "" && j.Interrupted == "" {
					var err error
					s, err = appserver.OpenShared(ctx, path, e.ID, e.CWD, true)
					if err != nil {
						notice := "无法核对原会话，未提交。请在原客户端打开后再试。"
						if errors.Is(err, appserver.ErrPolicy) {
							if err := j.requireReview(e.ID); err != nil {
								return err
							}
							notice = h.reviewNotice()
						}
						notifyPrivate(ctx, l, req.ID, notice)
						continue
					}
				}
			}
			if handled, err := j.mediaInput(ctx, l, m, &req); err != nil {
				return err
			} else if handled {
				continue
			}
			started := time.Now()
			reset, err := j.receivePrivate(ctx, req, l.sendPrivate, d, l.writeCard, s)
			if m.Type == cardEvent {
				ts, _ := eventMillis(m.Timestamp)
				log.Printf("卡片回调到处理 %dms，处理耗时 %dms", started.UnixMilli()-ts, time.Since(started).Milliseconds())
			}
			if err != nil {
				return err
			}
			if reset || (h.Paused && j.AwaitTurn == "") {
				closeSession()
			}
			timer.Reset(0)
			continue
		case <-timer.C:
		}
		if j.Pending != "" || j.Interrupted != "" || ((h.Paused || len(j.Queue) == 0) && j.AwaitTurn == "") {
			continue
		}
		if s != nil {
			select {
			case <-s.Done():
				closeSession()
			default:
			}
		}
		waitingFor := j.AwaitTurn
		collecting := waitingFor != ""
		if collecting && s == nil {
			reader, err := j.openReplyReader(ctx, path, cwd)
			if err != nil {
				log.Print("私聊回复只读重连失败，保留已确认轮次，稍后重试")
				timer.Reset(10 * time.Second)
				continue
			}
			s = reader
		}
		if s == nil {
			var id string
			if h.Current != 0 {
				id = h.Threads[h.Current-1].ID
			}
			var opened *appserver.Session
			var thread string
			var err error
			if e, shared := h.shared(h.Current); shared {
				if h.Review[id] {
					continue
				}
				if err = j.checkShared(e); err == nil {
					opened, err = appserver.OpenShared(ctx, path, id, e.CWD, true)
				}
				if err != nil {
					if errors.Is(err, appserver.ErrPolicy) {
						if err := j.requireReview(id); err != nil {
							return err
						}
						notifyPrivate(ctx, l, "review:"+id, h.reviewNotice())
						continue
					}
					log.Print("共享会话恢复未通过，暂停队列")
					notifyPrivate(ctx, l, "blocked:"+id, "共享会话恢复未通过，已暂停。请在原客户端核对后重启私聊服务。")
					continue
				}
			} else {
				opened, thread, err = appserver.OpenPrivate(ctx, path, id, cwd)
			}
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
		if e, shared := h.shared(h.Current); shared && j.checkShared(e) != nil {
			closeSession()
			continue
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
		if !collecting && j.canApprove() {
			if err := s.FollowApprovals(ctx, j.AwaitTurn); err != nil {
				log.Print("审批订阅未确认，保留原客户端处理")
			}
		}
		if collecting && j.AwaitTurn == "" {
			if err := j.finishStatus(ctx, waitingFor, l.writeCard); err != nil {
				return err
			}
			// Close any read-only reader and repeat the normal permission checks
			// before submitting the next queued message.
			closeSession()
			timer.Reset(0)
			continue
		}
		if _, shared := h.shared(h.Current); shared && len(j.Queue) == 0 && j.AwaitTurn == "" {
			closeSession()
		}
		timer.Reset(2 * time.Second)
	}
}

func notifyPrivate(ctx context.Context, l *lark, id, text string) {
	key := sha256.Sum256([]byte("notice:" + id))
	if err := l.sendPrivate(ctx, fmt.Sprintf("%x", key[:16]), text); err != nil {
		log.Print("私聊状态发送未确认")
	}
}

// openReplyReader never starts or resumes a thread. Even if the daemon
// disconnected after accepting a turn, only the saved thread can be read.
func (j *journal) openReplyReader(ctx context.Context, path, cwd string) (*appserver.Session, error) {
	h := j.Private
	if h == nil || h.Current < 1 || h.Current > len(h.Threads) || j.AwaitTurn == "" || j.Pending != "" || j.Interrupted != "" {
		return nil, appserver.ErrUnavailable
	}
	id := h.Threads[h.Current-1].ID
	if e, shared := h.shared(h.Current); shared {
		if e.ID != id || h.Review[id] || j.checkShared(e) != nil {
			return nil, appserver.ErrUnavailable
		}
		cwd = e.CWD
	}
	return appserver.OpenShared(ctx, path, id, cwd, false)
}

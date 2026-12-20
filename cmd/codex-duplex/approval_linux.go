package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
)

// Persist only audit metadata and the IDs needed to retire cards after a
// restart. Neither callback tokens nor command/patch bodies survive the socket.
type approvalLog struct {
	At                int64
	Number            int
	Kind, Ref, Action string
}
type approvalState struct {
	EnabledThread string
	Open          map[string]string
	Log           []approvalLog
}

func (h *privateHistory) approvalCommand(f []string) string {
	a := &h.Approval
	if len(f) == 2 && f[1] == "off" {
		a.EnabledThread = ""
		return "已关闭飞书审批。未处理的请求请在原客户端核对。"
	}
	if len(f) == 2 && f[1] == "on" {
		e, ok := h.shared(h.Current)
		if !ok || e.ID == "" {
			return "请先选择一个桌面或 CLI 共享会话。独立只读私聊不接收审批。"
		}
		a.EnabledThread = e.ID
		return fmt.Sprintf("已为会话 %d 开启私聊审批，仅适用于此后从飞书提交的任务。命令和权限详情可能出现在飞书。切换会话后关闭。", h.Current)
	}
	if len(f) != 1 {
		return "使用 /approvals on 开启，/approvals off 关闭，/approvals 查看最近记录。"
	}
	status := "已关闭"
	if e, ok := h.shared(h.Current); ok && a.EnabledThread == e.ID {
		status = "已开启"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "飞书审批%s · 待处理 %d\n/approvals on 开启 · /approvals off 关闭", status, len(a.Open))
	for i := len(a.Log) - 1; i >= 0 && i >= len(a.Log)-8; i-- {
		r := a.Log[i]
		fmt.Fprintf(&b, "\n%s · 会话 %d · %s %s · %s", time.Unix(r.At, 0).Format("01-02 15:04"), r.Number, r.Kind, r.Ref, r.Action)
	}
	return b.String()
}

type approvalSocket interface {
	Approvals(string) []*appserver.Approval
	Decide(*appserver.Approval, string) error
}
type approvalCard struct {
	ref, kind, message string
	number             int
	choices            map[string]string
}
type approvalDesk struct {
	cards   map[*appserver.Approval]*approvalCard
	retired map[*appserver.Approval]bool
	retryAt time.Time
	write   cardWriter
}

func newToken() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
func (j *journal) recordApproval(c *approvalCard, action string) error {
	a := &j.Private.Approval
	a.Log = append(a.Log, approvalLog{time.Now().Unix(), c.number, c.kind, c.ref, action})
	if len(a.Log) > 200 {
		a.Log = a.Log[len(a.Log)-200:]
	}
	return j.save()
}

var sensitiveApproval = regexp.MustCompile(`(?i)(authorization|bearer[[:space:]]|password|passwd|secret|token|api[_-]?key|private key|sk-[a-z0-9_-]{12}|gh[pousr]_|://[^/\s]+@|\.env\b)`)

func approvalBody(a *appserver.Approval) (kind, body string, complete bool) {
	var b strings.Builder
	add := func(label, value string) {
		if value != "" && value != "null" {
			fmt.Fprintf(&b, "%s\n%s\n\n", label, value)
		}
	}
	add("原因", a.Reason)
	add("环境", a.EnvironmentID)
	add("工作目录", a.CWD)
	switch a.Method {
	case appserver.CommandApproval:
		kind = "命令"
		add("执行命令", a.Command)
		add("网络范围", string(a.NetworkApprovalContext))
		add("附加权限", string(a.AdditionalPermissions))
		complete = (len(a.Kind) == 0 || string(a.Kind) == `"command"` || string(a.Kind) == "null") && a.Command != "" && a.CWD != ""
	case appserver.FileApproval:
		kind = "文件变更"
		add("授权目录", a.GrantRoot)
		add("全部变更", string(a.Changes))
		var changes []struct {
			Path string
			Diff *string
			Kind json.RawMessage
		}
		complete = json.Unmarshal(a.Changes, &changes) == nil && len(changes) > 0
		for _, ch := range changes {
			if ch.Path == "" || ch.Diff == nil || len(ch.Kind) == 0 || string(ch.Kind) == "null" {
				complete = false
			}
		}
	case appserver.PermissionsApproval:
		kind = "本轮权限"
		add("申请范围", string(a.Permissions))
		var permissions map[string]json.RawMessage
		complete = a.CWD != "" && json.Unmarshal(a.Permissions, &permissions) == nil && len(permissions) > 0
		for k := range permissions {
			if k != "network" && k != "fileSystem" {
				complete = false
			}
		}
	}
	body = strings.TrimSpace(b.String())
	if !complete || len(body) > 3500 || sensitiveApproval.MatchString(body) || strings.IndexFunc(body, func(r rune) bool {
		return unicode.Is(unicode.Cf, r) || (unicode.IsControl(r) && r != '\n' && r != '\t')
	}) >= 0 {
		return kind, "详情敏感、过长或不完整。请在原客户端核对并处理。", false
	}
	return kind, body, true
}

func approvalView(a *appserver.Approval, c *approvalCard) (string, error) {
	kind, body, complete := approvalBody(a)
	c.kind = kind
	c.choices = map[string]string{}
	elements := []component{{"tag": "div", "text": plain(body)}}
	var buttons []component
	add := func(decision, label, style string) {
		if !complete || !a.Allows(decision) {
			return
		}
		token := newToken()
		c.choices[token] = decision
		buttons = append(buttons, component{"tag": "button", "type": style, "width": "fill", "text": plain(label),
			"confirm":   component{"title": plain("确认" + label + "？"), "text": plain(fmt.Sprintf("会话 %d · %s · %s。请核对卡片中的完整操作。", c.number, c.kind, c.ref))},
			"behaviors": []component{{"type": "callback", "value": component{"approval_action": token}}}})
	}
	if a.Allows("decline") {
		add("decline", "拒绝", "default")
	} else {
		add("cancel", "拒绝并中断本轮", "danger")
	}
	label := "仅允许这一次"
	if a.Method == appserver.PermissionsApproval {
		label = "授权至本轮结束"
	}
	add("accept", label, "primary")
	if len(buttons) > 0 {
		elements = append(elements, columns(buttons...))
	} else if complete {
		elements = append(elements, component{"tag": "div", "text": plain("请在原客户端处理。")})
	}
	return renderCard("审批 · "+kind, fmt.Sprintf("会话 %d · %s · %s 前有效", c.number, c.ref, a.Expires.Local().Format("15:04:05")), elements)
}

func (d *approvalDesk) retire(ctx context.Context, j *journal, id, reason string) error {
	if id == "" {
		return nil
	}
	card, err := renderCard("审批已关闭", "当前卡片不可再操作", []component{{"tag": "div", "text": plain(reason)}})
	if err != nil {
		return err
	}
	if _, err = d.write(ctx, "", id, card); err != nil {
		d.retryAt = time.Now().Add(time.Minute)
		log.Print("审批卡片关闭未确认，原按钮已失效")
		return nil
	}
	delete(j.Private.Approval.Open, id)
	return j.save()
}

func (j *journal) canApprove() bool {
	h := j.Private
	e, ok := h.shared(h.Current)
	return ok && e.ID != "" && h.Approval.EnabledThread == e.ID && j.AwaitTurn != "" && j.Pending == "" && j.Interrupted == "" && !h.Review[e.ID] && j.checkShared(e) == nil
}

func (d *approvalDesk) sync(ctx context.Context, j *journal, s approvalSocket) error {
	h := j.Private
	if d.retired == nil || (j.AwaitTurn == "" && len(d.retired) > 0) {
		d.retired = make(map[*appserver.Approval]bool)
	}
	if len(h.Approval.Open) > 0 && time.Now().After(d.retryAt) {
		for id := range h.Approval.Open {
			active := false
			for _, c := range d.cards {
				if c.message == id {
					active = true
					break
				}
			}
			if !active {
				if err := d.retire(ctx, j, id, "审批连接已失效，请在原客户端核对。"); err != nil {
					return err
				}
				break
			}
		}
	}
	live := map[*appserver.Approval]bool{}
	if s != nil && j.canApprove() {
		for _, a := range s.Approvals(j.AwaitTurn) {
			if a.ThreadID == h.Approval.EnabledThread && a.TurnID == j.AwaitTurn && time.Now().Before(a.Expires) {
				live[a] = true
			}
		}
	}
	for a, c := range d.cards {
		if live[a] {
			continue
		}
		delete(d.cards, a)
		d.retired[a] = true
		reason := "请求已处理或失效，请以原客户端为准。"
		if !time.Now().Before(a.Expires) {
			reason = "飞书审批已超时，未自动授权。请在原客户端处理。"
		}
		if err := j.recordApproval(c, reason); err != nil {
			return err
		}
		if err := d.retire(ctx, j, c.message, reason); err != nil {
			return err
		}
	}
	for a := range live {
		if d.cards[a] != nil || d.retired[a] {
			continue
		}
		c := &approvalCard{number: h.Current, ref: newToken()[:10]}
		raw, err := approvalView(a, c)
		if err != nil {
			return err
		}
		d.cards[a] = c
		key := sha256.Sum256([]byte(c.ref))
		id, err := d.write(ctx, fmt.Sprintf("%x", key[:16]), "", raw)
		if err != nil || id == "" {
			if err := j.recordApproval(c, "卡片发送未确认，请在原客户端处理"); err != nil {
				return err
			}
			continue
		}
		c.message = id
		if h.Approval.Open == nil {
			h.Approval.Open = map[string]string{}
		}
		h.Approval.Open[id] = c.ref
		if err := j.recordApproval(c, "收到申请"); err != nil {
			return err
		}
	}
	return nil
}

func (d *approvalDesk) click(ctx context.Context, j *journal, l *lark, s approvalSocket, m incoming, since int64) (bool, error) {
	var v struct {
		Token string `json:"approval_action"`
	}
	if json.Unmarshal([]byte(m.ActionValue), &v) != nil || v.Token == "" {
		return false, nil
	}
	ts, err := eventMillis(m.Timestamp)
	key := "card:" + m.EventID
	if err != nil || ts < since || m.Type != cardEvent || (m.AppID != "" && m.AppID != l.App) || m.EventID == "" || m.ID == "" || m.CardOperator == "" || m.CardOperator != l.Owner || m.ActionTag != "button" || j.Seen[key] || s == nil || !j.canApprove() {
		return true, nil
	}
	for a, c := range d.cards {
		choice := c.choices[v.Token]
		if c.message != m.ID || choice == "" || a.ThreadID != j.Private.Approval.EnabledThread || a.TurnID != j.AwaitTurn || !time.Now().Before(a.Expires) {
			continue
		}
		j.Seen[key] = true
		delete(d.cards, a)
		d.retired[a] = true
		label := map[string]string{"accept": "允许", "decline": "拒绝", "cancel": "拒绝并中断本轮"}[choice]
		if err := j.recordApproval(c, "用户选择"+label); err != nil {
			return true, err
		}
		reason := "已发送决定，最终结果以原客户端为准。"
		if err := s.Decide(a, choice); err != nil {
			reason = "提交结果未知，未重试。请在原客户端核对。"
			if errors.Is(err, appserver.ErrUnavailable) {
				reason = "请求已处理或失效，未提交。"
			}
		}
		if err := j.recordApproval(c, reason); err != nil {
			return true, err
		}
		return true, d.retire(ctx, j, c.message, reason)
	}
	return true, nil
}

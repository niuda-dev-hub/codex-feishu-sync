package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type lark struct {
	profile string
	binding
	botID string
}

func (l *lark) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "lark-cli", append([]string{"--profile", l.profile}, args...)...)
	cmd.Env = append(os.Environ(), "LARKSUITE_CLI_NO_UPDATE_NOTIFIER=1", "LARKSUITE_CLI_NO_SKILLS_NOTIFIER=1")
	return cmd
}

type members struct {
	Users []struct {
		ID string `json:"member_id"`
	}
	Bots []struct {
		App string `json:"app_id"`
		ID  string `json:"member_id"`
	}
	Truncations []json.RawMessage
	More        bool `json:"has_more"`
}

func (m members) valid(b binding) bool {
	return !m.More && len(m.Truncations) == 0 && len(m.Users) == 1 && m.Users[0].ID == b.Owner && len(m.Bots) == 1 && m.Bots[0].App == b.App && m.Bots[0].ID != ""
}
func (l *lark) verifyProfile(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	profile, err := l.command(ctx, "whoami").Output()
	var identity struct {
		App string `json:"appId"`
	}
	if err != nil || json.Unmarshal(profile, &identity) != nil || identity.App != l.App {
		return errors.New("飞书 profile 与指定应用不匹配")
	}
	return nil
}
func (l *lark) verify(ctx context.Context) error {
	if err := l.verifyProfile(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	data, err := l.command(ctx, "im", "+chat-members-list", "--as", "bot", "--chat-id", l.Chat, "--page-all").Output()
	var r struct {
		OK   bool
		Data members
	}
	if err != nil || json.Unmarshal(data, &r) != nil || !r.OK || !r.Data.valid(l.binding) {
		return errors.New("无法确认群里只有指定 Owner 与专用机器人")
	}
	l.botID = r.Data.Bots[0].ID
	return nil
}
func (l *lark) send(ctx context.Context, key, text string) error {
	if err := l.verify(ctx); err != nil {
		return err
	}
	return l.sendText(ctx, "--chat-id", l.Chat, key, text)
}
func (l *lark) sendPrivate(ctx context.Context, key, text string) error {
	if err := l.verifyProfile(ctx); err != nil {
		return err
	}
	return l.sendText(ctx, "--user-id", l.Owner, key, text)
}
func (l *lark) sendText(ctx context.Context, flag, recipient, key, text string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := l.command(ctx, "im", "+messages-send", "--as", "bot", flag, recipient, "--idempotency-key", key, "--text", "-")
	cmd.Stdin = strings.NewReader(text)
	data, err := cmd.Output()
	var r struct{ OK bool }
	if err != nil || json.Unmarshal(data, &r) != nil || !r.OK {
		return errors.New("飞书发送未确认")
	}
	return nil
}

type incoming struct {
	Type         string
	AppID        string `json:"app_id"`
	EventID      string `json:"event_id"`
	EventKey     string `json:"event_key"`
	Operator     string `json:"operator_open_id"`
	CardOperator string `json:"operator_id"`
	ActionTag    string `json:"action_tag"`
	ActionName   string `json:"action_name"`
	FormValue    string `json:"form_value"`
	ActionValue  string `json:"action_value"`
	Timestamp    string `json:"timestamp"`
	ID           string `json:"message_id"`
	Chat         string `json:"chat_id"`
	ChatType     string `json:"chat_type"`
	Sender       string `json:"sender_id"`
	SenderType   string `json:"sender_type"`
	Kind         string `json:"message_type"`
	Created      string `json:"create_time"`
	Content      string
	Mentions     []struct{ ID, Name, Key string }
}

func (l *lark) parse(m incoming, since int64) (request, bool) {
	created, err := strconv.ParseInt(m.Created, 10, 64)
	if err != nil || created < since || m.Type != "im.message.receive_v1" || m.ID == "" || m.Chat != l.Chat || m.Sender != l.Owner || m.ChatType != "group" || m.SenderType != "user" || (m.Kind != "text" && m.Kind != "post") {
		return request{}, false
	}
	text := strings.TrimSpace(m.Content)
	if len(m.Mentions) > 0 {
		mention := m.Mentions[0]
		if len(m.Mentions) != 1 || (mention.ID != l.botID && mention.ID != l.App) {
			return request{}, false
		}
		for _, prefix := range []string{"@" + mention.Name, mention.Key} {
			if prefix != "" && strings.HasPrefix(text, prefix) {
				text = strings.TrimSpace(strings.TrimPrefix(text, prefix))
				break
			}
		}
	}
	prompt, ok := strings.CutPrefix(text, "/codex ")
	prompt = strings.TrimSpace(prompt)
	if !ok || prompt == "" || strings.HasPrefix(prompt, "/") {
		return request{}, false
	}
	return request{m.ID, prompt}, true
}

// The CLI owns the app credential. Never pass message bodies in argv.
func (l *lark) listen(ctx context.Context, out chan<- incoming) error {
	return l.consume(ctx, "im.message.receive_v1", out)
}
func (l *lark) consume(ctx context.Context, key string, out chan<- incoming) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		return errors.New("event stream needs a deadline")
	}
	cmd := l.command(ctx, "event", "consume", key, "--as", "bot", "--timeout", time.Until(deadline).String())
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 4 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	ready := make(chan bool, 1)
	go func() {
		scan := bufio.NewScanner(stderr)
		for scan.Scan() {
			if strings.Contains(scan.Text(), "[event] ready event_key="+key) {
				ready <- true
				break
			}
		}
		close(ready)
		for scan.Scan() {
			if strings.Contains(strings.ToLower(scan.Text()), "drop") {
				log.Print("飞书订阅报告可能丢失事件，请核对群消息")
			}
		}
		io.Copy(io.Discard, stderr)
	}()
	defer cmd.Wait()
	select {
	case ok := <-ready:
		if !ok {
			return errors.New("飞书事件订阅未就绪")
		}
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(30 * time.Second):
		cmd.Process.Kill()
		return errors.New("飞书事件订阅超时")
	}
	log.Printf("飞书事件已就绪 %s", key)
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 65536), 4<<20)
	for scan.Scan() {
		var m incoming
		if json.Unmarshal(scan.Bytes(), &m) != nil {
			continue
		}
		select {
		case out <- m:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if scan.Err() != nil {
		cmd.Process.Kill()
	}
	return errors.New("飞书事件流已关闭")
}

// recoverOne is deliberately operator-selected. Never ingest arbitrary chat
// history on initial binding or after a gap in event delivery.
func (l *lark) recoverOne(ctx context.Context, id string) (request, error) {
	if !strings.HasPrefix(id, "om_") || strings.Contains(id, ",") {
		return request{}, errors.New("需要单条消息 ID")
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	data, err := l.command(ctx, "im", "+messages-mget", "--as", "bot", "--message-ids", id, "--no-reactions").Output()
	var r struct {
		OK   bool
		Data struct {
			Messages []struct {
				incoming
				MsgType string `json:"msg_type"`
				Deleted bool
				From    struct {
					ID   string
					Type string `json:"sender_type"`
				} `json:"sender"`
			}
		}
	}
	if err != nil || json.Unmarshal(data, &r) != nil || !r.OK || len(r.Data.Messages) != 1 {
		return request{}, errors.New("无法读取指定消息")
	}
	msg := r.Data.Messages[0]
	m := msg.incoming
	m.Type, m.ChatType, m.Created = "im.message.receive_v1", "group", "0"
	m.Sender, m.SenderType, m.Kind = msg.From.ID, msg.From.Type, msg.MsgType
	req, ok := l.parse(m, 0)
	if !ok || msg.Deleted || req.ID != id {
		return request{}, errors.New("补录消息未通过路由校验")
	}
	return req, nil
}

// Only retire a bus which was absent before this run. The CLI refuses
// non-forced stops if another subscriber has since attached.
func (l *lark) busIdleAtStart(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	data, err := l.command(ctx, "event", "status", "--json").Output()
	var state struct {
		Apps []struct {
			App    string `json:"app_id"`
			Status string
		}
	}
	if err != nil || json.Unmarshal(data, &state) != nil {
		return false
	}
	for _, a := range state.Apps {
		if a.App == l.App {
			return a.Status == "not_running"
		}
	}
	return false
}
func (l *lark) stopBus() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := l.command(ctx, "event", "stop", "--app-id", l.App, "--json").Run(); err != nil {
		log.Print("专用事件总线未确认退出，请用 event status 复查")
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
)

type resource struct{ Key, Kind string }
type attachment struct{ Image, Text string }
type inboxMessage struct {
	ID               string `json:"message_id"`
	Kind             string `json:"msg_type"`
	Chat             string `json:"chat_id"`
	ChatType         string `json:"chat_type"`
	Created          string `json:"create_time"`
	Deleted, Updated bool
	Sender           struct {
		ID   string
		Type string `json:"sender_type"`
	}
	Body struct{ Content string }
}

var messageID = regexp.MustCompile(`^om_[a-zA-Z0-9_-]+$`)
var errResource = errors.New("无法核对私聊消息或附件")

func (l *lark) fetchDM(ctx context.Context, id, chat string) (inboxMessage, error) {
	var z inboxMessage
	if !messageID.MatchString(id) || chat == "" || l.verifyProfile(ctx) != nil {
		return z, errResource
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	raw, err := l.command(ctx, "api", "GET", "/open-apis/im/v1/messages/"+id, "--as", "bot").Output()
	var r struct {
		OK   bool
		Data struct{ Items []inboxMessage }
	}
	if err != nil || json.Unmarshal(raw, &r) != nil || !r.OK || len(r.Data.Items) != 1 {
		return z, errResource
	}
	m := r.Data.Items[0]
	if m.ID != id || m.Chat != chat || m.Deleted || m.Sender.ID != l.Owner || m.Sender.Type != "user" || m.ChatType != "" && m.ChatType != "p2p" {
		return z, errResource
	}
	return m, nil
}
func (m inboxMessage) parse() (string, []resource, error) {
	var b struct {
		Text, Title string
		Image       string `json:"image_key"`
		File        string `json:"file_key"`
		Content     [][]struct {
			Tag, Text, Href string
			Image           string `json:"image_key"`
		}
	}
	if json.Unmarshal([]byte(m.Body.Content), &b) != nil {
		return "", nil, errResource
	}
	switch m.Kind {
	case "text":
		return strings.TrimSpace(b.Text), nil, nil
	case "image":
		return "", []resource{{b.Image, "image"}}, nil
	case "file":
		return "", []resource{{b.File, "file"}}, nil
	case "post":
		var lines []string
		if b.Title != "" {
			lines = append(lines, b.Title)
		}
		var resources []resource
		for _, line := range b.Content {
			var s strings.Builder
			for _, it := range line {
				switch it.Tag {
				case "text":
					s.WriteString(it.Text)
				case "a":
					s.WriteString(it.Text + " " + it.Href)
				case "img":
					resources = append(resources, resource{it.Image, "image"})
				default:
					return "", nil, errResource
				}
			}
			lines = append(lines, s.String())
		}
		return strings.TrimSpace(strings.Join(lines, "\n")), resources, nil
	}
	return "", nil, errResource
}

const mediaLimit = 4 << 20

func decodeAttachment(data []byte, kind string) (attachment, error) {
	if len(data) == 0 || len(data) > mediaLimit {
		return attachment{}, errResource
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err == nil && cfg.Width > 0 && cfg.Height > 0 && int64(cfg.Width)*int64(cfg.Height) <= 24000000 {
		return attachment{Image: "data:image/" + format + ";base64," + base64.StdEncoding.EncodeToString(data)}, nil
	}
	if kind == "file" && len(data) <= 128<<10 && utf8.Valid(data) && bytes.IndexByte(data, 0) < 0 && !bytes.HasPrefix(data, []byte("%PDF-")) {
		return attachment{Text: string(data)}, nil
	}
	return attachment{}, errResource
}
func (l *lark) download(ctx context.Context, id string, r resource) (attachment, error) {
	if r.Kind == "image" && !strings.HasPrefix(r.Key, "img_") || r.Kind == "file" && !strings.HasPrefix(r.Key, "file_") || len(r.Key) > 512 {
		return attachment{}, errResource
	}
	dir, err := os.MkdirTemp("", "codex-private-media-*")
	if err != nil {
		return attachment{}, err
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	cmd := l.command(ctx, "im", "+messages-resources-download", "--message-id", id, "--file-key", r.Key, "--type", r.Kind, "--as", "bot", "--output", "input.bin")
	limit, err := exec.LookPath("prlimit")
	if err != nil {
		return attachment{}, err
	}
	cmd.Args = append([]string{limit, fmt.Sprintf("--fsize=%d", mediaLimit), "--", cmd.Path}, cmd.Args[1:]...)
	cmd.Path, cmd.Dir = limit, dir
	if cmd.Run() != nil {
		return attachment{}, errResource
	}
	data, err := os.ReadFile(filepath.Join(dir, "input.bin"))
	if err != nil {
		return attachment{}, err
	}
	if r.Kind == "file" && (bytes.HasPrefix(data, []byte("%PDF-")) || bytes.HasPrefix(data, []byte("PK\x03\x04"))) {
		data, err = documentText(ctx, data)
		if err != nil {
			return attachment{}, errResource
		}
	}
	return decodeAttachment(data, r.Kind)
}

func (h *privateHistory) attach(ctx context.Context, l *lark, id string, resources []resource) error {
	if len(resources)+len(h.Staged) > 4 || len(h.Files) >= 4 {
		return errResource
	}
	var added []attachment
	for _, r := range resources {
		a, err := l.download(ctx, id, r)
		if err != nil {
			return err
		}
		added = append(added, a)
	}
	size := 0
	for _, a := range append(added, h.Staged...) {
		size += len(a.Image) + len(a.Text)
	}
	if size > 6<<20 {
		return errResource
	}
	h.Staged = append(h.Staged, added...)
	return nil
}
func (h *privateHistory) options(id string) appserver.TurnOptions {
	opts := appserver.TurnOptions{Model: h.Selection.Model, Effort: h.Selection.Effort}
	for _, a := range h.Files[id] {
		if a.Image != "" {
			opts.Images = append(opts.Images, a.Image)
		}
		if a.Text != "" {
			opts.FileText += "\n---\n" + a.Text
		}
	}
	return opts
}
func (j *journal) mediaInput(ctx context.Context, l *lark, m incoming, req *request) (bool, error) {
	h := j.Private
	if m.Type != "im.message.receive_v1" || m.ChatType != "p2p" || m.Chat == "" {
		return false, nil
	}
	if h.Chat != "" && h.Chat != m.Chat {
		return true, nil
	}
	h.Chat = m.Chat
	if m.Kind != "file" && m.Kind != "image" && m.Kind != "post" {
		return false, nil
	}
	// The event CLI renders rich posts to text. Verify actual resource keys
	// against the owner message before downloading any bytes.
	if m.Kind == "post" && strings.HasPrefix(req.Text, "/") {
		return false, nil
	}
	raw, err := l.fetchDM(ctx, m.ID, m.Chat)
	if err != nil || raw.Updated || raw.Kind != m.Kind {
		notifyPrivate(ctx, l, m.ID, "无法核对原消息，未提交。请稍后重发或查看 /missed。")
		return true, nil
	}
	text, resources, err := raw.parse()
	if err == nil && len(resources) == 0 {
		return false, nil
	}
	if err != nil || h.attach(ctx, l, m.ID, resources) != nil {
		notifyPrivate(ctx, l, m.ID, "未提交。支持 JPEG、PNG、GIF 图片（单张最多 4 MiB）、PDF、DOCX（4 MiB 内）及 UTF-8 文本，正文上限 128 KiB。请检查附件或用 /discard 清空暂存。")
		return true, nil
	}
	if text != "" && !strings.HasPrefix(text, "/") {
		req.Text = text
		return false, nil
	}
	j.Seen[m.ID] = true
	if err := j.save(); err != nil {
		return true, err
	}
	notifyPrivate(ctx, l, m.ID, fmt.Sprintf("已暂存 %d 个附件。请发送处理要求，或用 /discard 清空。", len(h.Staged)))
	return true, nil
}

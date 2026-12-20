package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
)

const pageSize = 4

type historyRow struct {
	Number                           int
	Title, Source, CWD, State, Block string
	Updated                          int64
	Current                          bool
	Pin, Favorite                    bool
}
type historyPage struct {
	Rows               []historyRow
	Filter, Query      string
	Page, Pages, Count int
}

func clipped(text string, n int) string {
	r := []rune(strings.Join(strings.Fields(text), " "))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}

func (h *privateHistory) shared(n int) (appserver.Entry, bool) {
	if n < 1 || n > len(h.Threads) {
		return appserver.Entry{}, false
	}
	e, ok := h.Shared[h.Threads[n-1].ID]
	return e, ok
}

func stateLabel(status string) string {
	switch status {
	case "active":
		return "运行中"
	case "idle":
		return "空闲"
	case "notLoaded":
		return "待恢复"
	default:
		return "暂不可用"
	}
}

func unavailable(e appserver.Entry, group string) string {
	if e.ID == group {
		return "已绑定群，禁止私聊接续"
	}
	if !filepath.IsAbs(e.CWD) {
		return "缺少原目录"
	}
	if d, err := os.Stat(e.CWD); err != nil || !d.IsDir() {
		return "原目录不可用"
	}
	if e.Status != "active" && e.Status != "idle" && e.Status != "notLoaded" {
		return "状态异常"
	}
	return ""
}

// Numbers are append-only, independent of page order, filtering and restarts.
// Previously stored entries without a Shared record belong to private chat.
func (h *privateHistory) refresh(entries []appserver.Entry, group string) []historyRow {
	if h.Shared == nil {
		h.Shared = make(map[string]appserver.Entry)
	}
	index := make(map[string]int)
	for i, t := range h.Threads {
		index[t.ID] = i + 1
	}
	seen := map[string]bool{}
	rows := make([]historyRow, 0, len(entries))
	for _, e := range entries {
		if seen[e.ID] || e.ID == "" {
			continue
		}
		seen[e.ID] = true
		n := index[e.ID]
		_, shared := h.Shared[e.ID]
		if n == 0 {
			h.Threads = append(h.Threads, privateThread{ID: e.ID})
			n = len(h.Threads)
			shared = true
		}
		t := &h.Threads[n-1]
		if shared {
			if old, ok := h.Shared[e.ID]; ok && old.CWD != e.CWD && n == h.Current {
				// A refresh cannot silently retarget a selected conversation.
				e.CWD = old.CWD
			}
			h.Shared[e.ID] = e
			t.Title = clipped(e.Name, 56)
			if t.Title == "" {
				t.Title = filepath.Base(e.CWD)
			}
		} else {
			e.Source = "飞书"
		}
		rows = append(rows, historyRow{n, t.Title, e.Source, e.CWD, stateLabel(e.Status), unavailable(e, group), e.Updated, n == h.Current, false, false})
	}
	for i, t := range h.Threads {
		if _, shared := h.Shared[t.ID]; !shared && !seen[t.ID] {
			rows = append(rows, historyRow{Number: i + 1, Title: t.Title, Source: "飞书", State: "本地记录", Current: h.Current == i+1})
		}
	}
	for i := range rows {
		r := &rows[i]
		p := h.Prefs[h.Threads[r.Number-1].ID]
		r.Title = h.label(r.Number)
		r.Pin = p.Pin
		r.Favorite = p.Favorite
	}
	sort.SliceStable(rows, func(i, k int) bool { return rows[i].Pin && !rows[k].Pin })
	return rows
}
func makePage(rows []historyRow, filter, query string, page int) historyPage {
	result := historyPage{Filter: filter, Query: query, Page: page}
	for _, row := range rows {
		if filter == "favorites" && !row.Favorite || filter == "desktop" && row.Source != "Desktop" && row.Source != "vscode" || filter == "cli" && row.Source != "CLI" || filter == "private" && row.Source != "飞书" {
			continue
		}
		if !strings.Contains(strings.ToLower(row.Title+" "+row.CWD), strings.ToLower(query)) {
			continue
		}
		result.Rows = append(result.Rows, row)
	}
	result.Count = len(result.Rows)
	result.Pages = max(1, (result.Count+pageSize-1)/pageSize)
	if page < 1 || page > result.Pages {
		result.Page = 1
	}
	start := (result.Page - 1) * pageSize
	result.Rows = result.Rows[start:min(start+pageSize, result.Count)]
	return result
}
func (r historyRow) detail() string {
	s := r.Source + " · " + r.State
	if r.Current {
		s += " · 当前"
	}
	if r.Block != "" {
		s += " · " + r.Block
	}
	if r.Updated != 0 {
		s += " · " + time.Unix(r.Updated, 0).Format("01-02 15:04")
	}
	return s
}
func (p historyPage) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "历史会话 · 第 %d/%d 页 · 共 %d 条", p.Page, p.Pages, p.Count)
	for _, r := range p.Rows {
		fmt.Fprintf(&b, "\n\n%d　%s\n%s", r.Number, r.Title, r.detail())
	}
	b.WriteString("\n\n/use 编号 进入 · /info 编号 摘要 · /search 关键词")
	if p.Page < p.Pages {
		fmt.Fprintf(&b, "\n/page %d 下一页", p.Page+1)
	}
	return b.String()
}

type directory struct {
	lark       *lark
	models     func(context.Context, string) ([]appserver.Model, error)
	path       string
	list       func(context.Context, string) ([]appserver.Entry, error)
	page       *historyPage
	canEnter   bool
	cached     []appserver.Entry
	validUntil time.Time
	allowCache bool
}

func (d *directory) refresh(ctx context.Context, j *journal) ([]historyRow, error) {
	group, err := j.groupThread()
	if err != nil {
		return nil, err
	}
	if d.allowCache && time.Now().Before(d.validUntil) {
		return j.Private.refresh(d.cached, group), nil
	}
	d.validUntil = time.Time{}
	entries, err := d.list(ctx, d.path)
	if err != nil {
		return nil, err
	}
	d.cached = entries
	d.validUntil = time.Now().Add(15 * time.Second)
	return j.Private.refresh(entries, group), nil
}

func parseNumber(fields []string) int {
	if len(fields) != 2 {
		return 0
	}
	n, _ := strconv.Atoi(fields[1])
	return n
}

func (d *directory) command(ctx context.Context, j *journal, text string) (string, bool) {
	f := strings.Fields(text)
	if len(f) == 0 {
		return helpText, false
	}
	h := j.Private
	n := parseNumber(f)
	switch f[0] {
	case "/confirm":
		e, ok := h.shared(n)
		if !ok || h.Current != n || !h.Review[e.ID] {
			return "当前会话没有待确认的权限。", false
		}
		rows, err := d.refresh(ctx, j)
		if err == nil {
			for _, row := range rows {
				if row.Number == n && row.Block == "" && row.State == "空闲" && row.CWD == e.CWD {
					delete(h.Review, e.ID)
					return "已记录你对原客户端权限的确认。排队消息会继续处理，未入队的消息请重新发送。", true
				}
			}
		}
		return "请先在原客户端打开会话并核对权限，等会话空闲后再确认。", false
	case "/history", "/search", "/page":
		filter, query, page := "all", "", 1
		switch f[0] {
		case "/history":
			if len(f) > 1 {
				switch f[1] {
				case "all", "desktop", "cli", "private", "favorites":
					filter = f[1]
				default:
					page = n
				}
			}
		case "/search":
			if len(f) < 2 {
				return "示例：/search 库存", false
			}
			query = clipped(strings.Join(f[1:], " "), 80)
		case "/page":
			filter, query, page = h.Filter, h.Query, n
		}
		if page < 1 {
			return "请输入正数页码，例如 /page 2。", false
		}
		rows, err := d.refresh(ctx, j)
		if err != nil {
			return "无法加载 Codex 会话索引，请稍后重试。", false
		}
		p := makePage(rows, filter, query, page)
		h.Filter, h.Query = filter, query
		d.page = &p
		return p.text(), false
	case "/use", "/back", "/info", "/recent", "/current", "/status":
		if f[0] == "/back" {
			if !h.HasPrevious {
				return "还没有上一个会话。", false
			}
			n = h.Previous
			if n == 0 {
				return j.privateCommand("/new")
			}
		} else if f[0] == "/recent" || f[0] == "/current" || f[0] == "/status" {
			n = h.Current
		}
		if n < 1 || n > len(h.Threads) {
			if f[0] == "/current" || f[0] == "/status" {
				return j.privateCommand("/status")
			}
			return "请先打开历史会话，使用列表中的编号。", false
		}
		old, wasShared := h.shared(n)
		rows, err := d.refresh(ctx, j)
		if err != nil {
			if f[0] == "/status" || f[0] == "/current" {
				status, _ := j.privateCommand("/status")
				return status + "\n暂时无法读取远端会话，以上为本机队列状态。", false
			}
			return "无法核对会话目录，未切换。请稍后重试。", false
		}
		for _, row := range rows {
			if row.Number != n {
				continue
			}
			info := fmt.Sprintf("%d　%s\n%s\n%s", n, row.Title, row.detail(), clipped(row.CWD, 350))
			if f[0] == "/status" || f[0] == "/current" {
				status, _ := j.privateCommand("/status")
				if h.Review[old.ID] {
					status += "\n" + h.reviewNotice()
				}
				return status + "\n" + row.detail() + "\n" + clipped(row.CWD, 350), false
			}
			if row.Block != "" && (f[0] != "/info" || row.Block != "原目录不可用") {
				return info + "\n无法进入，当前选择不变。", false
			}
			if f[0] == "/info" || f[0] == "/recent" {
				d.canEnter = row.Block == "" && !row.Current
				return info + "\n\n" + d.recent(ctx, h.Threads[n-1].ID, row.CWD, f[0] == "/info"), false
			}
			if wasShared && old.CWD != row.CWD {
				return "工作目录已变化，请重新查看历史会话。", false
			}
			return j.privateCommand(fmt.Sprintf("/use %d", n))
		}
		if f[0] == "/status" || f[0] == "/current" {
			status, _ := j.privateCommand("/status")
			return status + "\n当前会话不在可见索引中。", false
		}
		return "会话已归档或不在当前账号索引中，未切换。", false
	default:
		return j.privateCommand(text)
	}
}

func (d *directory) recent(ctx context.Context, id, cwd string, brief bool) string {
	s, err := appserver.OpenShared(ctx, d.path, id, cwd, false)
	if err != nil {
		return "暂时无法读取最近的对话。"
	}
	defer s.Close()
	turns, _, err := s.Page(ctx, "")
	if err != nil {
		return "暂无可读取的历史。"
	}
	count, limit := 3, 460
	if brief {
		count, limit = 1, 180
	}
	lines := []string{}
	for i := min(count, len(turns)) - 1; i >= 0; i-- {
		for _, it := range turns[i].Items {
			if it["type"] == "agentMessage" && it["phase"] != "commentary" {
				if t, _ := it["text"].(string); t != "" {
					lines = append(lines, "Codex："+clipped(t, limit))
				}
			}
			if it["type"] == "userMessage" {
				parts, _ := it["content"].([]any)
				for _, part := range parts {
					obj, _ := part.(map[string]any)
					if t, _ := obj["text"].(string); obj["type"] == "text" && t != "" {
						lines = append(lines, "你："+clipped(t, limit))
					}
				}
			}
		}
	}
	if len(lines) == 0 {
		return "暂无可见的文字对话。"
	}
	text := []rune(strings.Join(lines, "\n"))
	return string(text[:min(len(text), 2800)])
}

func (j *journal) checkShared(e appserver.Entry) error {
	group, err := j.groupThread()
	if err != nil || e.ID == group {
		return errors.New("群绑定冲突或无法核对绑定")
	}
	if unavailable(e, group) != "" {
		return appserver.ErrUnavailable
	}
	return nil
}

func (j *journal) requireReview(id string) error {
	if j.Private.Review == nil {
		j.Private.Review = map[string]bool{}
	}
	j.Private.Review[id] = true
	return j.save()
}
func (h *privateHistory) reviewNotice() string {
	return fmt.Sprintf("无法确认原权限，未提交。请在原客户端核对工作目录、沙箱及审批设置。确认无误后发送 /confirm %d 允许继续处理队列。", h.Current)
}

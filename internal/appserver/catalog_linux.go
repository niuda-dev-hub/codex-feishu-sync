package appserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

type Entry struct {
	ID, Name, Source, CWD, Status string
	Updated                       int64
}

func interactive(t Thread) bool {
	if t.ID == "" || t.Ephemeral || t.ParentID != "" {
		return false
	}
	switch t.SourceKind() {
	case "vscode", "cli", "appServer":
		return true
	}
	return false
}

func entry(t Thread) Entry {
	source := t.SourceKind()
	if t.Originator == "Codex Desktop" {
		source = "Desktop"
	} else if source == "cli" || t.Originator == "codex-tui" {
		source = "CLI"
	}
	return Entry{t.ID, t.Name, source, t.CWD, summary(t).Status, t.UpdatedAt}
}

// Only indexed metadata for the current account. In particular, do not
// substitute raw prompts for missing thread names in the Feishu directory.
func Catalog(ctx context.Context, path string) ([]Entry, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	s, err := connect(ctx, path, "", catalogAccess)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	rows, err := s.index(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(rows))
	for _, t := range rows {
		out = append(out, entry(t))
	}
	return out, nil
}

func (s *Session) index(ctx context.Context) ([]Thread, error) {
	params := map[string]any{"useStateDbOnly": true, "archived": false, "currentAccountOnly": true,
		"modelProviders": []string{}, "sortKey": "updated_at", "sortDirection": "desc", "limit": 100,
		"sourceKinds": []string{"vscode", "cli", "appServer"}}
	if s.id != "" {
		params["includedThreadIds"] = []string{s.id}
	}
	var out []Thread
	for page := 0; page < 100; page++ {
		raw, err := s.call(ctx, "thread/list", params)
		if err != nil {
			return nil, err
		}
		rows, next, err := parseThreadListResponse(raw)
		if err != nil {
			return nil, err
		}
		for _, t := range rows {
			if interactive(t) && (s.id == "" || t.ID == s.id) {
				out = append(out, t)
			}
		}
		if next == "" {
			return out, nil
		}
		params["cursor"] = next
	}
	return nil, errors.New("会话索引分页过多")
}

var ErrUnavailable = errors.New("会话已归档、不可见或原工作目录已经变化，请刷新历史会话")
var ErrPolicy = errors.New("无法确认原权限和工作目录，请在原客户端打开会话并核对后再选择")

// OpenShared never passes cwd, sandbox, approval or model overrides. For a
// loaded thread it does not resume at all. Listing or previewing is read-only.
func OpenShared(ctx context.Context, path, id, cwd string, resume bool) (*Session, error) {
	if id == "" || !filepath.IsAbs(cwd) {
		return nil, ErrUnavailable
	}
	mode := previewAccess
	if resume {
		mode = sharedAccess
	}
	s, err := connect(ctx, path, id, mode)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			s.Close()
		}
	}()
	rows, err := s.index(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 || rows[0].CWD != cwd {
		return nil, ErrUnavailable
	}
	t, err := s.metadata(ctx)
	if err != nil {
		return nil, err
	}
	if t.CWD != cwd || !interactive(t) {
		return nil, ErrUnavailable
	}
	if resume {
		if d, e := os.Stat(cwd); e != nil || !d.IsDir() {
			return nil, ErrUnavailable
		}
		switch summary(t).Status {
		case "active", "idle":
		case "notLoaded":
			policy, err := savedPolicy(ctx, t)
			if err != nil {
				return nil, ErrPolicy
			}
			raw, err := s.call(ctx, "thread/resume", map[string]any{"threadId": id, "excludeTurns": true})
			if err != nil {
				return nil, ErrPolicy
			}
			s.subscribed = true
			if !policy.matches(raw, id, cwd) {
				return nil, ErrPolicy
			}
		default:
			return nil, ErrUnavailable
		}
	}
	s.sharedCWD = cwd
	ok = true
	return s, nil
}

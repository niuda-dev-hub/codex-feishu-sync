package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/gorilla/websocket"
)

// Session grants a narrower API than Client. It cannot attach to a second
// thread, answer server requests or change the daemon's permission settings.
type Session struct {
	client  *Client
	id      string
	changed chan struct{}
}

type sessionSocket struct {
	*websocket.Conn
	id string
}

func (s sessionSocket) Write(data []byte) (int, error) {
	var m rpcMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return 0, err
	}
	switch m.Method {
	case "initialize", "initialized":
	case "thread/read", "thread/turns/list", "turn/start":
		var p struct {
			ThreadID string `json:"threadId"`
		}
		if json.Unmarshal(m.Params, &p) != nil || p.ThreadID != s.id {
			return 0, errors.New("wrong thread")
		}
	default:
		return 0, errors.New("method unavailable on bound socket")
	}
	return writeFrame(s.Conn, data)
}

func ConnectSession(ctx context.Context, path, id string) (*Session, error) {
	if id == "" {
		return nil, errors.New("missing thread ID")
	}
	ws, err := openSocket(ctx, path)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	c := &Client{ctx: ctx, cancel: cancel, stdin: sessionSocket{ws, id}, pending: make(map[string]chan rpcResult), done: make(chan struct{})}
	s := &Session{c, id, make(chan struct{}, 1)}
	go readObserver(ws, c, id, s.changed)
	_, err = s.call(ctx, "initialize", map[string]any{"clientInfo": map[string]string{"name": "codex-feishu-duplex", "version": "0.2.0"}})
	if err == nil {
		err = c.Notify("initialized", map[string]any{})
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}
func (s *Session) Close()                   { s.client.Close(); <-s.client.done }
func (s *Session) Changed() <-chan struct{} { return s.changed }
func (s *Session) Done() <-chan struct{}    { return s.client.done }
func (s *Session) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return s.client.Call(ctx, method, params)
}

func (s *Session) Status(ctx context.Context) (string, error) {
	raw, err := s.call(ctx, "thread/read", map[string]any{"threadId": s.id, "includeTurns": false})
	if err != nil {
		return "", err
	}
	var r struct{ Thread Thread }
	if json.Unmarshal(raw, &r) != nil || r.Thread.ID != s.id {
		return "", errors.New("unexpected thread response")
	}
	return summary(r.Thread).Status, nil
}

type Turn struct {
	ID     string
	Status string
	Items  []map[string]any
}

func (s *Session) Page(ctx context.Context, cursor string) ([]Turn, string, error) {
	p := map[string]any{"threadId": s.id, "limit": 10, "sortDirection": "desc", "itemsView": "full"}
	if cursor != "" {
		p["cursor"] = cursor
	}
	raw, err := s.call(ctx, "thread/turns/list", p)
	if err != nil {
		return nil, "", err
	}
	var page struct {
		Data       []Turn
		NextCursor string
	}
	if json.Unmarshal(raw, &page) != nil || page.Data == nil {
		return nil, "", errors.New("invalid turns page")
	}
	return page.Data, page.NextCursor, nil
}
func (s *Session) Submit(ctx context.Context, text string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	id, err := s.client.StartTurn(ctx, s.id, text)
	if err == nil && id == "" {
		err = errors.New("missing turn acknowledgement")
	}
	return id, err
}

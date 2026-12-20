package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/gorilla/websocket"
)

// Session is bound to one thread. Only shared sessions may answer an
// explicitly tracked approval for their own acknowledged turn.
type Session struct {
	client     *Client
	id         string
	changed    chan struct{}
	private    bool
	sharedCWD  string
	approvals  *approvalBook
	submitted  string
	subscribed bool
}

type access uint8

const (
	groupAccess access = iota
	privateAccess
	sharedAccess
	previewAccess
	catalogAccess
)

type sessionSocket struct {
	*websocket.Conn
	id          string
	mode        access
	interruptID *string
}

func (s sessionSocket) Write(data []byte) (int, error) {
	var m rpcMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return 0, err
	}
	switch m.Method {
	case "initialize", "initialized":
	case "thread/list":
		if s.mode != catalogAccess && s.mode != sharedAccess && s.mode != previewAccess {
			return 0, errors.New("discovery unavailable")
		}
	case "turn/interrupt":
		var params struct{ ThreadID, TurnID string }
		if (s.mode != privateAccess && s.mode != sharedAccess) || s.id == "" || s.interruptID == nil || *s.interruptID == "" || json.Unmarshal(m.Params, &params) != nil || params.ThreadID != s.id || params.TurnID != *s.interruptID {
			return 0, ErrUnavailable
		}
	case "thread/start":
		if s.mode != privateAccess || s.id != "" {
			return 0, errors.New("cannot create thread")
		}
	case "thread/resume", "thread/read", "thread/turns/list", "turn/start":
		if s.mode == previewAccess && (m.Method == "turn/start" || m.Method == "thread/resume") {
			return 0, errors.New("read-only history connection")
		}
		if s.id == "" || (m.Method == "thread/resume" && s.mode != privateAccess && s.mode != sharedAccess) {
			return 0, errors.New("unavailable on this socket")
		}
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
	return connect(ctx, path, id, groupAccess)
}

func connect(ctx context.Context, path, id string, mode access) (*Session, error) {
	ws, err := openSocket(ctx, path)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	c := &Client{ctx: ctx, cancel: cancel, stdin: sessionSocket{Conn: ws, id: id, mode: mode, interruptID: new(string)}, pending: make(map[string]chan rpcResult), done: make(chan struct{})}
	s := &Session{client: c, id: id, changed: make(chan struct{}, 1), private: mode == privateAccess}
	if mode == sharedAccess {
		s.approvals = newApprovalBook(id)
	}
	go readObserver(ws, c, id, s.changed, s.approvals)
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
	t, err := s.metadata(ctx)
	if err != nil {
		return "", err
	}
	if s.sharedCWD != "" && (!interactive(t) || t.CWD != s.sharedCWD) {
		return "", ErrUnavailable
	}
	return summary(t).Status, nil
}
func (s *Session) metadata(ctx context.Context) (Thread, error) {
	raw, err := s.call(ctx, "thread/read", map[string]any{"threadId": s.id, "includeTurns": false})
	if err != nil {
		return Thread{}, err
	}
	var r struct{ Thread Thread }
	if json.Unmarshal(raw, &r) != nil || r.Thread.ID != s.id {
		return Thread{}, errors.New("unexpected thread response")
	}
	return r.Thread, nil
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
	var id string
	var err error
	if s.private {
		var raw json.RawMessage
		raw, err = s.client.Call(ctx, "turn/start", map[string]any{
			"threadId": s.id, "input": []map[string]string{{"type": "text", "text": text}},
			"approvalPolicy": "never", "sandboxPolicy": map[string]any{"type": "readOnly", "networkAccess": false},
		})
		id = responseTurnID(raw)
	} else {
		id, err = s.client.StartTurn(ctx, s.id, text)
	}
	if err == nil && id == "" {
		err = errors.New("missing turn acknowledgement")
	}
	if err == nil && (s.private || s.approvals != nil) {
		s.submitted = id
	}
	return id, err
}

// OwnsTurn excludes group connections, previews and read-only reconnects.
func (s *Session) OwnsTurn(thread, turn string) bool {
	return s != nil && (s.private || s.approvals != nil) && thread != "" && thread == s.id && turn != "" && turn == s.submitted
}

// InterruptSubmitted never selects a turn by position. The live session must
// have received the acknowledgement and the latest turn must still match.
func (s *Session) InterruptSubmitted(ctx context.Context, thread, turn string) error {
	if !s.OwnsTurn(thread, turn) {
		return ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	status, err := s.Status(ctx)
	if err != nil || status != "active" {
		return ErrUnavailable
	}
	turns, _, err := s.Page(ctx, "")
	if err != nil || len(turns) == 0 || turns[0].ID != turn || turns[0].Status != "inProgress" {
		return ErrUnavailable
	}
	// Keep the transport closed to interrupts outside this single call.
	allow := func(id string) {
		s.client.writeMu.Lock()
		defer s.client.writeMu.Unlock()
		sock := s.client.stdin.(sessionSocket)
		*sock.interruptID = id
	}
	allow(turn)
	defer allow("")
	return s.client.InterruptTurn(ctx, thread, turn)
}

// OpenPrivate creates a conversation or reconnects to a locally recorded
// private ID. The ID never comes from the Feishu message body.
func OpenPrivate(ctx context.Context, path, id, cwd string) (*Session, string, error) {
	s, err := connect(ctx, path, id, privateAccess)
	if err != nil {
		return nil, "", err
	}
	params := map[string]any{"cwd": cwd, "sandbox": "read-only", "approvalPolicy": "never"}
	method := "thread/start"
	if id != "" {
		// An empty thread is already usable, but cannot be resumed until
		// the server persists its first message.
		status, e := s.Status(ctx)
		if e == nil && (status == "idle" || status == "active") {
			return s, id, nil
		}
		method = "thread/resume"
		params["threadId"] = id
		params["excludeTurns"] = true
	}
	raw, err := s.call(ctx, method, params)
	var result struct{ Thread Thread }
	if err != nil || json.Unmarshal(raw, &result) != nil || result.Thread.ID == "" || (id != "" && result.Thread.ID != id) {
		s.Close()
		return nil, "", errors.New("cannot open private conversation")
	}
	if id == "" {
		s.id = result.Thread.ID
		sock := s.client.stdin.(sessionSocket)
		sock.id = s.id
		s.client.stdin = sock
	}
	return s, s.id, nil
}

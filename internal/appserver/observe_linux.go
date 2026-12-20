package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

// ThreadSummary deliberately excludes names, working directories and content.
type ThreadSummary struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Status string `json:"status"`
}

func summary(t Thread) ThreadSummary {
	source := t.SourceKind()
	switch source {
	case "cli", "vscode", "appServer", "exec", "subAgent":
	default:
		source = "unknown"
	}
	status := stringField(t.Status, "type")
	switch status {
	case "notLoaded", "idle", "active", "systemError":
	default:
		status = "unknown"
	}
	return ThreadSummary{t.ID, source, status}
}

func dialLocal(ctx context.Context, path string) (net.Conn, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	uid := uint32(os.Geteuid())
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uid {
		return nil, errors.New("expected a private Unix socket owned by the current user")
	}
	conn, err := new(net.Dialer).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	raw, err := conn.(*net.UnixConn).SyscallConn()
	var cred *syscall.Ucred
	if err == nil {
		var sockErr error
		err = raw.Control(func(fd uintptr) {
			cred, sockErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		})
		if err == nil {
			err = sockErr
		}
	}
	if err != nil || cred == nil || cred.Uid != uid {
		conn.Close()
		return nil, errors.New("cannot verify App Server peer UID")
	}
	return conn, nil
}

type observerSocket struct{ *websocket.Conn }

// Enforce the read-only boundary even if a mutating Client method is called.
func (s observerSocket) Write(data []byte) (int, error) {
	var msg rpcMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		return 0, err
	}
	switch msg.Method {
	case "initialize", "initialized", "thread/list", "thread/read":
	default:
		return 0, errors.New("operation blocked on observer socket")
	}
	return writeFrame(s.Conn, data)
}

func writeFrame(s *websocket.Conn, data []byte) (int, error) {
	if err := s.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return 0, err
	}
	if err := s.WriteMessage(websocket.TextMessage, data); err != nil {
		return 0, err
	}
	return len(data), nil
}

// Observe lists indexed interactive threads once, or watches one explicit ID
// until ctx expires. It never attaches to a thread or handles approvals.
func Observe(ctx context.Context, path, id string, emit func(ThreadSummary) error) error {
	ws, err := openSocket(ctx, path)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	c := &Client{
		ctx: ctx, cancel: cancel, stdin: observerSocket{ws},
		pending: make(map[string]chan rpcResult), done: make(chan struct{}),
	}
	changed := make(chan struct{}, 1)
	go readObserver(ws, c, id, changed, nil, nil)
	defer func() { c.Close(); <-c.done }()
	call := func(method string, params any, out any) error {
		req, stop := context.WithTimeout(ctx, 10*time.Second)
		defer stop()
		raw, err := c.Call(req, method, params)
		if err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(raw, out)
	}
	if err := call("initialize", map[string]any{"clientInfo": map[string]string{"name": "codex-feishu-observer", "version": "0.1.0"}}, nil); err != nil {
		return err
	}
	if err := c.Notify("initialized", map[string]any{}); err != nil {
		return err
	}
	if id == "" {
		return listIndexed(call, emit)
	}
	return watchStatus(ctx, call, id, changed, c.done, emit)
}

func readObserver(ws *websocket.Conn, c *Client, id string, changed chan<- struct{}, book *approvalBook, live *liveOutput) {
	defer close(c.done)
	for {
		var msg rpcMessage
		if err := ws.ReadJSON(&msg); err != nil {
			return
		}
		if msg.Method == "" {
			if msg.Error != nil {
				// Server errors can contain local paths or message content.
				msg.Error.Message = "request rejected"
			}
			c.deliverResponse(msg)
			continue
		}
		// The reader never responds. Only an opted-in shared client tracks approvals.
		book.observe(msg)
		live.observe(msg)
		if id != "" && msg.Method == "thread/status/changed" && len(msg.ID) == 0 {
			var p struct {
				ThreadID string `json:"threadId"`
			}
			if json.Unmarshal(msg.Params, &p) == nil && p.ThreadID == id {
				select {
				case changed <- struct{}{}:
				default:
				}
			}
		}
	}
}

type observerCall func(method string, params any, out any) error

func listIndexed(call observerCall, emit func(ThreadSummary) error) error {
	params := map[string]any{"limit": 100, "archived": false, "useStateDbOnly": true, "sortKey": "updated_at"}
	for page := 0; page < 100; page++ {
		var result struct {
			Data       []Thread
			NextCursor string
		}
		if err := call("thread/list", params, &result); err != nil {
			return err
		}
		for _, t := range result.Data {
			if err := emit(summary(t)); err != nil {
				return err
			}
		}
		if result.NextCursor == "" {
			return nil
		}
		params["cursor"] = result.NextCursor
	}
	return errors.New("thread/list exceeded 100 pages")
}

func watchStatus(ctx context.Context, call observerCall, id string, changed, done <-chan struct{}, emit func(ThreadSummary) error) error {
	// Notifications may be scoped to attached clients. Recheck metadata even
	// when none arrive, without using thread/resume.
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	var last ThreadSummary
	for {
		var result struct{ Thread Thread }
		if err := call("thread/read", map[string]any{"threadId": id, "includeTurns": false}, &result); err != nil {
			return err
		}
		if result.Thread.ID != id {
			return errors.New("unexpected thread ID")
		}
		current := summary(result.Thread)
		if current != last {
			if err := emit(current); err != nil {
				return err
			}
			last = current
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return errors.New("App Server disconnected")
		case <-ticker.C:
		case <-changed:
		}
	}
}

func openSocket(ctx context.Context, path string) (*websocket.Conn, error) {
	d := websocket.Dialer{
		HandshakeTimeout: 5 * time.Second,
		NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialLocal(ctx, path)
		},
	}
	ws, resp, err := d.DialContext(ctx, "ws://localhost/", nil)
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		return nil, fmt.Errorf("connect to local App Server: %w", err)
	}
	ws.SetReadLimit(32 << 20)
	return ws, nil
}

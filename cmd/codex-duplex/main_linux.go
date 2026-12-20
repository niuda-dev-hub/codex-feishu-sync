package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
	"github.com/zhangwei/codex-feishu-sync/internal/config"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
func run() error {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		dir, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		home = filepath.Join(dir, ".codex")
	}
	var l lark
	flag.StringVar(&l.profile, "profile", "", "dedicated lark-cli profile")
	flag.StringVar(&l.App, "app", "", "dedicated bot app ID")
	flag.StringVar(&l.Chat, "chat", "", "private test chat ID")
	flag.StringVar(&l.Owner, "owner", "", "owner open ID in this bot's namespace")
	flag.StringVar(&l.Thread, "thread", "", "loaded test thread ID")
	path := flag.String("socket", filepath.Join(home, "app-server-control", "app-server-control.sock"), "daemon socket")
	duration := flag.Duration("duration", 15*time.Minute, "foreground test duration")
	ack := flag.String("ack-interrupt", "", "acknowledge checked background commands for this interrupted turn")
	discard := flag.String("discard-uncertain", "", "retire this uncertain message ID after manual verification, never resubmit")
	recoverID := flag.String("recover-message", "", "recover one missed Feishu message by ID")
	statusOnly := flag.Bool("status", false, "show local queue counts without starting the bridge")
	private := flag.Bool("private", false, "owner-only private chat, independent of group bindings")
	flag.Parse()
	if *private {
		if l.Chat != "" || l.Thread != "" || *recoverID != "" {
			return errors.New("私聊模式不能指定群、会话或群消息")
		}
		l.Chat = "private"
		l.Thread = "private"
	}
	if flag.NArg() != 0 || l.profile == "" || !strings.HasPrefix(l.App, "cli_") || (!*private && !strings.HasPrefix(l.Chat, "oc_")) || !strings.HasPrefix(l.Owner, "ou_") || l.Thread == "" || *duration <= 0 {
		return errors.New("请明确指定 -profile -app -owner -chat -thread 及正数时长")
	}
	base, err := config.Dir()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *duration)
	defer cancel()
	if !*statusOnly {
		if *private {
			err = l.verifyProfile(ctx)
		} else {
			err = l.verify(ctx)
		}
		if err != nil {
			return err
		}
	}
	name := "duplex"
	if *private {
		name = "private"
	}
	j, err := openJournal(filepath.Join(base, name), l.binding)
	if err != nil {
		return err
	}
	defer j.lock.Close()
	if *statusOnly {
		log.Printf("已绑定=%t 已登记=%d 队列=%d 待核对=%t 等待完成=%t 中断暂停=%t", j.Initialized, len(j.Seen), len(j.Queue), j.Pending != "", j.AwaitTurn != "", j.Interrupted != "")
		return nil
	}
	if *discard != "" {
		if j.Pending != *discard || len(j.Queue) == 0 || j.Queue[0].ID != *discard {
			return errors.New("待核对消息 ID 不匹配")
		}
		if j.Private != nil {
			delete(j.Private.Files, j.Pending)
		}
		j.Queue = j.Queue[1:]
		j.Pending = ""
		if err = j.save(); err != nil {
			return err
		}
	}
	if *ack != "" {
		if j.Interrupted != *ack {
			return errors.New("中断轮次不匹配")
		}
		j.Interrupted = ""
		if err = j.save(); err != nil {
			return err
		}
	}
	if j.Pending != "" {
		log.Printf("队列暂停，核对消息后用 -discard-uncertain %s", j.Pending)
	}
	if j.Interrupted != "" {
		log.Printf("队列暂停，核对后台进程后用 -ack-interrupt %s", j.Interrupted)
	}
	if *recoverID != "" && !j.Seen[*recoverID] {
		req, err := l.recoverOne(ctx, *recoverID)
		if err != nil {
			return err
		}
		if err = j.enqueue(req); err != nil {
			return err
		}
	}
	if l.busIdleAtStart(ctx) {
		defer l.stopBus()
	}
	if *private {
		return servePrivate(ctx, *path, j, &l)
	}
	return serve(ctx, *path, j, &l)
}

func serve(ctx context.Context, path string, j *journal, l *lark) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var s *appserver.Session
	var changed, done <-chan struct{}
	disconnect := func() {
		if s != nil {
			s.Close()
			s = nil
		}
		changed, done = nil, nil
	}
	defer disconnect()
	inbox := make(chan incoming)
	stopped := make(chan error, 1)
	since := time.Now().UnixMilli()
	go func() {
		defer close(stopped)
		stopped <- l.listen(ctx, inbox)
	}()
	defer func() { cancel(); <-stopped }()
	timer := time.NewTimer(0)
	defer timer.Stop()
	delay := time.Second
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-stopped:
			if ctx.Err() != nil {
				return nil
			}
			return err
		case m := <-inbox:
			req, ok := l.parse(m, since)
			if !ok {
				continue
			}
			if err := j.enqueue(req); err != nil {
				return err
			}
			timer.Reset(0)
			continue
		case <-done:
			disconnect()
			log.Printf("App Server 已断开，%s 后重新连接", delay)
			timer.Reset(delay)
			delay = min(delay*2, 30*time.Second)
			continue
		case <-changed:
		case <-timer.C:
		}
		var err error
		if s == nil {
			s, err = appserver.ConnectSession(ctx, path, l.Thread)
			if err == nil {
				changed, done = s.Changed(), s.Done()
				log.Print("已连接 App Server")
			}
		}
		if err == nil {
			if len(j.Queue) > 0 && j.Pending == "" && j.AwaitTurn == "" && j.Interrupted == "" {
				if err = l.verify(ctx); err != nil {
					return err
				}
			}
			err = j.sync(ctx, s, l.send)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, errPersistence) {
				return err
			}
			disconnect()
			log.Printf("同步暂停，%s 后重新连接：%v", delay, err)
			timer.Reset(delay)
			delay = min(delay*2, 30*time.Second)
			continue
		}
		delay = time.Second
		timer.Reset(5 * time.Second)
	}
}

func (j *journal) enqueue(req request) error {
	if j.Seen[req.ID] {
		return nil
	}
	if h := j.Private; h != nil && len(h.Staged) > 0 {
		if h.Files == nil {
			h.Files = map[string][]attachment{}
		}
		h.Files[req.ID] = h.Staged
		h.Staged = nil
	}
	j.Seen[req.ID] = true
	j.Queue = append(j.Queue, req)
	if err := j.save(); err != nil {
		return err
	}
	log.Printf("飞书消息已持久化，排队 %d", len(j.Queue))
	return nil
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/zhangwei/codex-feishu-sync/internal/appserver"
)

func main() {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		dir, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		home = filepath.Join(dir, ".codex")
	}
	socket := flag.String("socket", filepath.Join(home, "app-server-control", "app-server-control.sock"), "private App Server Unix socket")
	id := flag.String("thread", "", "watch one thread ID (default lists indexed sessions)")
	duration := flag.Duration("duration", 30*time.Second, "maximum observation time")
	flag.Parse()
	if flag.NArg() != 0 || *duration <= 0 {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *duration)
	defer cancel()
	enc := json.NewEncoder(os.Stdout)
	seen := false
	err := appserver.Observe(ctx, *socket, *id, func(t appserver.ThreadSummary) error {
		seen = true
		return enc.Encode(t)
	})
	if err != nil && !(errors.Is(err, ctx.Err()) && seen && *id != "") {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

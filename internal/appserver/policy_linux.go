package appserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"time"
)

// Codex 0.179 exposes sandbox and approval on resume, but not thread/read.
// Compare the returned settings to the last persisted turn_context. Never
// replay settings from disk as instructions or overrides.
type recordedPolicy struct {
	CWD      string
	Approval any    `json:"approval_policy"`
	Reviewer string `json:"approvals_reviewer"`
	Sandbox  struct {
		Type         string
		Network      any      `json:"network_access"`
		Roots        []string `json:"writable_roots"`
		ExcludeTmp   bool     `json:"exclude_tmpdir_env_var"`
		ExcludeSlash bool     `json:"exclude_slash_tmp"`
	} `json:"sandbox_policy"`
}

func (p recordedPolicy) matches(raw json.RawMessage, id, cwd string) bool {
	var r struct {
		Thread   Thread
		CWD      string
		Approval any    `json:"approvalPolicy"`
		Reviewer string `json:"approvalsReviewer"`
		Sandbox  struct {
			Type         string
			Network      any      `json:"networkAccess"`
			Roots        []string `json:"writableRoots"`
			ExcludeTmp   bool     `json:"excludeTmpdirEnvVar"`
			ExcludeSlash bool     `json:"excludeSlashTmp"`
		}
	}
	if json.Unmarshal(raw, &r) != nil || r.Thread.ID != id || r.Thread.CWD != cwd || r.CWD != cwd || p.CWD != cwd {
		return false
	}
	if p.Approval == nil || !reflect.DeepEqual(r.Approval, p.Approval) || p.Reviewer != "" && p.Reviewer != r.Reviewer {
		return false
	}
	a, b := p.Sandbox, r.Sandbox
	mode := map[string]string{"workspace-write": "workspaceWrite", "read-only": "readOnly", "danger-full-access": "dangerFullAccess", "external-sandbox": "externalSandbox"}[a.Type]
	if a.Network == nil {
		a.Network = false
	}
	if b.Network == nil {
		b.Network = false
	}
	if mode == "" || mode != b.Type || !reflect.DeepEqual(a.Network, b.Network) || a.ExcludeTmp != b.ExcludeTmp || a.ExcludeSlash != b.ExcludeSlash || len(a.Roots) != len(b.Roots) {
		return false
	}
	for i, v := range a.Roots {
		if v != b.Roots[i] {
			return false
		}
	}
	return true
}

func readPolicy(r io.Reader) (recordedPolicy, error) {
	var result recordedPolicy
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 65536), 32<<20)
	for scan.Scan() {
		if !bytes.Contains(scan.Bytes(), []byte(`"turn_context"`)) {
			continue
		}
		var row struct {
			Type    string
			Payload json.RawMessage
		}
		if json.Unmarshal(scan.Bytes(), &row) != nil {
			return result, ErrPolicy
		}
		if row.Type == "turn_context" {
			result = recordedPolicy{}
			if json.Unmarshal(row.Payload, &result) != nil {
				return result, ErrPolicy
			}
		}
	}
	if scan.Err() != nil || result.Approval == nil {
		return result, ErrPolicy
	}
	return result, nil
}

func savedPolicy(ctx context.Context, t Thread) (recordedPolicy, error) {
	var empty recordedPolicy
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		dir, err := os.UserHomeDir()
		if err != nil {
			return empty, err
		}
		home = filepath.Join(dir, ".codex")
	}
	dir := filepath.Join(home, "sessions")
	rel, err := filepath.Rel(dir, t.Path)
	if err != nil || !filepath.IsLocal(rel) || !strings.HasSuffix(rel, "-"+t.ID+".jsonl") {
		return empty, ErrPolicy
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return empty, err
	}
	defer root.Close()
	f, err := root.Open(rel)
	compressed := errors.Is(err, os.ErrNotExist)
	if compressed {
		f, err = root.Open(rel + ".zst")
	}
	if err != nil {
		return empty, err
	}
	defer f.Close()
	if info, e := f.Stat(); e != nil || !info.Mode().IsRegular() {
		return empty, ErrPolicy
	}
	if !compressed {
		return readPolicy(f)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "zstd", "-dc")
	cmd.Stdin = f
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return empty, err
	}
	if err = cmd.Start(); err != nil {
		return empty, err
	}
	p, err := readPolicy(pipe)
	if err != nil {
		cancel()
	}
	if e := cmd.Wait(); e != nil {
		return empty, e
	}
	return p, err
}

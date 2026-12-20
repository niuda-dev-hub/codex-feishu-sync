package appserver

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

func TestCatalogSourcesAndPrivacy(t *testing.T) {
	path := mockObserver(t, func(ws *websocket.Conn) {
		p := expectRPC(t, ws, "thread/list", `{"data":[{"id":"desktop","source":"vscode","originator":"Codex Desktop","preview":"sensitive"},{"source":"cli","id":"child","parentThreadId":"parent"},{"id":"tmp","source":"cli","ephemeral":true},{"id":"sub","source":"subAgent"}],"nextCursor":"two"}`)
		var args struct {
			CurrentAccountOnly, UseStateDbOnly bool
			Cursor                             string
		}
		if json.Unmarshal([]byte(p), &args) != nil || !args.CurrentAccountOnly || !args.UseStateDbOnly {
			t.Error("wrong account or history filters")
		}
		p = expectRPC(t, ws, "thread/list", `{"data":[{"id":"cli","source":"vscode","originator":"codex-tui"}]}`)
		if json.Unmarshal([]byte(p), &args) != nil || args.Cursor != "two" {
			t.Error("pagination failed")
		}
		ws.ReadMessage()
	})
	rows, err := Catalog(t.Context(), path)
	if err != nil || len(rows) != 2 || rows[0].Source != "Desktop" || rows[0].Name != "" || rows[1].Source != "CLI" {
		t.Fatal(rows, err)
	}
}

func TestSharedInheritsOriginalSettings(t *testing.T) {
	for _, mode := range []string{"idle", "active", "notLoaded", "policy-changed", "preview"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CODEX_HOME", home)
			if err := os.Mkdir(filepath.Join(home, "sessions"), 0700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(home, "sessions", "rollout-test-original.jsonl")
			if err := os.WriteFile(file, []byte(`{"type":"turn_context","payload":{"cwd":"`+home+`","approval_policy":"on-request","approvals_reviewer":"user","sandbox_policy":{"type":"workspace-write","network_access":false}}}`), 0600); err != nil {
				t.Fatal(err)
			}
			status := mode
			if mode == "policy-changed" || mode == "preview" {
				status = "notLoaded"
			}
			row := `{"id":"original","cwd":"` + home + `","source":"cli","status":{"type":"` + status + `"},"path":"` + file + `"}`
			path := mockObserver(t, func(ws *websocket.Conn) {
				expectRPC(t, ws, "thread/list", `{"data":[`+row+`]}`)
				expectRPC(t, ws, "thread/read", `{"thread":`+row+`}`)
				if mode == "preview" || mode == "active" {
					if _, _, err := ws.ReadMessage(); err == nil {
						t.Error("unexpected resume or submit")
					}
					return
				}
				if status == "notLoaded" {
					approval := "on-request"
					if mode == "policy-changed" {
						approval = "never"
					}
					p := expectRPC(t, ws, "thread/resume", `{"thread":`+row+`,"cwd":"`+home+`","approvalPolicy":"`+approval+`","approvalsReviewer":"user","sandbox":{"type":"workspaceWrite","writableRoots":[]}}`)
					if p != `{"excludeTurns":true,"threadId":"original"}` {
						t.Error(p)
					}
					if mode == "policy-changed" {
						if _, _, err := ws.ReadMessage(); err == nil {
							t.Error("unexpected write")
						}
						return
					}
				}
				p := expectRPC(t, ws, "turn/start", `{"turn":{"id":"accepted"}}`)
				var args map[string]any
				if json.Unmarshal([]byte(p), &args) != nil || len(args) != 2 || args["threadId"] != "original" || args["input"] == nil {
					t.Error("overrode thread settings", p)
				}
				ws.ReadMessage()
			})
			s, err := OpenShared(t.Context(), path, "original", home, mode != "preview")
			if mode == "policy-changed" {
				if !errors.Is(err, ErrPolicy) {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if mode == "preview" {
				if _, err := s.Submit(t.Context(), "blocked"); err == nil {
					t.Fatal("preview allowed submission")
				}
				if _, err := s.call(t.Context(), "thread/resume", map[string]string{"threadId": "original"}); err == nil {
					t.Fatal("preview allowed resume")
				}
			}
			if mode == "active" || mode == "preview" {
				return
			}
			id, err := s.Submit(t.Context(), "continue")
			if err != nil || id != "accepted" {
				t.Fatal(id, err)
			}
		})
	}
}

func TestPolicyScope(t *testing.T) {
	var p recordedPolicy
	if err := json.Unmarshal([]byte(`{"cwd":"/project","approval_policy":"on-request","approvals_reviewer":"user","sandbox_policy":{"type":"workspace-write","network_access":false,"writable_roots":["/project"]}}`), &p); err != nil {
		t.Fatal(err)
	}
	raw := `{"thread":{"id":"id","cwd":"/project"},"cwd":"/project","approvalPolicy":"on-request","approvalsReviewer":"user","sandbox":{"type":"workspaceWrite","networkAccess":false,"writableRoots":["/project"]}}`
	if !p.matches([]byte(raw), "id", "/project") {
		t.Fatal("same policy rejected")
	}
	for _, change := range [][2]string{{"false", "true"}, {"workspaceWrite", "dangerFullAccess"}, {"user", "other"}, {`["/project"]`, `["/project","/more"]`}, {"/project", "/other"}} {
		if p.matches([]byte(strings.Replace(raw, change[0], change[1], 1)), "id", "/project") {
			t.Error("accepted change", change)
		}
	}
}

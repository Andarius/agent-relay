//go:build linux

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFakeProc(t *testing.T, proc string, pid, ppid int, comm, cwd string, cmdline []string, env []string) {
	t.Helper()
	dir := filepath.Join(proc, fmt.Sprintf("%d", pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Field 22 (index 19 after ')') is starttime = "100".
	stat := fmt.Sprintf("%d (%s) S %d 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 100 0 0\n", pid, comm, ppid)
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.Join(cmdline, "\x00")+"\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "environ"), []byte(strings.Join(env, "\x00")+"\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cwd, filepath.Join(dir, "cwd")); err != nil {
		t.Fatal(err)
	}
}

func writeFakeClaudeSession(t *testing.T, sessionsDir string, m claudeSessionMeta) {
	t.Helper()
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(sessionsDir, fmt.Sprintf("%d.json", m.PID)), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScanAndDetectAgentsInProc(t *testing.T) {
	proc := t.TempDir()
	sessions := t.TempDir()

	writeFakeProc(t, proc, 100, 1, "agy", "/proj/agent-relay", []string{"agy", "--sandbox"}, nil)
	writeFakeProc(t, proc, 101, 100, "bash", "/proj/agent-relay", []string{"bash"}, nil)
	writeFakeProc(t, proc, 200, 1, "claude", "/proj/soren-ai", []string{"claude"}, nil)
	writeFakeClaudeSession(t, sessions, claudeSessionMeta{
		PID: 200, SessionID: "da9c0309-1111", Name: "evals-scoreboard-price-grids",
		Status: "busy", ProcStart: "100", Cwd: "/proj/soren-ai",
	})
	// Stale session file (wrong procStart) must be ignored.
	writeFakeProc(t, proc, 201, 1, "claude", "/proj/trame", []string{"claude"}, nil)
	writeFakeClaudeSession(t, sessions, claudeSessionMeta{
		PID: 201, SessionID: "stale-id", Name: "stale-name", ProcStart: "999",
	})
	// Helpers that must be skipped
	writeFakeProc(t, proc, 300, 1, "claude", "/proj/wt-local", []string{"claude", "remote-control"}, nil)
	writeFakeProc(t, proc, 400, 1, "codex", "/proj/foo", []string{"codex-linux-sandbox", "--foo"}, nil)
	writeFakeProc(t, proc, 401, 1, "codex", "/proj/foo", []string{"codex", "app-server", "daemon", "pid-update-loop"}, nil)
	// Codex's shared server, whose conversations are not told apart here
	writeFakeProc(t, proc, 402, 1, "codex", "/proj/foo", []string{"codex", "-c", "x=1", "app-server", "--listen", "unix://"}, nil)
	// Explicit AGENT_RELAY_NAME
	writeFakeProc(t, proc, 500, 1, "codex", "/proj/other", []string{"codex"}, []string{"AGENT_RELAY_NAME=codex-reviewer"})

	// pi shows its process title
	writeFakeProc(t, proc, 600, 1, "pi", "/proj/api", []string{"pi"}, nil)

	agents := scanAgentsInProc(proc, sessions, -1)
	if len(agents) != 6 {
		t.Fatalf("agents = %+v, want 6", agents)
	}
	if agents[0].Name != "agy-agent-relay" || agents[0].ID != "agy:100:100" {
		t.Fatalf("agy = %+v", agents[0])
	}
	if agents[1].Name != "evals-scoreboard-price-grids" || agents[1].ID != "claude:da9c0309-1111" || agents[1].Alias != "claude-soren-ai" || agents[1].Status != "busy" {
		t.Fatalf("claude named = %+v", agents[1])
	}
	if agents[2].Name != "claude-trame" || agents[2].ID != "claude:201:100" {
		t.Fatalf("claude stale-meta fallback = %+v", agents[2])
	}
	if agents[3].PID != 402 || !agents[3].server {
		t.Fatalf("codex server = %+v", agents[3])
	}
	if agents[4].Name != "codex-reviewer" || agents[4].ID != "codex:500:100" || agents[4].server {
		t.Fatalf("codex = %+v", agents[4])
	}
	if agents[5].Name != "pi-api" || agents[5].ID != "pi:600:100" || agents[5].Client != "pi" {
		t.Fatalf("pi = %+v", agents[5])
	}

	self, ok := detectAgentInProc(proc, sessions, 101)
	if !ok || self.Name != "agy-agent-relay" || self.ID != "agy:100:100" {
		t.Fatalf("detectAgentInProc(101) = %+v, %v", self, ok)
	}
}

//go:build linux

package main

import (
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

func TestScanAndDetectAgentsInProc(t *testing.T) {
	proc := t.TempDir()
	// Interactive agy and claude sessions
	writeFakeProc(t, proc, 100, 1, "agy", "/proj/agent-relay", []string{"agy", "--sandbox"}, nil)
	writeFakeProc(t, proc, 101, 100, "bash", "/proj/agent-relay", []string{"bash"}, nil)
	writeFakeProc(t, proc, 200, 1, "claude", "/proj/wt-local", []string{"claude"}, nil)
	// Helpers that must be skipped
	writeFakeProc(t, proc, 300, 1, "claude", "/proj/wt-local", []string{"claude", "remote-control"}, nil)
	writeFakeProc(t, proc, 400, 1, "codex", "/proj/foo", []string{"codex-linux-sandbox", "--foo"}, nil)
	// Explicit AGENT_RELAY_NAME
	writeFakeProc(t, proc, 500, 1, "codex", "/proj/other", []string{"codex"}, []string{"AGENT_RELAY_NAME=codex-reviewer"})

	agents := scanAgentsInProc(proc, -1)
	if len(agents) != 3 {
		t.Fatalf("agents = %+v, want 3", agents)
	}
	if agents[0].Name != "agy-agent-relay" || agents[1].Name != "claude-wt-local" || agents[2].Name != "codex-reviewer" {
		t.Fatalf("unexpected names: %+v", agents)
	}

	self, ok := detectAgentInProc(proc, 101)
	if !ok || self.Name != "agy-agent-relay" || self.PID != 100 {
		t.Fatalf("detectAgentInProc(101) = %+v, %v", self, ok)
	}
}

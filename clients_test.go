package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWireClients(t *testing.T) {
	bin, ws := t.TempDir(), t.TempDir()
	logf := filepath.Join(t.TempDir(), "calls")
	stub := "#!/bin/sh\necho \"$(pwd) ${0##*/} $*\" >> " + logf + "\necho \"done $*\"\n"
	for _, c := range knownClients {
		if err := os.WriteFile(filepath.Join(bin, c), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	cfg := &Config{Workspace: ws, Clients: []string{"claude", "codex", "agy"}, MCPListen: "127.0.0.1:8770", MCPToken: strings.Repeat("a", 64)}
	prog := &Progress{}
	if err := wireClients(cfg, prog); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(logf)
	calls := strings.Split(strings.TrimSpace(string(data)), "\n")
	url := "http://127.0.0.1:8770/mcp/" + cfg.MCPToken
	want := []string{
		ws + " claude mcp remove -s local agent-relay",
		ws + " claude mcp add -s local -t http agent-relay " + url,
		ws + " codex mcp remove agent-relay",
		ws + " codex mcp add agent-relay --url " + url,
		ws + " agy mcp remove agent-relay",
		ws + " agy mcp add -t http agent-relay " + url,
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
	if out, _ := clientRun(ws, cfg.MCPToken, "claude", url); strings.Contains(out, cfg.MCPToken) {
		t.Errorf("token leaked in output: %s", out)
	}
}

func TestWireSandboxUsesPerInstallEntry(t *testing.T) {
	url := "http://127.0.0.1:8770/mcp/" + strings.Repeat("a", 64)
	tests := []struct {
		name   string
		listed string
		want   []string
	}{
		{"existing sandbox", "relay-alice", []string{
			"mcp rm --force agent-relay-alice", "mcp add agent-relay-alice --url " + url, "ls",
			"mcp unload agent-relay --sandbox relay-alice", "mcp unload agent-relay-alice --sandbox relay-alice",
			"mcp load agent-relay-alice --sandbox relay-alice",
		}},
		{"new sandbox", "other", []string{
			"mcp rm --force agent-relay-alice", "mcp add agent-relay-alice --url " + url, "ls",
			"create --name relay-alice --static-mcp agent-relay-alice claude /ws",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			logf := filepath.Join(t.TempDir(), "calls")
			stub := "#!/bin/sh\necho \"$*\" >> " + logf + "\n[ \"$1\" = ls ] && echo " + tt.listed + "\nexit 0\n"
			if err := os.WriteFile(filepath.Join(bin, "sbx"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)
			cfg := &Config{Name: "alice", Sandbox: "relay-alice", Workspace: "/ws", MCPListen: "127.0.0.1:8770",
				MCPToken: strings.Repeat("a", 64)}
			if err := wireSandbox(cfg, &Progress{}); err != nil {
				t.Fatal(err)
			}
			data, _ := os.ReadFile(logf)
			if got := strings.TrimSpace(string(data)); got != strings.Join(tt.want, "\n") {
				t.Errorf("calls:\n%s\nwant:\n%s", got, strings.Join(tt.want, "\n"))
			}
		})
	}
}

func TestRequireSandbox(t *testing.T) {
	tests := []struct {
		name    string
		hasSbx  bool
		sandbox string
		clients []string
		bypass  bool
		wantErr string
	}{
		{"sandbox", true, "relay-alice", nil, false, ""},
		{"sbx missing", false, "relay-alice", nil, false, "sbx not found"},
		{"unsandboxed client", true, "", []string{"claude"}, false, "claude would run outside a sandbox"},
		{"no sandbox at all", true, "", nil, false, "no sandbox set"},
		{"bypass without sbx", false, "", []string{"claude"}, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			if tt.hasSbx {
				if err := os.WriteFile(filepath.Join(bin, "sbx"), []byte("#!/bin/sh\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin)
			err := requireSandbox(tt.sandbox, tt.clients, tt.bypass)
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("err=%v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestDoorbellOnce(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "doorbell.sh")
	if err := os.WriteFile(script, doorbellSH, 0o755); err != nil {
		t.Fatal(err)
	}
	inbox := filepath.Join(dir, "inbox")
	if err := os.MkdirAll(inbox, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(inbox, "msg-1.json")
	if err := os.WriteFile(marker, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("bash", script, "--once", inbox).CombinedOutput()
	if err != nil {
		t.Fatalf("doorbell --once failed: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "relay: new message msg-1, call read_inbox" {
		t.Errorf("out=%q", got)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("marker not removed: err=%v", err)
	}
}

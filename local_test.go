package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestLocalStoreMessagingAndPresence(t *testing.T) {
	ctx := context.Background()
	store, err := OpenLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	pid := os.Getpid()
	if err := store.Heartbeat(ctx, "claude", pid); err != nil {
		t.Fatal(err)
	}
	if err := store.Heartbeat(ctx, "agy", pid); err != nil {
		t.Fatal(err)
	}
	// Non-existent PID should be pruned from active sessions.
	if err := store.Heartbeat(ctx, "ghost", 999_999_999); err != nil {
		t.Fatal(err)
	}

	online, err := store.Send(ctx, "msg-1", "claude", "agy", "ping")
	if err != nil || !online {
		t.Fatalf("send to online agy: online=%v err=%v", online, err)
	}
	online, err = store.Send(ctx, "msg-2", "claude", "codex", "later")
	if err != nil || online {
		t.Fatalf("send to offline codex: online=%v err=%v", online, err)
	}

	peers, err := store.ListPeers(ctx, "claude")
	if err != nil {
		t.Fatal(err)
	}
	if len(peers) != 2 || peers[0] != (PeerStatus{Name: "agy", Reachable: true}) || peers[1] != (PeerStatus{Name: "codex", Reachable: false}) {
		t.Fatalf("peers = %+v", peers)
	}

	// Peek must not mark messages read.
	peek, err := store.PeekUnread(ctx, "agy")
	if err != nil || len(peek) != 1 || peek[0].Body != "ping" {
		t.Fatalf("peek = %+v err=%v", peek, err)
	}
	msgs, err := store.TakeInbox(ctx, "agy", false, 20)
	if err != nil || len(msgs) != 1 || msgs[0].From != "claude" || msgs[0].Body != "ping" {
		t.Fatalf("take = %+v err=%v", msgs, err)
	}
	if empty, err := store.TakeInbox(ctx, "agy", false, 20); err != nil || len(empty) != 0 {
		t.Fatalf("expected empty inbox after read, got %+v err=%v", empty, err)
	}
	if all, err := store.TakeInbox(ctx, "agy", true, 20); err != nil || len(all) != 1 {
		t.Fatalf("include_read = %+v err=%v", all, err)
	}
	// Isolation: codex only sees its own message.
	codexMsgs, err := store.TakeInbox(ctx, "codex", false, 20)
	if err != nil || len(codexMsgs) != 1 || codexMsgs[0].Body != "later" {
		t.Fatalf("codex inbox = %+v err=%v", codexMsgs, err)
	}
}

func connectInMemory(t *testing.T, srv *mcp.Server) *mcp.ClientSession {
	t.Helper()
	t1, t2 := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = srv.Run(ctx, t1) }()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	cs, err := c.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func TestLocalMCPWaitSecondsAndSelfReject(t *testing.T) {
	ctx := context.Background()
	store, err := OpenLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	claude := connectInMemory(t, newLocalMCPServer(store, "claude"))
	agy := connectInMemory(t, newLocalMCPServer(store, "agy"))

	// Reject messaging self.
	res, err := claude.CallTool(ctx, &mcp.CallToolParams{
		Name:      "send_message",
		Arguments: map[string]any{"to": "claude", "body": "loop"},
	})
	if err == nil && !res.IsError {
		t.Fatalf("expected error sending to self, got %+v", res)
	}

	// Start blocking read_inbox on claude, then reply from agy.
	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		r, err := claude.CallTool(ctx, &mcp.CallToolParams{
			Name:      "read_inbox",
			Arguments: map[string]any{"wait_seconds": 5},
		})
		if err != nil {
			t.Errorf("read_inbox: %v", err)
			return
		}
		done <- r
	}()

	time.Sleep(200 * time.Millisecond)
	if _, err := agy.CallTool(ctx, &mcp.CallToolParams{
		Name:      "send_message",
		Arguments: map[string]any{"to": "claude", "body": "answer from agy"},
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case r := <-done:
		var out InboxOut
		raw, _ := json.Marshal(r.StructuredContent)
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal %s: %v", raw, err)
		}
		if len(out.Messages) != 1 || out.Messages[0].From != "agy" || out.Messages[0].Body != "answer from agy" {
			t.Fatalf("got messages %+v", out.Messages)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("read_inbox wait_seconds did not wake up")
	}
}

func TestWatchLocalOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	store, err := OpenLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var buf bytes.Buffer
	errCh := make(chan error, 1)
	go func() { errCh <- watchLocal(ctx, store, "agy", true, &buf) }()

	time.Sleep(150 * time.Millisecond)
	if _, err := store.Send(ctx, "m-42", "claude", "agy", "hello"); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(buf.String()); got != "relay: new message m-42 from claude, run: agent-relay local inbox" {
		t.Errorf("watch output = %q", got)
	}
	// Watch must leave the message unread for read_inbox.
	msgs, err := store.TakeInbox(ctx, "agy", false, 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("expected unread message after watch, got %+v err=%v", msgs, err)
	}
}

func TestWireLocalClients(t *testing.T) {
	bin := t.TempDir()
	logf := filepath.Join(t.TempDir(), "calls")
	stub := "#!/bin/sh\necho \"${0##*/} $*\" >> " + logf + "\n"
	for _, c := range knownClients {
		if err := os.WriteFile(filepath.Join(bin, c), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	if err := wireLocalClients([]string{"claude", "codex", "agy"}, "/bin/agent-relay", &Progress{}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(logf)
	want := []string{
		"claude mcp remove -s user agent-relay-local",
		"claude mcp add -s user agent-relay-local -- /bin/agent-relay stdio --as claude",
		"codex mcp remove agent-relay-local",
		"codex mcp add agent-relay-local -- /bin/agent-relay stdio --as codex",
		"agy mcp remove agent-relay-local",
		"agy mcp add agent-relay-local -- /bin/agent-relay stdio --as agy",
	}
	if got := strings.TrimSpace(string(data)); got != strings.Join(want, "\n") {
		t.Errorf("calls:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
}

func TestLocalAgentNameAndDisambiguation(t *testing.T) {
	if got := localAgentName("", "agy", "/home/julien/Projects/agent-relay"); got != "agy-agent-relay" {
		t.Fatalf("got %q", got)
	}
	if got := localAgentName("My Custom_Box", "claude", "/tmp"); got != "my-custom-box" {
		t.Fatalf("got %q", got)
	}
	agents := disambiguateAgents([]LocalAgent{
		{Name: "claude-repo", PID: 100},
		{Name: "claude-repo", PID: 200},
		{Name: "agy-repo", PID: 300},
	})
	if agents[0].Name != "claude-repo-100" || agents[1].Name != "claude-repo-200" || agents[2].Name != "agy-repo" {
		t.Fatalf("disambiguated = %+v", agents)
	}
}

func TestDiscoverLocalPeersAndSkillInstall(t *testing.T) {
	ctx := context.Background()
	store, err := OpenLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	_, _ = store.Send(ctx, "m1", "agy-relay", "old-peer", "hi")
	scanned := []LocalAgent{
		{ID: "agy:10:100", Name: "agy-relay", Client: "agy", PID: 10, Cwd: "/proj/relay"},
		{ID: "claude:sess-1", Name: "evals-grids", Alias: "claude-wt", Client: "claude", PID: 20, Cwd: "/proj/wt", Status: "busy"},
	}
	peers, err := discoverLocalPeers(ctx, store, scanned, LocalAgent{ID: "agy:10:100", Name: "agy-relay", PID: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(peers) != 2 || peers[0].Name != "evals-grids" || !peers[0].Reachable || peers[0].Cwd != "/proj/wt" || peers[0].Status != "busy" ||
		peers[1].Name != "old-peer" || peers[1].Reachable {
		t.Fatalf("peers = %+v", peers)
	}

	// Send target resolution: by name, stable ID, unique alias, and ambiguous alias error.
	key, disp, online, err := resolveSendTarget("evals-grids", scanned, nil)
	if err != nil || key != "claude:sess-1" || disp != "evals-grids" || !online {
		t.Fatalf("resolve by name: %q %q %v %v", key, disp, online, err)
	}
	key, disp, online, err = resolveSendTarget("claude-wt", scanned, nil)
	if err != nil || key != "claude:sess-1" || disp != "evals-grids" || !online {
		t.Fatalf("resolve by alias: %q %q %v %v", key, disp, online, err)
	}
	ambig := append(scanned, LocalAgent{ID: "claude:sess-2", Name: "other-wt", Alias: "claude-wt", Client: "claude", PID: 21})
	if _, _, _, err := resolveSendTarget("claude-wt", ambig, nil); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous alias error, got %v", err)
	}

	home := t.TempDir()
	if err := installLocalSkill(home, &Progress{}); err != nil {
		t.Fatal(err)
	}
	for _, dir := range skillInstallDirs(home) {
		b, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
		if err != nil || !strings.Contains(string(b), "agent-relay local peers") {
			t.Fatalf("skill at %s: err=%v", dir, err)
		}
	}
	if err := uninstallLocalSkill(home, &Progress{}); err != nil {
		t.Fatal(err)
	}
	for _, dir := range skillInstallDirs(home) {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("skill dir still exists: %s", dir)
		}
	}
}

func TestLocalLogNamesMailboxesAndKeepsNewest(t *testing.T) {
	ctx := context.Background()
	store, err := OpenLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	insert := func(id, from, to, at string, read bool) {
		var readAt any
		if read {
			readAt = at
		}
		if _, err := store.db.Exec(`INSERT INTO local_messages (id, sender, recipient, body, created_at, read_at) VALUES (?, ?, ?, ?, ?, ?)`,
			id, from, to, "body "+id, at, readAt); err != nil {
			t.Fatal(err)
		}
	}
	insert("old", "trame-hub", "claude:abc", "2026-01-01T00:00:00Z", true)
	insert("stale", "trame-hub", "claude:abc", "2026-01-02T00:00:00Z", false)
	insert("a", "trame-hub", "claude:abc", "2026-03-01T10:00:00Z", true)
	insert("b", "trame-renderer", "trame-hub", "2026-03-01T10:01:00Z", false)
	insert("c", "trame-renderer", "codex:9:9", "2026-03-01T10:02:00Z", false)

	since, _ := time.Parse(time.RFC3339, "2026-02-01T00:00:00Z")
	for _, tc := range []struct {
		limit  int
		unread bool
		want   string
	}{
		{2, false, "b:trame-renderer>trame-hub:trame-hub:unread c:trame-renderer>codex:9:9:codex:9:9:unread"},
		// --unread keeps the old unread message, not the old read one
		{10, true, "stale:trame-hub>trame-renderer:claude:abc:unread a:trame-hub>trame-renderer:claude:abc:read b:trame-renderer>trame-hub:trame-hub:unread c:trame-renderer>codex:9:9:codex:9:9:unread"},
	} {
		msgs, err := store.Log(ctx, since, tc.limit, tc.unread)
		if err != nil {
			t.Fatal(err)
		}
		nameMessages(msgs, []LocalPeer{{ID: "claude:abc", Name: "trame-renderer"}, {Name: "trame-hub"}})
		got := []string{}
		for _, m := range msgs {
			got = append(got, m.ID+":"+m.From+">"+m.To+":"+m.ToKey+":"+map[bool]string{true: "read", false: "unread"}[m.ReadAt != nil])
		}
		if strings.Join(got, " ") != tc.want {
			t.Fatalf("log(unread=%v) = %v, want %v", tc.unread, got, tc.want)
		}
	}
}

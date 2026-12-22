package main

import (
	"context"
	"slices"
	"strconv"
	"testing"
)

func proc(client string, pid int, start, folder string) LocalAgent {
	id := client + ":" + strconv.Itoa(pid) + ":" + start
	return LocalAgent{ID: id, procID: id, Name: localAgentName("", client, folder), Client: client, PID: pid, Cwd: folder}
}

func TestLiveAgents(t *testing.T) {
	server := proc("codex", 40, "1", "/first")
	server.server = true
	tab := func(pid int) LocalAgent { return proc("codex", pid, "1", "") }
	chat := func(id, procID, folder string) conversation { return conversation{id: id, procID: procID, cwd: folder} }

	for _, tt := range []struct {
		name    string
		scanned []LocalAgent
		convs   []conversation // the last active first
		want    []string       // name=id
	}{
		{
			name:    "a shared codex server lists its open chat under that chat's folder, not the closed one",
			scanned: []LocalAgent{server, tab(41)},
			convs:   []conversation{chat("codex:t-new", "codex:40:1", "/proj/api"), chat("codex:t-old", "codex:40:1", "/proj/api")},
			want:    []string{"codex-api=codex:t-new"},
		},
		{
			name:    "two codex terminals in one folder are told apart by their chat",
			scanned: []LocalAgent{server, tab(41), tab(42)},
			convs:   []conversation{chat("codex:0000-aaaaaa", "codex:40:1", "/proj/api"), chat("codex:0000-bbbbbb", "codex:40:1", "/proj/api")},
			want:    []string{"codex-api-aaaaaa=codex:0000-aaaaaa", "codex-api-bbbbbb=codex:0000-bbbbbb"},
		},
		{
			name:    "a codex terminal that never used the relay is not listed when a server runs its chat",
			scanned: []LocalAgent{server, tab(41)},
		},
		{
			name:    "a codex without a server is one chat, the last resumed in it",
			scanned: []LocalAgent{tab(41)},
			convs:   []conversation{chat("codex:t-resumed", "codex:41:1", "/proj/api"), chat("codex:t-first", "codex:41:1", "/proj/api")},
			want:    []string{"codex-api=codex:t-resumed"},
		},
		{
			name:    "agy names keep the chat's suffix when its process changes",
			scanned: []LocalAgent{proc("agy", 50, "9", "/proj/api"), proc("agy", 51, "9", "/proj/api")},
			convs:   []conversation{chat("agy:0000-aaaaaa", "agy:50:9", "/proj/api"), chat("agy:0000-bbbbbb", "agy:51:9", "/proj/api"), chat("agy:0000-cccccc", "agy:50:1", "/proj/api")},
			want:    []string{"agy-api-aaaaaa=agy:0000-aaaaaa", "agy-api-bbbbbb=agy:0000-bbbbbb"},
		},
		{
			name:    "claude's own chat wins over the one recorded before /clear",
			scanned: []LocalAgent{{ID: "claude:now", procID: "claude:55:1", Name: "claude-api", Client: "claude", PID: 55}},
			convs:   []conversation{chat("claude:before", "claude:55:1", "/proj/api")},
			want:    []string{"claude-api=claude:now"},
		},
		{
			name:    "an agent whose chat is unknown keeps its process mailbox",
			scanned: []LocalAgent{proc("vibe", 60, "1", "/proj/api"), proc("agy", 61, "1", "/proj/api")},
			want:    []string{"vibe-api=vibe:60:1", "agy-api=agy:61:1"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, a := range liveAgents(tt.scanned, tt.convs) {
				got = append(got, a.Name+"="+a.ID)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMailWaitsForAClosedConversation(t *testing.T) {
	ctx := context.Background()
	store, err := OpenLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// two chats in one folder, then a reboot closes both
	for _, c := range []conversation{
		{id: "codex:0000-aaaaaa", procID: "codex:40:1", cwd: "/proj/api"},
		{id: "codex:0000-bbbbbb", procID: "codex:40:1", cwd: "/proj/api"},
	} {
		if err := store.recordConversation(ctx, c, true); err != nil {
			t.Fatal(err)
		}
	}
	known, err := store.conversations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for id, target := range map[string]string{"m1": "codex-api-aaaaaa", "m2": "codex:0000-aaaaaa"} {
		key, name, online, err := resolveSendTarget(target, nil, known)
		if err != nil || key != "codex:0000-aaaaaa" || name != "codex-api-aaaaaa" || online {
			t.Fatalf("%s: %q %q online=%v err=%v", target, key, name, online, err)
		}
		if _, err := store.Send(ctx, id, "agy-api", key, "review?"); err != nil {
			t.Fatal(err)
		}
	}

	// one is resumed in a new process, from a subfolder: its folder and mail are kept
	if err := store.recordConversation(ctx, conversation{id: "codex:0000-aaaaaa", procID: "codex:70:5", cwd: "/proj/api/src"}, false); err != nil {
		t.Fatal(err)
	}
	if known, err = store.conversations(ctx); err != nil {
		t.Fatal(err)
	}
	live := liveAgents([]LocalAgent{proc("codex", 70, "5", "")}, known)
	if len(live) != 1 || live[0].Name != "codex-api" || live[0].Cwd != "/proj/api" {
		t.Fatalf("live = %+v", live)
	}
	msgs, err := store.TakeInboxMulti(ctx, live[0].mailboxKeys(), false, 20)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("msgs = %+v err=%v", msgs, err)
	}

	// an address given before names stopped ending with the process ID
	if key, _, online, err := resolveSendTarget("codex-api-70", live, known); err != nil || key != live[0].ID || !online {
		t.Fatalf("old address: %q online=%v err=%v", key, online, err)
	}
}

func TestConversationOf(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", "codex-env")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "agy-sub")
	t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", "agy-root")
	for _, tt := range []struct {
		name, client string
		hook         localHookInput
		want         string
	}{
		{"codex command", "codex", localHookInput{}, "codex-env"},
		{"codex hook", "codex", localHookInput{SessionID: "codex-hook"}, "codex-hook"},
		{"agy command in a subagent", "agy", localHookInput{}, "agy-root"},
		{"agy hook", "agy", localHookInput{ConversationID: "c", RootConversationID: "r"}, "r"},
		{"variables inherited from the agent that started it", "vibe", localHookInput{SessionID: "v"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := conversationOf(tt.client, tt.hook); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

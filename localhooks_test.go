package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestRenameSurvivesMidSession(t *testing.T) {
	ctx := context.Background()
	store, err := OpenLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	before := LocalAgent{ID: "claude:sess-abc", Name: "claude-soren-ai", Client: "claude", PID: 409463}
	after := LocalAgent{ID: "claude:sess-abc", Name: "evals-scoreboard-price-grids", Alias: "claude-soren-ai", Client: "claude", PID: 409463}

	// Message 1 sent before rename (to old name -> resolved to stable ID).
	k1, _, _, err := resolveSendTarget("claude-soren-ai", []LocalAgent{before}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Send(ctx, "m1", "agy-track", k1, "before rename"); err != nil {
		t.Fatal(err)
	}

	// Session gets renamed mid-flight; Message 2 sent to new name -> same stable ID.
	k2, _, _, err := resolveSendTarget("evals-scoreboard-price-grids", []LocalAgent{after}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if k1 != k2 || k1 != "claude:sess-abc" {
		t.Fatalf("keys diverged: %q vs %q", k1, k2)
	}
	if _, err := store.Send(ctx, "m2", "agy-track", k2, "after rename"); err != nil {
		t.Fatal(err)
	}

	// Reading inbox after rename retrieves both messages.
	msgs, err := store.TakeInboxMulti(ctx, after.mailboxKeys(), false, 20)
	if err != nil || len(msgs) != 2 || msgs[0].Body != "before rename" || msgs[1].Body != "after rename" {
		t.Fatalf("msgs = %+v err=%v", msgs, err)
	}
}

func hookInput(t *testing.T, raw string) localHookInput {
	t.Helper()
	in, err := readHookInput(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func TestRunLocalHookAcrossClients(t *testing.T) {
	ctx := context.Background()
	store, err := OpenLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Claude: UserPromptSubmit injects additionalContext, second call does not repeat notified msg.
	claude := LocalAgent{ID: "claude:s1", Name: "evals", Client: "claude"}
	_, _ = store.Send(ctx, "m1", "agy-1", "claude:s1", "hello")
	resp, err := runLocalHook(ctx, store, claude, hookInput(t, `{"hook_event_name":"UserPromptSubmit"}`))
	if err != nil || resp == nil {
		t.Fatalf("claude UserPromptSubmit: resp=%v err=%v", resp, err)
	}
	b, _ := json.Marshal(resp)
	if !strings.Contains(string(b), "additionalContext") || !strings.Contains(string(b), "agy-1") {
		t.Fatalf("unexpected claude resp: %s", b)
	}
	// Already notified, not yet read -> should not spam again.
	if resp2, err := runLocalHook(ctx, store, claude, hookInput(t, `{"hook_event_name":"Stop"}`)); err != nil || resp2 != nil {
		t.Fatalf("expected no duplicate notify, got %v err=%v", resp2, err)
	}

	// New message while working -> Stop blocks for Claude.
	_, _ = store.Send(ctx, "m2", "codex-1", "claude:s1", "follow-up")
	resp, err = runLocalHook(ctx, store, claude, hookInput(t, `{"hook_event_name":"Stop"}`))
	b, _ = json.Marshal(resp)
	if err != nil || !strings.Contains(string(b), `"decision":"block"`) {
		t.Fatalf("claude Stop: %s err=%v", b, err)
	}

	// agy: Stop returns decision=continue, but skips subagent, USER_CANCELED, and continuationActive.
	agy := LocalAgent{ID: "agy:10:1", Name: "agy-relay", Client: "agy"}
	_, _ = store.Send(ctx, "m3", "evals", "agy:10:1", "done")
	if r, _ := runLocalHook(ctx, store, agy, hookInput(t, `{"hookEventName":"Stop","conversationId":"sub","rootConversationId":"root"}`)); r != nil {
		t.Fatalf("agy subagent Stop should be ignored, got %v", r)
	}
	if r, _ := runLocalHook(ctx, store, agy, hookInput(t, `{"hookEventName":"Stop","terminationReason":"USER_CANCELED"}`)); r != nil {
		t.Fatalf("agy USER_CANCELED should be ignored, got %v", r)
	}
	if r, _ := runLocalHook(ctx, store, agy, hookInput(t, `{"hookEventName":"Stop","continuationActive":true}`)); r != nil {
		t.Fatalf("agy continuationActive should be ignored, got %v", r)
	}
	resp, err = runLocalHook(ctx, store, agy, hookInput(t, `{"hookEventName":"Stop","conversationId":"root","rootConversationId":"root"}`))
	b, _ = json.Marshal(resp)
	if err != nil || !strings.Contains(string(b), `"decision":"continue"`) {
		t.Fatalf("agy Stop: %s err=%v", b, err)
	}

	// agy PreInvocation injects systemMessage.
	_, _ = store.Send(ctx, "m4", "evals", "agy:10:1", "ping")
	resp, err = runLocalHook(ctx, store, agy, hookInput(t, `{"hookEventName":"PreInvocation"}`))
	b, _ = json.Marshal(resp)
	if err != nil || !strings.Contains(string(b), `"injectSteps"`) || !strings.Contains(string(b), `"systemMessage"`) {
		t.Fatalf("agy PreInvocation: %s err=%v", b, err)
	}

	// Vibe post_agent returns decision=deny.
	vibe := LocalAgent{ID: "vibe:20:1", Name: "vibe-app", Client: "vibe"}
	_, _ = store.Send(ctx, "m5", "evals", "vibe:20:1", "check")
	resp, err = runLocalHook(ctx, store, vibe, hookInput(t, `{"hook_event_name":"post_agent"}`))
	b, _ = json.Marshal(resp)
	if err != nil || !strings.Contains(string(b), `"decision":"deny"`) {
		t.Fatalf("vibe post_agent: %s err=%v", b, err)
	}
}

func TestPatchHooksRoundTrip(t *testing.T) {
	// Claude/Codex JSON hooks preserve existing unrelated hooks.
	orig := []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"tramecli hook"}]}]}}`)
	added, err := patchJSONHooks(orig, "/usr/bin/agent-relay local hook")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(added), "tramecli hook") || !strings.Contains(string(added), "/usr/bin/agent-relay local hook") {
		t.Fatalf("patchJSONHooks add:\n%s", added)
	}
	// Idempotent re-add should not duplicate.
	added2, err := patchJSONHooks(added, "/usr/bin/agent-relay local hook")
	if err != nil || string(added) != string(added2) {
		t.Fatalf("not idempotent:\n%s\nvs\n%s", added, added2)
	}
	removed, err := patchJSONHooks(added, "")
	if err != nil || strings.Contains(string(removed), "agent-relay") || !strings.Contains(string(removed), "tramecli hook") {
		t.Fatalf("patchJSONHooks remove:\n%s", removed)
	}

	// agy hooks.json preserves existing top-level keys.
	agyOrig := []byte(`{"orca":{"Stop":[{"type":"command","command":"orca.sh"}]}}`)
	agyAdd, err := patchAgyHooks(agyOrig, "/usr/bin/agent-relay local hook")
	if err != nil || !strings.Contains(string(agyAdd), `"orca"`) || !strings.Contains(string(agyAdd), `"PreInvocation"`) {
		t.Fatalf("patchAgyHooks add:\n%s", agyAdd)
	}
	agyRm, err := patchAgyHooks(agyAdd, "")
	if err != nil || strings.Contains(string(agyRm), `"agent-relay"`) || !strings.Contains(string(agyRm), `"orca"`) {
		t.Fatalf("patchAgyHooks remove:\n%s", agyRm)
	}

	// Vibe hooks.toml preserves existing entries.
	vibeOrig := []byte("[[hooks]]\nname = \"other\"\n")
	vibeAdd := patchVibeHooks(vibeOrig, "/usr/bin/agent-relay local hook")
	if !strings.Contains(string(vibeAdd), `name = "other"`) || !strings.Contains(string(vibeAdd), vibeHookHead) {
		t.Fatalf("patchVibeHooks add:\n%s", vibeAdd)
	}
	vibeRm := patchVibeHooks(vibeAdd, "")
	if strings.Contains(string(vibeRm), "agent-relay") || !strings.Contains(string(vibeRm), `name = "other"`) {
		t.Fatalf("patchVibeHooks remove:\n%s", vibeRm)
	}
}

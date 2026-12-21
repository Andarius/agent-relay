package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestClaimUnnotifiedNeverClaimsTwice(t *testing.T) {
	ctx := context.Background()
	store, err := OpenLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for i := range 20 {
		if _, err := store.Send(ctx, "m"+string(rune('a'+i)), "codex-hub", "claude:s1", "hi"); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	total := 0
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			senders, err := store.ClaimUnnotified(ctx, []string{"claude:s1"})
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			total += len(senders)
			mu.Unlock()
		})
	}
	wg.Wait()
	if total != 20 {
		t.Fatalf("claimed %d notices for 20 messages", total)
	}
}

func TestChannelAnnouncesEachUnreadMessageOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	store, err := OpenLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Send(ctx, "m1", "codex-hub", "claude:s1", "hello"); err != nil {
		t.Fatal(err)
	}
	serverT, clientT := mcp.NewInMemoryTransports()
	go func() { _ = serveChannel(ctx, store, func() []string { return []string{"claude:s1"} }, serverT) }()
	conn, err := clientT.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := jsonrpc.MakeID("1")
	write := func(m jsonrpc.Message) {
		if err := conn.Write(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	probe, _ := jsonrpc.MakeID("probe")
	write(&jsonrpc.Request{ID: probe, Method: "server/discover", Params: json.RawMessage(`{}`)})
	write(&jsonrpc.Request{ID: id, Method: "initialize", Params: json.RawMessage(`{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}`)})
	var caps string
	notices := 0
	for notices < 1 {
		msg, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		switch m := msg.(type) {
		case *jsonrpc.Response:
			if m.ID == probe {
				// refused, so Claude Code falls back to the handshake that carries notifications
				if m.Error == nil {
					t.Fatalf("server/discover answered: %s", m.Result)
				}
				continue
			}
			caps = string(m.Result)
			write(&jsonrpc.Request{Method: "notifications/initialized", Params: json.RawMessage(`{}`)})
		case *jsonrpc.Request:
			if m.Method == channelMethod {
				notices++
				if !strings.Contains(string(m.Params), "1 unread message(s) from codex-hub") {
					t.Fatalf("notice = %s", m.Params)
				}
			}
		}
	}
	if !strings.Contains(caps, `"claude/channel"`) {
		t.Fatalf("server does not declare the channel: %s", caps)
	}
	// Announced, but notified_at stays unset so hooks still fire if the session has no channel.
	if senders, _ := store.ClaimUnnotified(ctx, []string{"claude:s1"}); len(senders) != 1 {
		t.Fatalf("channel claimed the hook's notice: %v", senders)
	}
	seen := map[string]bool{"m1": true}
	if n, _ := channelNotice(ctx, store, []string{"claude:s1"}, seen); n != "" {
		t.Fatalf("announced twice: %q", n)
	}
}

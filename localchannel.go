package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	channelMethod    = "notifications/claude/channel"
	channelPollEvery = 2 * time.Second
)

// channelTransport keeps the connection so the server can send the channel notification the SDK has no method for.
type channelTransport struct {
	mcp.Transport
	conn chan mcp.Connection
}

func (t *channelTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	c, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	t.conn <- c
	return legacyConn{c}, nil
}

// legacyConn refuses `server/discover`: Claude Code drops channel notifications on the stateless protocol it negotiates.
type legacyConn struct{ mcp.Connection }

func (c legacyConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	for {
		msg, err := c.Connection.Read(ctx)
		if req, ok := msg.(*jsonrpc.Request); err == nil && ok && req.Method == "server/discover" && req.ID.IsValid() {
			if err := c.Write(ctx, &jsonrpc.Response{ID: req.ID, Error: &jsonrpc.Error{Code: -32601, Message: "method not found"}}); err != nil {
				return nil, err
			}
			continue
		}
		return msg, err
	}
}

// channelNotice returns the notice for unread messages not announced yet, marking them in seen; "" when none.
// It leaves notified_at alone: the server can't tell whether the session enabled the channel, and hooks must still fire if not.
func channelNotice(ctx context.Context, store *LocalStore, keys []string, seen map[string]bool) (string, error) {
	msgs, err := store.PeekUnreadMulti(ctx, keys)
	if err != nil {
		return "", err
	}
	var senders []string
	for _, m := range msgs {
		if !seen[m.ID] {
			seen[m.ID] = true
			senders = append(senders, m.From)
		}
	}
	if len(senders) == 0 {
		return "", nil
	}
	return hookNotice(senders), nil
}

// serveChannel runs a tool-less MCP server that pushes a notice into the Claude Code session on each new message.
func serveChannel(ctx context.Context, store *LocalStore, keys func() []string, transport mcp.Transport) error {
	ready := make(chan struct{})
	srv := mcp.NewServer(&mcp.Implementation{Name: "agent-relay-channel", Version: "0.3.0"}, &mcp.ServerOptions{
		Instructions: "Messages from other local agents are announced as <channel source=\"agent-relay-channel\">: run `agent-relay local inbox` to read them. " + untrustedMsg,
		Capabilities: &mcp.ServerCapabilities{Experimental: map[string]any{"claude/channel": map[string]any{}}},
		InitializedHandler: func(context.Context, *mcp.InitializedRequest) {
			select {
			case <-ready:
			default:
				close(ready)
			}
		},
	})
	ct := &channelTransport{Transport: transport, conn: make(chan mcp.Connection, 1)}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		var conn mcp.Connection
		select {
		case conn = <-ct.conn:
		case <-ctx.Done():
			return
		}
		select {
		case <-ready:
		case <-ctx.Done():
			return
		}
		seen := map[string]bool{}
		for {
			if notice, err := channelNotice(ctx, store, keys(), seen); err == nil && notice != "" {
				params, _ := json.Marshal(map[string]any{"content": notice, "meta": map[string]string{"source": "agent-relay"}})
				_ = conn.Write(ctx, &jsonrpc.Request{Method: channelMethod, Params: params})
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(channelPollEvery):
			}
		}
	}()
	return srv.Run(ctx, ct)
}

func cmdLocalChannel(args []string) error {
	fs := flag.NewFlagSet("local channel", flag.ExitOnError)
	as := fs.String("as", "", "local mailbox to announce (default: auto-detected)")
	dir := fs.String("dir", "", "state directory (default ~/.local/share/agent-relay/local)")
	_ = fs.Parse(args)
	stateDir, err := localStateDir(*dir)
	if err != nil {
		return err
	}
	store, err := OpenLocalStore(stateDir)
	if err != nil {
		return err
	}
	defer store.Close()
	self, err := store.join(context.Background(), *as, localHookInput{})
	if err != nil {
		return fmt.Errorf("local channel: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Re-resolve on each poll: /clear or a resume changes the Claude session ID.
	keys := func() []string {
		if cur, err := store.whoAmI(ctx, *as, localHookInput{}); err == nil {
			return cur.mailboxKeys()
		}
		return self.mailboxKeys()
	}
	return serveChannel(ctx, store, keys, &mcp.StdioTransport{})
}

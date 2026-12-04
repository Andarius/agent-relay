package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"
)

const (
	localMCPName   = "agent-relay-local"
	sessionTTL     = 60 * time.Second
	heartbeatEvery = 20 * time.Second
	localPollEvery = 150 * time.Millisecond
	maxWaitSeconds = 300
)

// LocalStore backs same-machine stdio relays with one shared SQLite WAL database.
type LocalStore struct{ db *sql.DB }

func localStateDir(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	if h := os.Getenv("AGENT_RELAY_HOME"); h != "" {
		return filepath.Join(h, "local"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local/share/agent-relay/local"), nil
}

func OpenLocalStore(dir string) (*LocalStore, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "local.db")
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS local_messages (
			id TEXT PRIMARY KEY,
			sender TEXT NOT NULL,
			recipient TEXT NOT NULL,
			body TEXT NOT NULL,
			created_at TEXT NOT NULL,
			read_at TEXT
		);
		CREATE INDEX IF NOT EXISTS idx_local_messages_inbox
			ON local_messages(recipient, read_at, created_at);
		CREATE TABLE IF NOT EXISTS local_sessions (
			name TEXT NOT NULL,
			pid INTEGER NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (name, pid)
		);
	`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("init local schema: %w", err)
	}
	return &LocalStore{db: db}, nil
}

func (s *LocalStore) Close() error { return s.db.Close() }

func (s *LocalStore) Heartbeat(ctx context.Context, name string, pid int) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO local_sessions (name, pid, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(name, pid) DO UPDATE SET updated_at = excluded.updated_at`,
		name, pid, now())
	return err
}

func (s *LocalStore) Leave(name string, pid int) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = s.db.ExecContext(ctx, `DELETE FROM local_sessions WHERE name = ? AND pid = ?`, name, pid)
}

func (s *LocalStore) activeSessions(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, pid, updated_at FROM local_sessions`)
	if err != nil {
		return nil, err
	}
	type sess struct {
		name string
		pid  int
	}
	alive := map[string]bool{}
	var stale []sess
	cutoff := time.Now().UTC().Add(-sessionTTL)
	for rows.Next() {
		var name, ts string
		var pid int
		if err := rows.Scan(&name, &pid, &ts); err != nil {
			rows.Close()
			return nil, err
		}
		t, err := time.Parse(time.RFC3339, ts)
		if err == nil && t.After(cutoff) && pidAlive(pid) {
			alive[name] = true
		} else {
			stale = append(stale, sess{name, pid})
		}
	}
	rows.Close()
	for _, st := range stale {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM local_sessions WHERE name = ? AND pid = ?`, st.name, st.pid)
	}
	return alive, nil
}

func (s *LocalStore) ListPeers(ctx context.Context, self string) ([]PeerStatus, error) {
	alive, err := s.activeSessions(ctx)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for n := range alive {
		names[n] = true
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT sender FROM local_messages UNION SELECT DISTINCT recipient FROM local_messages`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		names[n] = true
	}
	rows.Close()
	delete(names, self)

	out := make([]PeerStatus, 0, len(names))
	for n := range names {
		out = append(out, PeerStatus{Name: n, Reachable: alive[n]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *LocalStore) Send(ctx context.Context, id, sender, recipient, body string) (online bool, err error) {
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO local_messages (id, sender, recipient, body, created_at) VALUES (?, ?, ?, ?, ?)`,
		id, sender, recipient, body, now()); err != nil {
		return false, err
	}
	alive, err := s.activeSessions(ctx)
	if err != nil {
		return false, nil
	}
	return alive[recipient], nil
}

func (s *LocalStore) TakeInbox(ctx context.Context, recipient string, includeRead bool, limit int) ([]Message, error) {
	where := "recipient = ?"
	if !includeRead {
		where += " AND read_at IS NULL"
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, sender, body, created_at, read_at IS NULL FROM local_messages WHERE `+where+` ORDER BY created_at LIMIT ?`,
		recipient, limit)
	if err != nil {
		return nil, err
	}
	msgs := []Message{}
	var unread []any
	for rows.Next() {
		var m Message
		var isUnread bool
		if err := rows.Scan(&m.ID, &m.From, &m.Body, &m.ReceivedAt, &isUnread); err != nil {
			rows.Close()
			return nil, err
		}
		msgs = append(msgs, m)
		if isUnread {
			unread = append(unread, m.ID)
		}
	}
	rows.Close()
	if len(unread) > 0 {
		q := `UPDATE local_messages SET read_at = ? WHERE id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(unread)), ",") + `)`
		if _, err := s.db.ExecContext(ctx, q, append([]any{now()}, unread...)...); err != nil {
			return nil, err
		}
	}
	return msgs, nil
}

func (s *LocalStore) PeekUnread(ctx context.Context, recipient string) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, sender, body, created_at FROM local_messages WHERE recipient = ? AND read_at IS NULL ORDER BY created_at`,
		recipient)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var msgs []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.From, &m.Body, &m.ReceivedAt); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// LocalMCPServer builds the stdio MCP server for one local mailbox.
type LocalInboxIn struct {
	IncludeRead bool `json:"include_read,omitempty" jsonschema:"also return messages already read"`
	Limit       int  `json:"limit,omitempty" jsonschema:"max messages, 1-100, default 20"`
	WaitSeconds int  `json:"wait_seconds,omitempty" jsonschema:"wait up to N seconds (max 300) for an unread message before returning"`
}

func newLocalMCPServer(store *LocalStore, self string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: localMCPName, Version: "0.2.0"}, &mcp.ServerOptions{
		Instructions: fmt.Sprintf(
			"You are %q on the local agent relay. Talk to other agents on this machine with list_peers, send_message, and read_inbox (use wait_seconds to wait for a reply). "+
				"To watch for incoming messages, run `agent-relay local watch --as %s` (Claude Code: Monitor tool; agy or background-exit agents: pass --once and re-arm after read_inbox). %s",
			self, self, untrustedMsg,
		),
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "list_peers", Description: "List local agents on this machine and whether they are currently running."},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ListPeersOut, error) {
			peers, err := store.ListPeers(ctx, self)
			return nil, ListPeersOut{Peers: peers}, err
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "send_message", Description: "Send a text message to another local agent on this machine."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in SendIn) (*mcp.CallToolResult, SendOut, error) {
			if !nameRe.MatchString(in.To) || in.To == self {
				return nil, SendOut{}, fmt.Errorf("invalid target %q: use lowercase letters, digits and dashes, and not self (%s)", in.To, self)
			}
			if strings.TrimSpace(in.Body) == "" || len(in.Body) > maxBody {
				return nil, SendOut{}, fmt.Errorf("body must be 1..%d chars", maxBody)
			}
			id := uuid.NewString()
			online, err := store.Send(ctx, id, self, in.To, in.Body)
			if err != nil {
				return nil, SendOut{}, err
			}
			status := "queued"
			if online {
				status = "delivered"
			}
			return nil, SendOut{ID: id, Status: status}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "read_inbox", Description: "Return received messages oldest first and mark them read; set wait_seconds to wait for a reply."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in LocalInboxIn) (*mcp.CallToolResult, InboxOut, error) {
			limit := in.Limit
			if limit <= 0 {
				limit = 20
			}
			limit = min(limit, 100)
			wait := min(max(in.WaitSeconds, 0), maxWaitSeconds)
			deadline := time.Now().Add(time.Duration(wait) * time.Second)
			for {
				msgs, err := store.TakeInbox(ctx, self, in.IncludeRead, limit)
				if err != nil {
					return nil, InboxOut{}, err
				}
				if len(msgs) > 0 || wait == 0 || in.IncludeRead || !time.Now().Before(deadline) {
					return nil, InboxOut{Note: untrustedMsg, Messages: msgs}, nil
				}
				select {
				case <-ctx.Done():
					return nil, InboxOut{}, ctx.Err()
				case <-time.After(localPollEvery):
				}
			}
		})
	return srv
}

// CLI commands

func cmdStdio(args []string) error {
	fs := flag.NewFlagSet("stdio", flag.ExitOnError)
	as := fs.String("as", "", "local mailbox name (e.g. claude, codex, agy)")
	dir := fs.String("dir", "", "state directory (default ~/.local/share/agent-relay/local)")
	_ = fs.Parse(args)
	if !nameRe.MatchString(*as) {
		return fmt.Errorf("--as %q: use lowercase letters, digits and dashes", *as)
	}
	stateDir, err := localStateDir(*dir)
	if err != nil {
		return err
	}
	store, err := OpenLocalStore(stateDir)
	if err != nil {
		return err
	}
	defer store.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	pid := os.Getpid()
	if err := store.Heartbeat(ctx, *as, pid); err != nil {
		return err
	}
	defer store.Leave(*as, pid)

	go func() {
		t := time.NewTicker(heartbeatEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_ = store.Heartbeat(ctx, *as, pid)
			}
		}
	}()

	srv := newLocalMCPServer(store, *as)
	return srv.Run(ctx, &mcp.StdioTransport{})
}

func cmdLocal(args []string) error {
	const localUsage = `Usage:
  agent-relay local setup [--agent claude|codex|agy ...]   attach local stdio MCP to installed CLIs
  agent-relay local status [--dir DIR]                     list currently running local agents
  agent-relay local watch --as NAME [--once] [--dir DIR]   wait for incoming messages and print a line
  agent-relay local uninstall [--agent ...] [--dir DIR]    detach local stdio MCP and delete local messages
`
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, localUsage)
		os.Exit(2)
	}
	switch args[0] {
	case "setup", "init":
		return cmdLocalSetup(args[1:])
	case "uninstall", "remove":
		return cmdLocalUninstall(args[1:])
	case "watch":
		return cmdLocalWatch(args[1:])
	case "status":
		return cmdLocalStatus(args[1:])
	case "-h", "--help", "help":
		fmt.Print(localUsage)
		return nil
	default:
		fmt.Fprint(os.Stderr, localUsage)
		os.Exit(2)
		return nil
	}
}

func localClientCommands(client, bin string) (rm, add []string) {
	switch client {
	case "claude":
		return []string{"claude", "mcp", "remove", "-s", "user", localMCPName},
			[]string{"claude", "mcp", "add", "-s", "user", localMCPName, "--", bin, "stdio", "--as", "claude"}
	case "codex":
		return []string{"codex", "mcp", "remove", localMCPName},
			[]string{"codex", "mcp", "add", localMCPName, "--", bin, "stdio", "--as", "codex"}
	case "agy":
		return []string{"agy", "mcp", "remove", localMCPName},
			[]string{"agy", "mcp", "add", localMCPName, "--", bin, "stdio", "--as", "agy"}
	}
	return nil, nil
}

func resolveSelfBin() (string, error) {
	if p, err := exec.LookPath("agent-relay"); err == nil {
		return p, nil
	}
	return os.Executable()
}

func wireLocalClients(clients []string, bin string, prog *Progress) error {
	for _, c := range clients {
		if !slices.Contains(knownClients, c) {
			return fmt.Errorf("client %q: want one of %s", c, strings.Join(knownClients, ", "))
		}
		if _, err := exec.LookPath(c); err != nil {
			prog.Add("%s not found: skipping it", c)
			continue
		}
		rm, add := localClientCommands(c, bin)
		_, _ = clientRun("", "", rm...)
		if out, err := clientRun("", "", add...); err != nil {
			return fmt.Errorf("%s: %v: %s", strings.Join(add[:3], " "), err, lastLine(out))
		}
		prog.Add("attached %s to %s (stdio --as %s)", localMCPName, c, c)
	}
	return nil
}

func unwireLocalClients(clients []string, prog *Progress) {
	for _, c := range clients {
		if _, err := exec.LookPath(c); err != nil {
			continue
		}
		rm, _ := localClientCommands(c, "")
		if _, err := clientRun("", "", rm...); err == nil {
			prog.Add("detached %s from %s", localMCPName, c)
		}
	}
}

func cmdLocalSetup(args []string) error {
	fs := flag.NewFlagSet("local setup", flag.ExitOnError)
	var agents listFlag
	fs.Var(&agents, "agent", "client to attach (claude, codex, agy); repeatable (default: all installed)")
	_ = fs.Parse(args)
	if len(agents) == 0 {
		for _, c := range knownClients {
			if _, err := exec.LookPath(c); err == nil {
				agents = append(agents, c)
			}
		}
	}
	if len(agents) == 0 {
		return errors.New("no supported agent CLI found (claude, codex, agy)")
	}
	bin, err := resolveSelfBin()
	if err != nil {
		return err
	}
	prog := &Progress{echo: true}
	if err := wireLocalClients(agents, bin, prog); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "\nReady. Restart any already-open agent sessions so they load", localMCPName+".")
	return nil
}

func cmdLocalUninstall(args []string) error {
	fs := flag.NewFlagSet("local uninstall", flag.ExitOnError)
	dir := fs.String("dir", "", "state directory (default ~/.local/share/agent-relay/local)")
	var agents listFlag
	fs.Var(&agents, "agent", "client to detach; repeatable (default: all known)")
	_ = fs.Parse(args)
	if len(agents) == 0 {
		agents = knownClients
	}
	prog := &Progress{echo: true}
	unwireLocalClients(agents, prog)
	stateDir, err := localStateDir(*dir)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(stateDir); err != nil {
		return err
	}
	prog.Add("deleted local relay state at %s", stateDir)
	return nil
}

func cmdLocalStatus(args []string) error {
	fs := flag.NewFlagSet("local status", flag.ExitOnError)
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
	peers, err := store.ListPeers(context.Background(), "")
	if err != nil {
		return err
	}
	if len(peers) == 0 {
		fmt.Println("no local agents active")
		return nil
	}
	for _, p := range peers {
		st := "offline"
		if p.Reachable {
			st = "online"
		}
		fmt.Printf("%-16s %s\n", p.Name, st)
	}
	return nil
}

func watchLocal(ctx context.Context, store *LocalStore, recipient string, once bool, out io.Writer) error {
	seen := map[string]bool{}
	for {
		msgs, err := store.PeekUnread(ctx, recipient)
		if err != nil {
			return err
		}
		found := false
		for _, m := range msgs {
			if seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			found = true
			fmt.Fprintf(out, "relay: new message %s from %s, call read_inbox\n", m.ID, m.From)
		}
		if once && found {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(localPollEvery):
		}
	}
}

func cmdLocalWatch(args []string) error {
	fs := flag.NewFlagSet("local watch", flag.ExitOnError)
	as := fs.String("as", "", "local mailbox to watch (e.g. claude, codex, agy)")
	once := fs.Bool("once", false, "exit after printing the first batch of unread messages")
	dir := fs.String("dir", "", "state directory (default ~/.local/share/agent-relay/local)")
	_ = fs.Parse(args)
	if !nameRe.MatchString(*as) {
		return fmt.Errorf("--as %q: use lowercase letters, digits and dashes", *as)
	}
	stateDir, err := localStateDir(*dir)
	if err != nil {
		return err
	}
	store, err := OpenLocalStore(stateDir)
	if err != nil {
		return err
	}
	defer store.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return watchLocal(ctx, store, *as, *once, os.Stdout)
}

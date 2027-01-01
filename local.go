package main

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed assets/skills/agent-relay/SKILL.md
var localSkillMD []byte

const (
	localMCPName   = "agent-relay-local"
	sessionTTL     = 60 * time.Second
	heartbeatEvery = 20 * time.Second
	localPollEvery = 150 * time.Millisecond
	maxWaitSeconds = 300
)

// LocalPeer describes one local agent mailbox and whether it is currently running.
type LocalPeer struct {
	ID        string `json:"id,omitempty"`
	Name      string `json:"name"`
	Alias     string `json:"alias,omitempty"`
	Reachable bool   `json:"reachable"`
	Client    string `json:"client,omitempty"`
	PID       int    `json:"pid,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	Status    string `json:"status,omitempty"`
}

func (a LocalAgent) mailboxKeys() []string {
	var keys []string
	ids := []string{a.ID, a.Name, a.Alias}
	if !a.server {
		ids = append(ids, a.procID) // sent before its conversation was known
	}
	for _, k := range ids {
		if k != "" && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	return keys
}

// LocalStore backs same-machine relays (CLI or stdio MCP) with one shared SQLite WAL database.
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
	const schema = `
		CREATE TABLE IF NOT EXISTS local_messages (
			id TEXT PRIMARY KEY,
			sender TEXT NOT NULL,
			recipient TEXT NOT NULL,
			body TEXT NOT NULL,
			created_at TEXT NOT NULL,
			read_at TEXT,
			notified_at TEXT
		);
		CREATE INDEX IF NOT EXISTS idx_local_messages_inbox
			ON local_messages(recipient, read_at, created_at);
		CREATE TABLE IF NOT EXISTS local_requests (
			request_id TEXT PRIMARY KEY,
			asker TEXT NOT NULL,
			claimed_by TEXT,
			claim_until REAL,
			attempt INTEGER NOT NULL DEFAULT 0,
			reply_id TEXT UNIQUE
		);
		CREATE INDEX IF NOT EXISTS idx_local_requests_open
			ON local_requests(asker) WHERE reply_id IS NULL;
		CREATE TABLE IF NOT EXISTS local_sessions (
			name TEXT NOT NULL,
			pid INTEGER NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (name, pid)
		);
		CREATE TABLE IF NOT EXISTS local_conversations (
			id TEXT PRIMARY KEY,
			proc TEXT NOT NULL,
			name TEXT NOT NULL,
			cwd TEXT NOT NULL,
			seen_at INTEGER NOT NULL
		);
	`
	// Concurrent first opens can return SQLITE_BUSY immediately while enabling WAL.
	for delay := 10 * time.Millisecond; ; delay *= 2 {
		_, err = db.Exec(schema)
		if err == nil {
			break
		}
		e, ok := errors.AsType[*sqlite.Error](err)
		if !ok || e.Code() != sqlite3.SQLITE_BUSY || delay > 80*time.Millisecond {
			db.Close()
			return nil, fmt.Errorf("init local schema: %w", err)
		}
		time.Sleep(delay)
	}
	// Migrate stores created before notified_at existed.
	_, _ = db.Exec(`ALTER TABLE local_messages ADD COLUMN notified_at TEXT`)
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

func (s *LocalStore) messagePeers(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT sender FROM local_messages UNION SELECT DISTINCT recipient FROM local_messages`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	return names, rows.Err()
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
	hist, err := s.messagePeers(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range hist {
		names[n] = true
	}
	delete(names, self)

	out := make([]PeerStatus, 0, len(names))
	for n := range names {
		out = append(out, PeerStatus{Name: n, Reachable: alive[n]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

const insertLocalMessage = `INSERT INTO local_messages (id, sender, recipient, body, created_at) VALUES (?, ?, ?, ?, ?)`

func (s *LocalStore) Send(ctx context.Context, id, sender, recipient, body string) (online bool, err error) {
	if _, err := s.db.ExecContext(ctx, insertLocalMessage, id, sender, recipient, body, now()); err != nil {
		return false, err
	}
	return s.mailboxOnline(ctx, recipient), nil
}

func (s *LocalStore) mailboxOnline(ctx context.Context, recipient string) bool {
	alive, err := s.activeSessions(ctx)
	return err == nil && alive[recipient]
}

func recipientClause(recipients []string) (string, []any) {
	args := make([]any, len(recipients))
	for i, r := range recipients {
		args[i] = r
	}
	if len(recipients) == 1 {
		return "recipient = ?", args
	}
	return "recipient IN (" + strings.TrimSuffix(strings.Repeat("?,", len(recipients)), ",") + ")", args
}

func (s *LocalStore) TakeInbox(ctx context.Context, recipient string, includeRead bool, limit int) ([]Message, error) {
	return s.TakeInboxMulti(ctx, []string{recipient}, includeRead, limit)
}

func (s *LocalStore) TakeInboxMulti(ctx context.Context, recipients []string, includeRead bool, limit int) ([]Message, error) {
	if len(recipients) == 0 {
		return []Message{}, nil
	}
	where, args := recipientClause(recipients)
	if !includeRead {
		where += " AND read_at IS NULL"
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, sender, body, created_at, read_at IS NULL, `+requestFields+` FROM local_messages WHERE `+where+` ORDER BY created_at, rowid LIMIT ?`,
		args...)
	if err != nil {
		return nil, err
	}
	msgs := []Message{}
	var unread []any
	for rows.Next() {
		var m Message
		var isUnread bool
		if err := rows.Scan(&m.ID, &m.From, &m.Body, &m.ReceivedAt, &isUnread, &m.Request, &m.ReplyTo); err != nil {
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
		ts := now()
		q := `UPDATE local_messages SET read_at = ?, notified_at = COALESCE(notified_at, ?) WHERE id IN (` +
			strings.TrimSuffix(strings.Repeat("?,", len(unread)), ",") + `)`
		if _, err := s.db.ExecContext(ctx, q, append([]any{ts, ts}, unread...)...); err != nil {
			return nil, err
		}
	}
	return msgs, nil
}

func (s *LocalStore) WaitInbox(ctx context.Context, recipient string, includeRead bool, limit, waitSeconds int) ([]Message, error) {
	return s.WaitInboxMulti(ctx, func() []string { return []string{recipient} }, includeRead, limit, waitSeconds)
}

func (s *LocalStore) WaitInboxMulti(ctx context.Context, recipients func() []string, includeRead bool, limit, waitSeconds int) ([]Message, error) {
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 100)
	wait := min(max(waitSeconds, 0), maxWaitSeconds)
	deadline := time.Now().Add(time.Duration(wait) * time.Second)
	for {
		msgs, err := s.TakeInboxMulti(ctx, recipients(), includeRead, limit)
		if err != nil {
			return nil, err
		}
		if len(msgs) > 0 || wait == 0 || includeRead || !time.Now().Before(deadline) {
			return msgs, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(localPollEvery):
		}
	}
}

func (s *LocalStore) PeekUnread(ctx context.Context, recipient string) ([]Message, error) {
	return s.PeekUnreadMulti(ctx, []string{recipient})
}

func (s *LocalStore) PeekUnreadMulti(ctx context.Context, recipients []string) ([]Message, error) {
	return s.peekLocal(ctx, recipients, false)
}

func (s *LocalStore) peekLocal(ctx context.Context, recipients []string, pending bool) ([]Message, error) {
	if len(recipients) == 0 {
		return nil, nil
	}
	where, args := recipientClause(recipients)
	query := `SELECT id, sender, body, created_at FROM local_messages WHERE ` + where + ` AND read_at IS NULL`
	if pending {
		query += ` UNION ALL SELECT id, sender, body, created_at FROM local_requests
			JOIN local_messages ON id = request_id
			WHERE reply_id IS NULL AND (claim_until IS NULL OR claim_until <= unixepoch('subsec'))
				AND read_at IS NOT NULL AND ` + where
		args = append(args, args...)
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY created_at", args...)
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

// ClaimUnnotified returns senders of unread, unnotified messages and marks them notified so hooks don't repeat.
// One UPDATE ... RETURNING, so two concurrent hooks never both claim the same message.
func (s *LocalStore) ClaimUnnotified(ctx context.Context, recipients []string) ([]string, error) {
	if len(recipients) == 0 {
		return nil, nil
	}
	where, args := recipientClause(recipients)
	rows, err := s.db.QueryContext(ctx,
		`UPDATE local_messages SET notified_at = ? WHERE `+where+` AND read_at IS NULL AND notified_at IS NULL RETURNING sender`,
		append([]any{now()}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var senders []string
	for rows.Next() {
		var sender string
		if err := rows.Scan(&sender); err != nil {
			return nil, err
		}
		senders = append(senders, sender)
	}
	return senders, rows.Err()
}

// Identity and peer discovery

func localAgentName(explicit, client, cwd string) string {
	raw := explicit
	if raw == "" {
		base := filepath.Base(cwd)
		if cwd != "" && base != "" && base != "/" && base != "." {
			raw = client + "-" + base
		} else {
			raw = client
		}
	}
	n := slug(raw)
	if n == "" {
		return client
	}
	return n
}

func resolveLocalIdentity(explicitAs string) (LocalAgent, error) {
	if explicitAs != "" {
		if !nameRe.MatchString(explicitAs) {
			return LocalAgent{}, fmt.Errorf("--as %q: use lowercase letters, digits and dashes", explicitAs)
		}
		return LocalAgent{ID: explicitAs, Name: explicitAs}, nil
	}
	if envName := strings.TrimSpace(os.Getenv("AGENT_RELAY_NAME")); envName != "" {
		if !nameRe.MatchString(envName) {
			return LocalAgent{}, fmt.Errorf("AGENT_RELAY_NAME %q: use lowercase letters, digits and dashes", envName)
		}
		if a, ok := detectSelfAgent(); ok {
			a.Name = envName
			return a, nil
		}
		return LocalAgent{ID: envName, Name: envName}, nil
	}
	if a, ok := detectSelfAgent(); ok {
		return a, nil
	}
	return LocalAgent{}, errors.New("could not detect agent identity: pass --as NAME or set $AGENT_RELAY_NAME")
}

// resolveSendTarget maps a peer name, folder alias, or stable ID to the agent's stable mailbox ID: a live one's,
// else that of a recorded conversation, which reads it once resumed.
func resolveSendTarget(target string, scanned []LocalAgent, known []conversation) (recipientKey, displayName string, online bool, err error) {
	for _, a := range scanned {
		if a.Name == target || (a.ID != "" && a.ID == target) {
			key := a.ID
			if key == "" {
				key = a.Name
			}
			return key, a.Name, true, nil
		}
	}
	var aliasMatches []LocalAgent
	for _, a := range scanned {
		// a conversation's name used to end with its process ID
		oldName := a.Client != "" && strings.HasPrefix(target, a.Client+"-") && strings.HasSuffix(target, "-"+strconv.Itoa(a.PID))
		if oldName || (a.Alias != "" && a.Alias == target) {
			aliasMatches = append(aliasMatches, a)
		}
	}
	if len(aliasMatches) == 1 {
		a := aliasMatches[0]
		key := a.ID
		if key == "" {
			key = a.Name
		}
		return key, a.Name, true, nil
	}
	if len(aliasMatches) > 1 {
		names := make([]string, len(aliasMatches))
		for i, a := range aliasMatches {
			names[i] = a.Name
		}
		return "", "", false, fmt.Errorf("ambiguous target %q; specify one of: %s", target, strings.Join(names, ", "))
	}
	for _, c := range known {
		if name := c.agent(LocalAgent{}).uniqueName(); target == c.id || target == name {
			return c.id, name, false, nil
		}
	}
	if !nameRe.MatchString(target) {
		return "", "", false, fmt.Errorf("invalid target %q: use a peer name from `agent-relay local peers`", target)
	}
	return target, target, false, nil
}

func discoverLocalPeers(ctx context.Context, store *LocalStore, scanned []LocalAgent, self LocalAgent) ([]LocalPeer, error) {
	byName := map[string]LocalPeer{}
	knownIDs := map[string]bool{}
	for _, a := range scanned {
		if a.ID != "" {
			knownIDs[a.ID] = true
		}
		if a.Alias != "" {
			knownIDs[a.Alias] = true
		}
		if (self.ID != "" && a.ID == self.ID) || (self.Name != "" && a.Name == self.Name) {
			continue
		}
		byName[a.Name] = LocalPeer{
			ID: a.ID, Name: a.Name, Alias: a.Alias, Reachable: true,
			Client: a.Client, PID: a.PID, Cwd: a.Cwd, Status: a.Status,
		}
	}
	alive, err := store.activeSessions(ctx)
	if err != nil {
		return nil, err
	}
	for name := range alive {
		if name == self.Name || name == self.ID || knownIDs[name] {
			continue
		}
		p := byName[name]
		p.Name, p.Reachable = name, true
		byName[name] = p
	}
	hist, err := store.messagePeers(ctx)
	if err != nil {
		return nil, err
	}
	for _, name := range hist {
		// Hide raw internal stable IDs (e.g. claude:<uuid>) from offline history.
		if name == self.Name || name == self.ID || knownIDs[name] || strings.Contains(name, ":") {
			continue
		}
		if _, ok := byName[name]; !ok {
			byName[name] = LocalPeer{Name: name, Reachable: false}
		}
	}
	out := make([]LocalPeer, 0, len(byName))
	for _, p := range byName {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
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
			msgs, err := store.WaitInbox(ctx, self, in.IncludeRead, in.Limit, in.WaitSeconds)
			if err != nil {
				return nil, InboxOut{}, err
			}
			return nil, InboxOut{Note: untrustedMsg, Messages: msgs}, nil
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
  agent-relay local peers [--as NAME] [--json]               list other local agents and their folders
  agent-relay local send [--as NAME] <to> [msg...]           send a message (or read message from stdin)
  agent-relay local ask [--as NAME] <to> [question...]       send a question and print its request id
  agent-relay local pending [--as NAME] [--sent] [--json]    list unanswered questions, including those already read
  agent-relay local claim [--as NAME] [--ttl 30m] <id>       take one request before working on it
  agent-relay local reply [--attempt N] <id> [answer...]      answer a claimed request (or read from stdin)
  agent-relay local inbox [--as NAME] [--wait N] [--all]     read received messages (optionally wait up to N seconds)
  agent-relay local watch [--as NAME] [--once] [--pending]   watch unread mail, optionally also unclaimed questions
  agent-relay local whoami [--as NAME] [--json]              print this agent's detected name and stable ID
  agent-relay local status [--json]                          list all local agents including self
  agent-relay local log [--since 24h] [--limit N] [--unread] [--json]  list recent messages between local agents
  agent-relay local channel [--as NAME]                      Claude Code channel: wakes an idle session on new messages
  agent-relay local skill <install|uninstall|print>          install or remove the local agent-relay skill (no MCP)
  agent-relay local hooks <install|uninstall> [CLI ...]      install or remove automatic inbox hooks (claude, codex, agy, vibe)
  agent-relay local hook                                     hook handler invoked by agent CLIs on stdin
  agent-relay local setup [--agent claude|codex|agy ...]     attach local stdio MCP to installed CLIs
  agent-relay local uninstall [--agent ...]                  detach local stdio MCP and delete local messages
`
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, localUsage)
		os.Exit(2)
	}
	switch args[0] {
	case "peers", "ls":
		return cmdLocalPeers(args[1:], false)
	case "status":
		return cmdLocalPeers(args[1:], true)
	case "whoami":
		return cmdLocalWhoami(args[1:])
	case "log":
		return cmdLocalLog(args[1:])
	case "channel":
		return cmdLocalChannel(args[1:])
	case "send", "ask", "reply":
		return cmdLocalSend(args[0], args[1:])
	case "pending", "claim":
		return cmdLocalRequests(args[0], args[1:])
	case "inbox":
		return cmdLocalInbox(args[1:])
	case "watch":
		return cmdLocalWatch(args[1:])
	case "skill":
		return cmdLocalSkill(args[1:])
	case "hooks":
		return cmdLocalHooks(args[1:])
	case "hook":
		return cmdLocalHook(args[1:])
	case "setup", "init":
		return cmdLocalSetup(args[1:])
	case "uninstall", "remove":
		return cmdLocalUninstall(args[1:])
	case "-h", "--help", "help":
		fmt.Print(localUsage)
		return nil
	default:
		fmt.Fprint(os.Stderr, localUsage)
		os.Exit(2)
		return nil
	}
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func cmdLocalWhoami(args []string) error {
	fs := flag.NewFlagSet("local whoami", flag.ExitOnError)
	as := fs.String("as", "", "override mailbox name")
	asJSON := fs.Bool("json", false, "output JSON")
	_ = fs.Parse(args)
	stateDir, err := localStateDir("")
	if err != nil {
		return err
	}
	store, err := OpenLocalStore(stateDir)
	if err != nil {
		return err
	}
	defer store.Close()
	id, err := store.join(context.Background(), *as, localHookInput{})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(id)
	}
	if id.Cwd != "" {
		fmt.Printf("%s (id=%s client=%s pid=%d cwd=%s)\n", id.Name, id.ID, id.Client, id.PID, id.Cwd)
	} else {
		fmt.Println(id.Name)
	}
	return nil
}

func cmdLocalPeers(args []string, includeSelf bool) error {
	fs := flag.NewFlagSet("local peers", flag.ExitOnError)
	as := fs.String("as", "", "override own mailbox name")
	dir := fs.String("dir", "", "state directory (default ~/.local/share/agent-relay/local)")
	asJSON := fs.Bool("json", false, "output JSON")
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

	ctx := context.Background()
	var self LocalAgent
	if !includeSelf {
		if id, err := store.join(ctx, *as, localHookInput{}); err == nil {
			self = id
		}
	}
	live, err := store.scanLive(ctx)
	if err != nil {
		return err
	}
	peers, err := discoverLocalPeers(ctx, store, live, self)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(map[string]any{"peers": peers})
	}
	if len(peers) == 0 {
		fmt.Println("no local agents found")
		return nil
	}
	for _, p := range peers {
		st := "offline"
		if p.Reachable {
			st = "online"
			if p.Status != "" {
				st = p.Status
			}
		}
		if p.Cwd != "" {
			fmt.Printf("%-32s %-8s %-6s %s\n", p.Name, st, p.Client, p.Cwd)
		} else {
			fmt.Printf("%-32s %s\n", p.Name, st)
		}
	}
	return nil
}

func cmdLocalSend(action string, args []string) error {
	fs := flag.NewFlagSet("local "+action, flag.ExitOnError)
	as := fs.String("as", "", "override sender mailbox name")
	dir := fs.String("dir", "", "state directory (default ~/.local/share/agent-relay/local)")
	asJSON := fs.Bool("json", false, "output JSON")
	var attempt int
	if action == "reply" {
		fs.IntVar(&attempt, "attempt", 1, "attempt number returned by claim")
	}
	_ = fs.Parse(args)
	rest := fs.Args()
	if len(rest) == 0 {
		target := "<to>"
		if action == "reply" {
			target = "<request-id>"
		}
		return fmt.Errorf("usage: agent-relay local %s [--as NAME] %s [message...]", action, target)
	}
	to := rest[0]
	var body string
	if len(rest) > 1 {
		body = strings.Join(rest[1:], " ")
	} else {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, maxBody+1))
		if err != nil {
			return err
		}
		body = strings.TrimRight(string(b), "\r\n")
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

	ctx := context.Background()
	self, err := store.join(ctx, *as, localHookInput{})
	if err != nil {
		return err
	}
	if strings.TrimSpace(body) == "" || len(body) > maxBody {
		return fmt.Errorf("body must be 1..%d chars", maxBody)
	}
	id := uuid.NewString()
	var displayName string
	var online bool
	if action == "reply" {
		displayName, err = store.reply(ctx, self, to, id, body, attempt)
		if err != nil {
			return err
		}
		live, _ := store.scanLive(ctx)
		online = store.mailboxOnline(ctx, displayName) || slices.ContainsFunc(live, func(a LocalAgent) bool {
			return a.ID == displayName || a.Name == displayName
		})
	} else {
		known, err := store.conversations(ctx)
		if err != nil {
			return err
		}
		key, name, live, err := resolveSendTarget(to, liveAgents(scanRunningAgents(), known), known)
		if err != nil {
			return err
		}
		if key == self.ID || key == self.Name {
			return fmt.Errorf("cannot send to self (%s)", self.Name)
		}
		displayName = name
		if action == "ask" {
			if err := store.ask(ctx, self, key, id, body); err != nil {
				return err
			}
			online = live || store.mailboxOnline(ctx, key)
		} else {
			delivered, err := store.Send(ctx, id, self.Name, key, body)
			if err != nil {
				return err
			}
			online = live || delivered
		}
	}
	status := "queued"
	if online {
		status = "delivered"
	}
	if *asJSON {
		return printJSON(SendOut{ID: id, Status: status})
	}
	fmt.Printf("%s %s (from %s to %s)\n", status, id, self.Name, displayName)
	return nil
}

func cmdLocalInbox(args []string) error {
	fs := flag.NewFlagSet("local inbox", flag.ExitOnError)
	as := fs.String("as", "", "override recipient mailbox name")
	dir := fs.String("dir", "", "state directory (default ~/.local/share/agent-relay/local)")
	wait := fs.Int("wait", 0, "wait up to N seconds (max 300) for an unread message")
	all := fs.Bool("all", false, "include messages already read")
	limit := fs.Int("limit", 20, "max messages, 1-100")
	asJSON := fs.Bool("json", false, "output JSON")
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
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	resolveKeys := func() []string {
		if cur, err := store.whoAmI(ctx, *as, localHookInput{}); err == nil {
			return cur.mailboxKeys()
		}
		return self.mailboxKeys()
	}
	msgs, err := store.WaitInboxMulti(ctx, resolveKeys, *all, *limit, *wait)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	if *asJSON {
		return printJSON(InboxOut{Note: untrustedMsg, Messages: msgs})
	}
	if len(msgs) == 0 {
		fmt.Printf("inbox empty (%s)\n", self.Name)
		return nil
	}
	fmt.Println("Note:", untrustedMsg)
	for _, m := range msgs {
		fmt.Printf("\n[%s] from %s (id=%s)%s\n%s\n", m.ReceivedAt, m.From, m.ID, requestLabel(m.Request, m.ReplyTo), m.Body)
	}
	return nil
}

func watchLocal(ctx context.Context, store *LocalStore, recipient string, once bool, out io.Writer) error {
	return watchLocalMulti(ctx, store, func() []string { return []string{recipient} }, once, false, out)
}

func watchLocalMulti(ctx context.Context, store *LocalStore, recipients func() []string, once, pending bool, out io.Writer) error {
	seen := map[string]bool{}
	for {
		msgs, err := store.peekLocal(ctx, recipients(), pending)
		if err != nil {
			return err
		}
		found := false
		current := make(map[string]bool, len(msgs))
		for _, m := range msgs {
			current[m.ID] = true
			if seen[m.ID] {
				continue
			}
			found = true
			hint := "agent-relay local inbox"
			if pending {
				hint += " and agent-relay local pending"
			}
			fmt.Fprintf(out, "relay: new message %s from %s, run: %s\n", m.ID, m.From, hint)
		}
		// Once a claim expires, the same request needs a new notice.
		seen = current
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
	as := fs.String("as", "", "local mailbox to watch (default: auto-detected)")
	once := fs.Bool("once", false, "exit after printing the first batch of unread messages")
	pending := fs.Bool("pending", false, "include unclaimed requests even when already read")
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
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Re-resolve mailbox keys on each poll so session renames never drop messages.
	resolveKeys := func() []string {
		if cur, err := store.whoAmI(ctx, *as, localHookInput{}); err == nil {
			return cur.mailboxKeys()
		}
		return self.mailboxKeys()
	}
	return watchLocalMulti(ctx, store, resolveKeys, *once, *pending, os.Stdout)
}

// Skill install/uninstall

func skillInstallDirs(home string) []string {
	return []string{
		filepath.Join(home, ".agents", "skills", "agent-relay"),
		filepath.Join(home, ".claude", "skills", "agent-relay"),
	}
}

func installLocalSkill(home string, prog *Progress) error {
	for _, dir := range skillInstallDirs(home) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		dst := filepath.Join(dir, "SKILL.md")
		if err := os.WriteFile(dst, localSkillMD, 0o644); err != nil {
			return err
		}
		prog.Add("installed skill at %s", dst)
	}
	return nil
}

func uninstallLocalSkill(home string, prog *Progress) error {
	for _, dir := range skillInstallDirs(home) {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		prog.Add("removed skill %s", dir)
	}
	return nil
}

func cmdLocalSkill(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: agent-relay local skill <install|uninstall|print>")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	prog := &Progress{echo: true}
	switch args[0] {
	case "install":
		return installLocalSkill(home, prog)
	case "uninstall", "remove":
		return uninstallLocalSkill(home, prog)
	case "print":
		_, err := os.Stdout.Write(localSkillMD)
		return err
	default:
		return errors.New("usage: agent-relay local skill <install|uninstall|print>")
	}
}

// Local stdio MCP setup/uninstall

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

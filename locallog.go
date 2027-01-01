package main

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"
)

// LogMessage is one local message as `local log` reports it: From/To are peer names when known.
type LogMessage struct {
	ID         string  `json:"id"`
	From       string  `json:"from"`
	To         string  `json:"to"`
	FromKey    string  `json:"from_key"`
	ToKey      string  `json:"to_key"`
	Body       string  `json:"body"`
	CreatedAt  string  `json:"created_at"`
	ReadAt     *string `json:"read_at"`
	NotifiedAt *string `json:"notified_at"`
	Request    bool    `json:"request,omitempty"`
	ReplyTo    string  `json:"reply_to,omitempty"`
}

// Log returns the messages sent since `since` (plus every unread one when `unread`), oldest first, at most `limit` (the newest kept).
func (s *LocalStore) Log(ctx context.Context, since time.Time, limit int, unread bool) ([]LogMessage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, sender, recipient, body, created_at, read_at, notified_at, `+requestFields+` FROM (
			SELECT * FROM local_messages WHERE created_at >= ? OR (? AND read_at IS NULL) ORDER BY created_at DESC, id DESC LIMIT ?
		) ORDER BY created_at, id`, since.UTC().Format(time.RFC3339), unread, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LogMessage
	for rows.Next() {
		var m LogMessage
		if err := rows.Scan(&m.ID, &m.FromKey, &m.ToKey, &m.Body, &m.CreatedAt, &m.ReadAt, &m.NotifiedAt, &m.Request, &m.ReplyTo); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// nameMessages fills From/To with the name of the peer owning each mailbox key, else the key itself.
func nameMessages(msgs []LogMessage, peers []LocalPeer) {
	names := map[string]string{}
	for _, p := range peers {
		for _, k := range []string{p.Name, p.Alias, p.ID} {
			if k != "" {
				names[k] = p.Name
			}
		}
	}
	name := func(k string) string {
		if n, ok := names[k]; ok {
			return n
		}
		return k
	}
	for i := range msgs {
		msgs[i].From, msgs[i].To = name(msgs[i].FromKey), name(msgs[i].ToKey)
	}
}

func cmdLocalLog(args []string) error {
	fs := flag.NewFlagSet("local log", flag.ExitOnError)
	dir := fs.String("dir", "", "state directory (default ~/.local/share/agent-relay/local)")
	since := fs.Duration("since", 24*time.Hour, "only messages sent within this duration")
	limit := fs.Int("limit", 500, "max messages, the newest kept")
	unread := fs.Bool("unread", false, "also list unread messages older than --since")
	asJSON := fs.Bool("json", false, "output JSON: {peers, messages}")
	_ = fs.Parse(args)
	if *limit < 1 {
		return fmt.Errorf("--limit must be at least 1")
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
	live, err := store.scanLive(ctx)
	if err != nil {
		return err
	}
	peers, err := discoverLocalPeers(ctx, store, live, LocalAgent{})
	if err != nil {
		return err
	}
	msgs, err := store.Log(ctx, time.Now().Add(-*since), *limit, *unread)
	if err != nil {
		return err
	}
	nameMessages(msgs, peers)
	if *asJSON {
		if msgs == nil {
			msgs = []LogMessage{}
		}
		return printJSON(map[string]any{"peers": peers, "messages": msgs})
	}
	for _, m := range msgs {
		state := ""
		if m.ReadAt == nil {
			state = " (unread)"
		}
		state += requestLabel(m.Request, m.ReplyTo)
		line, _, _ := strings.Cut(m.Body, "\n")
		fmt.Printf("%s  %s → %s%s  %s\n", m.CreatedAt, m.From, m.To, state, line)
	}
	return nil
}

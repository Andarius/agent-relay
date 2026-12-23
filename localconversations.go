package main

import (
	"cmp"
	"context"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// LocalAgent is a discovered interactive agent on this machine.
type LocalAgent struct {
	ID     string `json:"id,omitempty"`
	Name   string `json:"name"`
	Alias  string `json:"alias,omitempty"`
	Client string `json:"client,omitempty"`
	PID    int    `json:"pid,omitempty"`
	Cwd    string `json:"cwd,omitempty"`
	Status string `json:"status,omitempty"`
	procID string // <client>:<pid>:<start>, also its ID when the conversation is unknown
	server bool   // a Codex app server: one process, several conversations
}

// conversation is an agent's chat as its last relay command or hook recorded it; it outlives the process.
type conversation struct {
	id, procID, name, cwd string
}

func (c conversation) agent(proc LocalAgent) LocalAgent {
	client, _, _ := strings.Cut(c.id, ":")
	proc.ID, proc.Client, proc.Cwd = c.id, client, c.cwd
	proc.Name, proc.Alias = localAgentName(c.name, client, c.cwd), ""
	if folder := localAgentName("", client, c.cwd); folder != proc.Name {
		proc.Alias = folder
	}
	return proc
}

// conversationOf returns the chat running this command, from the hook input or the variables Codex and agy set.
func conversationOf(client string, hook localHookInput) string {
	switch client {
	case "codex":
		return cmp.Or(hook.SessionID, os.Getenv("CODEX_THREAD_ID"))
	case "agy":
		return cmp.Or(hook.RootConversationID, hook.ConversationID,
			os.Getenv("ANTIGRAVITY_ROOT_CONVERSATION_ID"), os.Getenv("ANTIGRAVITY_CONVERSATION_ID"))
	}
	return ""
}

func (s *LocalStore) recordConversation(ctx context.Context, c conversation, folderKnown bool) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO local_conversations (id, proc, name, cwd, seen_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET proc = excluded.proc, name = excluded.name, seen_at = excluded.seen_at,
			cwd = CASE WHEN ? THEN excluded.cwd ELSE cwd END`,
		c.id, c.procID, c.name, c.cwd, time.Now().UnixMilli(), folderKnown)
	return err
}

// conversations lists the recorded chats, the last active first.
func (s *LocalStore) conversations(ctx context.Context) ([]conversation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, proc, name, cwd FROM local_conversations ORDER BY seen_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []conversation
	for rows.Next() {
		var c conversation
		if err := rows.Scan(&c.id, &c.procID, &c.name, &c.cwd); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// liveAgents turns the scanned processes into the agents to write to, each as its conversation when known.
func liveAgents(scanned []LocalAgent, convs []conversation) []LocalAgent {
	byProc := map[string][]conversation{}
	for _, c := range convs {
		byProc[c.procID] = append(byProc[c.procID], c)
	}
	server, terminals := false, 0
	for _, a := range scanned {
		if a.server {
			server = true
		} else if a.Client == "codex" && len(byProc[a.procID]) == 0 {
			terminals++
		}
	}
	var live []LocalAgent
	for _, a := range scanned {
		own := byProc[a.procID]
		switch {
		case a.ID != a.procID:
			live = append(live, a) // Claude names its own chat
		case a.server:
			// the server doesn't tell which chats were closed: keep one per open terminal, the last active
			for _, c := range own[:min(len(own), max(terminals, 1))] {
				live = append(live, c.agent(a))
			}
		case len(own) > 0:
			live = append(live, own[0].agent(a))
		case a.Client == "codex" && server:
			// a terminal of that server: its chat is listed above
		default:
			live = append(live, a)
		}
	}
	return disambiguateAgents(live)
}

func (s *LocalStore) scanLive(ctx context.Context) ([]LocalAgent, error) {
	convs, err := s.conversations(ctx)
	if err != nil {
		return nil, err
	}
	return liveAgents(scanRunningAgents(), convs), nil
}

// whoAmI resolves this command's mailbox without recording it, so it can run on every poll.
func (s *LocalStore) whoAmI(ctx context.Context, as string, hook localHookInput) (LocalAgent, error) {
	self, err := resolveLocalIdentity(as)
	if err != nil || self.procID == "" {
		return self, err
	}
	convs, err := s.conversations(ctx)
	if err != nil {
		return self, err
	}
	if chat := conversationOf(self.Client, hook); chat != "" {
		self.ID = self.Client + ":" + chat
		if i := slices.IndexFunc(convs, func(c conversation) bool { return c.id == self.ID }); i >= 0 {
			self = convs[i].agent(self)
		}
	}
	for _, a := range liveAgents(scanRunningAgents(), convs) {
		if a.ID == self.ID {
			return a, nil
		}
	}
	return self, nil
}

// join is whoAmI for a command or hook starting now: it first records the conversation, so others can write to it.
func (s *LocalStore) join(ctx context.Context, as string, hook localHookInput) (LocalAgent, error) {
	self, err := resolveLocalIdentity(as)
	if err != nil || self.procID == "" {
		return self, err
	}
	c := conversation{id: self.ID, procID: self.procID, cwd: hook.Cwd}
	if chat := conversationOf(self.Client, hook); chat != "" {
		c.id = self.Client + ":" + chat
	}
	if self.Name != localAgentName("", self.Client, self.Cwd) {
		c.name = self.Name
	}
	if c.id != c.procID {
		if c.cwd == "" && !self.server {
			c.cwd = self.Cwd
		}
		known := c.cwd != ""
		if !known {
			c.cwd, _ = os.Getwd() // may be a subfolder: only a first guess
		}
		if err := s.recordConversation(ctx, c, known); err != nil {
			return self, err
		}
	}
	return s.whoAmI(ctx, as, hook)
}

// uniqueName tells apart agents of one name; a conversation's stays the same across restarts.
func (a LocalAgent) uniqueName() string {
	suffix := "-" + strconv.Itoa(a.PID)
	if _, chat, ok := strings.Cut(a.ID, ":"); ok && a.ID != a.procID {
		suffix = "-" + slug(chat[max(0, len(chat)-6):])
	}
	prefix := a.Name
	if maxPrefix := 41 - len(suffix); len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
	}
	return prefix + suffix
}

func disambiguateAgents(agents []LocalAgent) []LocalAgent {
	counts := map[string]int{}
	for _, a := range agents {
		counts[a.Name]++
	}
	out := make([]LocalAgent, len(agents))
	for i, a := range agents {
		if counts[a.Name] > 1 && a.PID > 0 {
			a.Alias = cmp.Or(a.Alias, a.Name)
			a.Name = a.uniqueName()
		}
		out[i] = a
	}
	return out
}

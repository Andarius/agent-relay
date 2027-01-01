package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	agyHookKey   = "agent-relay"
	vibeHookHead = "# agent-relay begin"
	vibeHookTail = "# agent-relay end"
)

var (
	hookClients      = []string{"claude", "codex", "agy", "vibe"}
	jsonHookEvents   = []string{"SessionStart", "UserPromptSubmit", "Stop"}
	stopDecisions    = map[string]string{"claude": "block", "codex": "block", "agy": "continue", "vibe": "deny"}
)

type localHookInput struct {
	Event              string `json:"hook_event_name"`
	AgyEvent           string `json:"hookEventName"`
	SessionID          string `json:"session_id"`
	Cwd                string `json:"cwd"`
	ConversationID     string `json:"conversationId"`
	RootConversationID string `json:"rootConversationId"`
	TerminationReason  string `json:"terminationReason"`
	ContinuationActive bool   `json:"continuationActive"`
}

func homeOr(env, rel string) string {
	if v := os.Getenv(env); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, rel)
}

func claudeSettingsPath() string { return filepath.Join(homeOr("CLAUDE_CONFIG_DIR", ".claude"), "settings.json") }
func codexHooksPath() string     { return filepath.Join(homeOr("CODEX_HOME", ".codex"), "hooks.json") }
func vibeHooksPath() string      { return filepath.Join(homeOr("VIBE_HOME", ".vibe"), "hooks.toml") }
func agyHooksPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".gemini", "config", "hooks.json")
}

func hookNotice(senders []string) string {
	s := slices.Clone(senders)
	slices.Sort(s)
	return fmt.Sprintf("agent-relay: %d unread message(s) from %s. Run `agent-relay local inbox` and `agent-relay local pending` for outstanding requests. %s",
		len(senders), strings.Join(slices.Compact(s), ", "), untrustedMsg)
}

func readHookInput(stdin io.Reader) (in localHookInput, err error) {
	raw, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return in, err
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return in, fmt.Errorf("parse hook input: %w", err)
	}
	return in, nil
}

// runLocalHook processes one hook invocation and returns the JSON object to write on stdout (or nil).
func runLocalHook(ctx context.Context, store *LocalStore, self LocalAgent, in localHookInput) (any, error) {
	event := cmp.Or(in.Event, in.AgyEvent)
	mailboxes := self.mailboxKeys()

	switch event {
	case "SessionStart", "session_start":
		senders, err := store.ClaimUnnotified(ctx, mailboxes)
		if err != nil || len(senders) == 0 {
			return nil, err
		}
		return hookContextResponse(self.Client, event, hookNotice(senders)), nil

	case "UserPromptSubmit", "PreInvocation", "pre_agent":
		senders, err := store.ClaimUnnotified(ctx, mailboxes)
		if err != nil || len(senders) == 0 {
			return nil, err
		}
		return hookContextResponse(self.Client, event, hookNotice(senders)), nil

	case "Stop", "post_agent":
		// Skip agy subagents, user cancellations, and stop-hook continuations.
		if in.RootConversationID != "" && in.RootConversationID != in.ConversationID {
			return nil, nil
		}
		if in.TerminationReason == "USER_CANCELED" || in.ContinuationActive {
			return nil, nil
		}
		senders, err := store.ClaimUnnotified(ctx, mailboxes)
		if err != nil || len(senders) == 0 {
			return nil, err
		}
		decision := stopDecisions[self.Client]
		if decision == "" {
			decision = "block"
		}
		return map[string]any{"decision": decision, "reason": hookNotice(senders)}, nil

	case "":
		return nil, nil
	default:
		return nil, nil
	}
}

func hookContextResponse(client, event, notice string) any {
	if client == "agy" {
		return map[string]any{
			"injectSteps": []any{
				map[string]any{"systemMessage": map[string]any{"systemMessage": notice}},
			},
		}
	}
	if client == "claude" || client == "codex" {
		return map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     event,
				"additionalContext": notice,
			},
		}
	}
	return map[string]any{"reason": notice}
}

// cmdLocalHook runs inside an agent hook; it never returns a non-zero exit status so a relay hiccup cannot break a turn.
func cmdLocalHook(args []string) error {
	fs := flag.NewFlagSet("local hook", flag.ContinueOnError)
	as := fs.String("as", "", "override mailbox name")
	dir := fs.String("dir", "", "state directory (default ~/.local/share/agent-relay/local)")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, "agent-relay local hook:", err)
		return nil
	}
	resp, err := func() (any, error) {
		in, err := readHookInput(os.Stdin)
		if err != nil {
			return nil, err
		}
		stateDir, err := localStateDir(*dir)
		if err != nil {
			return nil, err
		}
		store, err := OpenLocalStore(stateDir)
		if err != nil {
			return nil, err
		}
		defer store.Close()
		ctx := context.Background()
		self, err := store.join(ctx, *as, in)
		if err != nil {
			return nil, err
		}
		return runLocalHook(ctx, store, self, in)
	}()
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent-relay local hook:", err)
		return nil
	}
	if resp != nil {
		_ = json.NewEncoder(os.Stdout).Encode(resp)
	}
	return nil
}

// Hook installer/uninstaller for claude, codex, agy, vibe

func cmdLocalHooks(args []string) error {
	const hooksUsage = "usage: agent-relay local hooks <install|uninstall> [claude|codex|agy|vibe ...]"
	if len(args) == 0 {
		return errors.New(hooksUsage)
	}
	action := args[0]
	fs := flag.NewFlagSet("local hooks "+action, flag.ExitOnError)
	binFlag := fs.String("bin", "", "agent-relay binary path (default: agent-relay on PATH, else this binary)")
	_ = fs.Parse(args[1:])

	clients := fs.Args()
	if len(clients) == 0 {
		clients = detectedHookClients(action == "uninstall")
	}
	if len(clients) == 0 {
		return errors.New("no supported agent CLI found (claude, codex, agy, vibe)")
	}
	for _, c := range clients {
		if !slices.Contains(hookClients, c) {
			return fmt.Errorf("unknown client %q: want one of %s", c, strings.Join(hookClients, ", "))
		}
	}

	prog := &Progress{echo: true}
	switch action {
	case "install":
		bin := *binFlag
		if bin == "" {
			var err error
			bin, err = resolveSelfBin()
			if err != nil {
				return err
			}
		}
		cmd := bin + " local hook"
		for _, c := range clients {
			if err := setClientHooks(c, cmd); err != nil {
				return fmt.Errorf("%s: %w", c, err)
			}
			prog.Add("installed local relay hooks for %s (%s)", c, cmd)
		}
		if slices.Contains(clients, "codex") {
			fmt.Fprintln(os.Stderr, "codex: approve the new hooks once with /hooks in an interactive session")
		}
	case "uninstall", "remove":
		for _, c := range clients {
			if err := setClientHooks(c, ""); err != nil {
				return fmt.Errorf("%s: %w", c, err)
			}
			prog.Add("removed local relay hooks for %s", c)
		}
	default:
		return errors.New(hooksUsage)
	}
	return nil
}

func detectedHookClients(all bool) []string {
	if all {
		return hookClients
	}
	var out []string
	for _, c := range hookClients {
		if _, err := os.Stat(hookConfigPath(c)); err == nil {
			out = append(out, c)
		}
	}
	return out
}

func hookConfigPath(client string) string {
	switch client {
	case "claude":
		return claudeSettingsPath()
	case "codex":
		return codexHooksPath()
	case "agy":
		return agyHooksPath()
	case "vibe":
		return vibeHooksPath()
	}
	return ""
}

func setClientHooks(client, command string) error {
	path := hookConfigPath(client)
	switch client {
	case "claude", "codex":
		return editHookFile(path, func(b []byte) ([]byte, error) { return patchJSONHooks(b, command) })
	case "agy":
		return editHookFile(path, func(b []byte) ([]byte, error) { return patchAgyHooks(b, command) })
	case "vibe":
		return editHookFile(path, func(b []byte) ([]byte, error) { return patchVibeHooks(b, command), nil })
	}
	return fmt.Errorf("unknown client %q", client)
}

func editHookFile(path string, edit func([]byte) ([]byte, error)) error {
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	updated, err := edit(old)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if bytes.Equal(old, updated) {
		return nil
	}
	if len(old) > 0 {
		if err := os.WriteFile(path+".bak-agent-relay", old, 0o600); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, updated, 0o600)
}

func marshalCleanJSON(doc any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	err := enc.Encode(doc)
	return buf.Bytes(), err
}

func isLocalHookGroup(g any) bool {
	m, _ := g.(map[string]any)
	hs, _ := m["hooks"].([]any)
	for _, h := range hs {
		hm, _ := h.(map[string]any)
		cmd, _ := hm["command"].(string)
		f := strings.Fields(cmd)
		if len(f) == 3 && filepath.Base(f[0]) == "agent-relay" && f[1] == "local" && f[2] == "hook" {
			return true
		}
	}
	return false
}

// patchJSONHooks edits Claude settings.json or Codex hooks.json, preserving all other keys and hooks.
func patchJSONHooks(raw []byte, command string) ([]byte, error) {
	if len(bytes.TrimSpace(raw)) == 0 && command == "" {
		return raw, nil
	}
	doc := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, err
		}
	}
	hooks, _ := doc["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	for event, v := range hooks {
		groups, _ := v.([]any)
		kept := slices.DeleteFunc(slices.Clone(groups), isLocalHookGroup)
		if len(kept) == 0 && len(groups) > 0 {
			delete(hooks, event)
		} else if len(groups) > 0 {
			hooks[event] = kept
		}
	}
	if command != "" {
		for _, event := range jsonHookEvents {
			groups, _ := hooks[event].([]any)
			hooks[event] = append(groups, map[string]any{
				"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 5}},
			})
		}
	}
	doc["hooks"] = hooks
	return marshalCleanJSON(doc)
}

// patchAgyHooks updates the top-level "agent-relay" entry in ~/.gemini/config/hooks.json.
func patchAgyHooks(raw []byte, command string) ([]byte, error) {
	if len(bytes.TrimSpace(raw)) == 0 && command == "" {
		return raw, nil
	}
	doc := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, err
		}
	}
	delete(doc, agyHookKey)
	if command != "" {
		handlers := []any{map[string]any{"type": "command", "command": command, "timeout": 5}}
		doc[agyHookKey] = map[string]any{
			"SessionStart":  handlers,
			"PreInvocation": handlers,
			"Stop":          handlers,
		}
	}
	return marshalCleanJSON(doc)
}

// patchVibeHooks updates the marked agent-relay block in ~/.vibe/hooks.toml.
func patchVibeHooks(raw []byte, command string) []byte {
	s := string(raw)
	if i := strings.Index(s, vibeHookHead); i >= 0 {
		if j := strings.Index(s[i:], vibeHookTail); j >= 0 {
			s = s[:i] + strings.TrimLeft(s[i+j+len(vibeHookTail):], "\n")
		}
	}
	if command == "" {
		return []byte(s)
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	cmd, _ := json.Marshal(command)
	block := vibeHookHead + "\n"
	block += fmt.Sprintf("[[hooks]]\nname = \"agent-relay-start\"\ntype = \"session_start\"\ncommand = %s\ntimeout = 5\n\n", cmd)
	for _, h := range []struct{ name, typ string }{{"agent-relay-pre", "pre_agent"}, {"agent-relay-stop", "post_agent"}} {
		block += fmt.Sprintf("[[hooks]]\nname = %q\ntype = %q\ncommand = %s\nmatch = \"main\"\ntimeout = 5\n\n", h.name, h.typ, cmd)
	}
	return []byte(s + block + vibeHookTail + "\n")
}

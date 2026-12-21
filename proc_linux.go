//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// LocalAgent is a discovered interactive agent process on this machine.
type LocalAgent struct {
	ID     string `json:"id,omitempty"`
	Name   string `json:"name"`
	Alias  string `json:"alias,omitempty"`
	Client string `json:"client,omitempty"`
	PID    int    `json:"pid,omitempty"`
	Cwd    string `json:"cwd,omitempty"`
	Status string `json:"status,omitempty"`
}

var localAgentComms = map[string]string{
	"claude":  "claude",
	"codex":   "codex",
	"agy":     "agy",
	"vibe-rs": "vibe",
}

type procStat struct {
	comm  string
	ppid  int
	start string
}

type claudeSessionMeta struct {
	PID       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	ProcStart string `json:"procStart"`
	Cwd       string `json:"cwd"`
}

func readProcStat(proc string, pid int) (procStat, error) {
	b, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(pid), "stat"))
	if err != nil {
		return procStat{}, err
	}
	open, end := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
	if open < 0 || end < open {
		return procStat{}, errors.New("malformed stat")
	}
	f := strings.Fields(string(b[end+1:]))
	if len(f) < 20 {
		return procStat{}, errors.New("short stat")
	}
	ppid, err := strconv.Atoi(f[1])
	if err != nil {
		return procStat{}, err
	}
	return procStat{comm: string(b[open+1 : end]), ppid: ppid, start: f[19]}, nil
}

func readProcCmdline(proc string, pid int) []string {
	b, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(pid), "cmdline"))
	if err != nil || len(b) == 0 {
		return nil
	}
	return strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
}

func readProcEnv(proc string, pid int) map[string]string {
	env := map[string]string{}
	b, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(pid), "environ"))
	if err != nil {
		return env
	}
	for _, kv := range strings.Split(string(b), "\x00") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

// isHelperProc skips sandbox wrappers and background bridges that share an agent comm name.
func isHelperProc(client string, cmdline []string) bool {
	if len(cmdline) == 0 {
		return false
	}
	if strings.Contains(filepath.Base(cmdline[0]), "sandbox") {
		return true
	}
	if client == "claude" && len(cmdline) > 1 && cmdline[1] == "remote-control" {
		return true
	}
	return false
}

func readClaudeSessionMeta(sessionsDir string, pid int, procStart string) (claudeSessionMeta, bool) {
	if sessionsDir == "" {
		return claudeSessionMeta{}, false
	}
	b, err := os.ReadFile(filepath.Join(sessionsDir, strconv.Itoa(pid)+".json"))
	if err != nil {
		return claudeSessionMeta{}, false
	}
	var m claudeSessionMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return claudeSessionMeta{}, false
	}
	if m.PID != 0 && m.PID != pid {
		return claudeSessionMeta{}, false
	}
	if m.ProcStart != "" && procStart != "" && m.ProcStart != procStart {
		return claudeSessionMeta{}, false
	}
	return m, true
}

func claudeSessionsDir(env map[string]string) string {
	if d := env["CLAUDE_CONFIG_DIR"]; d != "" {
		return filepath.Join(d, "sessions")
	}
	return filepath.Join(homeOr("CLAUDE_CONFIG_DIR", ".claude"), "sessions")
}

func inspectAgentProc(proc, sessionsDir string, pid int) (LocalAgent, procStat, bool) {
	st, err := readProcStat(proc, pid)
	if err != nil {
		return LocalAgent{}, procStat{}, false
	}
	client, ok := localAgentComms[st.comm]
	if !ok {
		return LocalAgent{}, st, false
	}
	if isHelperProc(client, readProcCmdline(proc, pid)) {
		return LocalAgent{}, st, false
	}
	env := readProcEnv(proc, pid)
	cwd, _ := os.Readlink(filepath.Join(proc, strconv.Itoa(pid), "cwd"))
	alias := localAgentName("", client, cwd)
	stableID := fmtProcID(client, pid, st.start)
	explicit := env["AGENT_RELAY_NAME"]
	status := ""

	if client == "claude" {
		dir := sessionsDir
		if dir == "" {
			dir = claudeSessionsDir(env)
		}
		if meta, ok := readClaudeSessionMeta(dir, pid, st.start); ok {
			if meta.SessionID != "" {
				stableID = "claude:" + meta.SessionID
			}
			if explicit == "" && meta.Name != "" {
				explicit = meta.Name
			}
			if cwd == "" && meta.Cwd != "" {
				cwd = meta.Cwd
			}
			status = meta.Status
		}
	}

	name := localAgentName(explicit, client, cwd)
	if alias == name {
		alias = ""
	}
	return LocalAgent{
		ID:     stableID,
		Name:   name,
		Alias:  alias,
		Client: client,
		PID:    pid,
		Cwd:    cwd,
		Status: status,
	}, st, true
}

func fmtProcID(client string, pid int, start string) string {
	return client + ":" + strconv.Itoa(pid) + ":" + start
}

func detectSelfAgent() (LocalAgent, bool) {
	return detectAgentInProc("/proc", "", os.Getpid())
}

func detectAgentInProc(proc, sessionsDir string, pid int) (LocalAgent, bool) {
	cur := pid
	for cur > 1 {
		a, st, ok := inspectAgentProc(proc, sessionsDir, cur)
		if ok {
			// Disambiguate if another live process shares this display name.
			uid := -1
			if proc == "/proc" {
				uid = os.Getuid()
			}
			for _, live := range scanAgentsInProc(proc, sessionsDir, uid) {
				if live.PID == a.PID {
					return live, true
				}
			}
			return a, true
		}
		if st.ppid <= 1 || st.ppid == cur {
			break
		}
		cur = st.ppid
	}
	return LocalAgent{}, false
}

func scanRunningAgents() []LocalAgent {
	return scanAgentsInProc("/proc", "", os.Getuid())
}

func scanAgentsInProc(proc, sessionsDir string, uid int) []LocalAgent {
	entries, err := os.ReadDir(proc)
	if err != nil {
		return nil
	}
	found := map[int]LocalAgent{}
	ppids := map[int]int{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 {
			continue
		}
		if uid >= 0 {
			info, err := os.Stat(filepath.Join(proc, e.Name()))
			if err != nil {
				continue
			}
			if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
				continue
			}
		}
		a, st, ok := inspectAgentProc(proc, sessionsDir, pid)
		if !ok {
			continue
		}
		found[pid] = a
		ppids[pid] = st.ppid
	}
	// Drop processes whose ancestor is already a discovered agent (e.g. nested helper).
	var agents []LocalAgent
	for pid, a := range found {
		nested := false
		for p := ppids[pid]; p > 1; {
			if _, ok := found[p]; ok {
				nested = true
				break
			}
			st, err := readProcStat(proc, p)
			if err != nil || st.ppid == p {
				break
			}
			p = st.ppid
		}
		if !nested {
			agents = append(agents, a)
		}
	}
	sort.Slice(agents, func(i, j int) bool { return agents[i].PID < agents[j].PID })
	return disambiguateAgents(agents)
}

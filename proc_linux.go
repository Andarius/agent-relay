//go:build linux

package main

import (
	"bytes"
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
	Name   string `json:"name"`
	Client string `json:"client,omitempty"`
	PID    int    `json:"pid,omitempty"`
	Cwd    string `json:"cwd,omitempty"`
}

var localAgentComms = map[string]string{
	"claude":  "claude",
	"codex":   "codex",
	"agy":     "agy",
	"vibe-rs": "vibe",
}

type procStat struct {
	comm string
	ppid int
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
	if len(f) < 2 {
		return procStat{}, errors.New("short stat")
	}
	ppid, err := strconv.Atoi(f[1])
	if err != nil {
		return procStat{}, err
	}
	return procStat{comm: string(b[open+1 : end]), ppid: ppid}, nil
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

func inspectAgentProc(proc string, pid int) (LocalAgent, procStat, bool) {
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
	return LocalAgent{
		Name:   localAgentName(env["AGENT_RELAY_NAME"], client, cwd),
		Client: client,
		PID:    pid,
		Cwd:    cwd,
	}, st, true
}

func detectSelfAgent() (LocalAgent, bool) {
	return detectAgentInProc("/proc", os.Getpid())
}

func detectAgentInProc(proc string, pid int) (LocalAgent, bool) {
	cur := pid
	for cur > 1 {
		a, st, ok := inspectAgentProc(proc, cur)
		if ok {
			// Disambiguate if another live process shares this base name.
			for _, live := range scanAgentsInProc(proc, os.Getuid()) {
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
	return scanAgentsInProc("/proc", os.Getuid())
}

func scanAgentsInProc(proc string, uid int) []LocalAgent {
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
		a, st, ok := inspectAgentProc(proc, pid)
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

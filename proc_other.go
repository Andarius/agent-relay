//go:build !linux

package main

// LocalAgent is a discovered interactive agent process on this machine.
type LocalAgent struct {
	Name   string `json:"name"`
	Client string `json:"client,omitempty"`
	PID    int    `json:"pid,omitempty"`
	Cwd    string `json:"cwd,omitempty"`
}

func detectSelfAgent() (LocalAgent, bool) { return LocalAgent{}, false }
func scanRunningAgents() []LocalAgent     { return nil }

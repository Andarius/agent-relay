//go:build !linux

package main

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

func detectSelfAgent() (LocalAgent, bool) { return LocalAgent{}, false }
func scanRunningAgents() []LocalAgent     { return nil }

//go:build !linux

package main

func detectSelfAgent() (LocalAgent, bool) { return LocalAgent{}, false }
func scanRunningAgents() []LocalAgent     { return nil }

//go:build windows

package main

func pidAlive(pid int) bool {
	return pid > 0
}

//go:build !unix

package main

import "os"

func terminateDaemonPID(pid int) error {
	if pid <= 0 {
		return nil
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return nil
	}
	return p.Kill()
}

func daemonPIDAlive(int) bool { return false }

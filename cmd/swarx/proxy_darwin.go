//go:build darwin

package main

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"time"
)

func inheritSystemProxy() {
	if hasExplicitProxy(os.Environ()) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	scutil := "/usr/sbin/scutil"
	if _, err := os.Stat(scutil); err != nil {
		scutil = "scutil"
	}
	out, err := exec.CommandContext(ctx, scutil, "--proxy").Output()
	if err != nil {
		return
	}
	for k, v := range parseScutilProxy(string(out), os.Getenv("NO_PROXY")) {
		if strings.TrimSpace(os.Getenv(k)) == "" {
			_ = os.Setenv(k, v)
		}
	}
}

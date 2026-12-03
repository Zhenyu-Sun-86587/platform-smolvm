package main

import (
	"context"
	"os/exec"
	"runtime"
	"time"
)

func openLoginBrowser(ctx context.Context, target string) bool {
	launcher := "xdg-open"
	if runtime.GOOS == "darwin" {
		launcher = "/usr/bin/open"
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// The URL is also printed for terminals without a default browser.
	return exec.CommandContext(ctx, launcher, target).Run() == nil
}

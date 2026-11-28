package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"sandbox-platform/internal/agents"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := agents.GuestCommand(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

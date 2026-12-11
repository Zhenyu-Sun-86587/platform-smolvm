//go:build !linux || !cgo

package main

import "github.com/spf13/cobra"

// Server administration commands require the Linux server build with SQLite support.
func registerLocalCommands(_ *cobra.Command) {}

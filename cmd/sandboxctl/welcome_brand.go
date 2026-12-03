package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const (
	welcomeFrames = 5
	welcomeTick   = 120 * time.Millisecond
)

func (c *client) brandDirectory() string {
	if dir := os.Getenv("SANDBOXCTL_BRAND_DIR"); dir != "" {
		return dir
	}
	dir, err := c.localDirectory()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "brand")
}

func wordmark(directory string, width int) []string {
	fallback := strings.Split(deepforkLogo, "\n")
	if directory == "" {
		return fallback
	}
	path := filepath.Join(directory, "terminal.txt")
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return fallback
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) > 4096 {
		return fallback
	}
	rows := strings.Split(strings.Trim(string(raw), "\r\n"), "\n")
	if len(rows) > 8 || !strings.Contains(string(raw), "#") {
		return fallback
	}
	for i, row := range rows {
		row = strings.TrimRight(row, "\r ")
		if len(row) >= width || len(row) > 80 || strings.ContainsFunc(row, func(r rune) bool { return r != '#' && r != ' ' }) {
			return fallback
		}
		rows[i] = strings.ReplaceAll(row, "#", "█")
	}
	return rows
}

func reducedMotion(ctx context.Context) bool {
	switch strings.ToLower(os.Getenv("SANDBOXCTL_REDUCE_MOTION")) {
	case "1", "true", "yes":
		return true
	}
	if runtime.GOOS != "darwin" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	value, err := exec.CommandContext(ctx, "/usr/bin/defaults", "read", "com.apple.universalaccess", "reduceMotion").Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(value)) == "1"
}

const deepforkLogo = `     ⣀⣤⣶⣶⣤⣀
 ⢀⣤⣶⣶⣤⣉⠛⠿⣿⣿⣿⣶⣤⡀
 ⣦⣉⠛⠿⣿⣿⣿⣶⣤⣉⠛⠛⣉⣴
 ⣿⣿⣿⣶⣤⣉⠛⠛⣉⣤⣶⣿⣿⣿
 ⣿⣿⣿⣿⣿⣿⡇⢸⣿⣿⣿⣿⣿⣿
 ⢿⣿⣿⣿⣿⣿⡇⢸⣿⣿⣿⣿⣿⡿
  ⠉⠛⠿⣿⣿⡇⢸⣿⣿⠿⠛⠉
      ⠉⠃⠘⠉
    Deepfork`

func (c *client) showWelcome(ctx context.Context, input, output *os.File, skip bool) error {
	width, _, _ := term.GetSize(int(output.Fd()))
	rows := wordmark(c.brandDirectory(), width)
	return renderBrand(ctx, rows, input, output, skip)
}

func (c *client) loginBanner(cmd *cobra.Command) {
	if !c.jsonOutput {
		_ = renderBrand(cmd.Context(), strings.Split(deepforkLogo, "\n"), nil, cmd.ErrOrStderr(), false)
	}
}

func renderBrand(ctx context.Context, rows []string, input *os.File, out io.Writer, skip bool) error {
	fmt.Fprintln(out)
	static := func() error {
		_, err := fmt.Fprintln(out, strings.Join(rows, "\n"))
		return err
	}
	output, ok := out.(*os.File)
	_, noColor := os.LookupEnv("NO_COLOR")
	if skip || noColor || os.Getenv("TERM") == "dumb" || !ok || !term.IsTerminal(int(output.Fd())) {
		return static()
	}
	width, height, err := term.GetSize(int(output.Fd()))
	const hint = "Press any key to skip"
	if err != nil || height <= len(rows)+1 || input != nil && width <= len(hint) || reducedMotion(ctx) {
		return static()
	}
	for _, row := range rows {
		if width <= utf8.RuneCountInString(row) {
			return static()
		}
	}
	var poll []unix.PollFd
	if input != nil {
		fd := int(input.Fd())
		old, err := term.MakeRaw(fd)
		if err != nil {
			return static()
		}
		defer term.Restore(fd, old)
		poll = []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	}
	lines := len(rows)
	if input != nil {
		lines++
	}
	for frame := 1; frame <= welcomeFrames; frame++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var screen strings.Builder
		if frame > 1 {
			fmt.Fprintf(&screen, "\x1b[%dA", lines)
		}
		for i, row := range rows {
			screen.WriteByte('\r')
			if i < (frame*len(rows)+welcomeFrames-1)/welcomeFrames {
				screen.WriteString(row)
			}
			screen.WriteString("\x1b[K\r\n")
		}
		if input != nil {
			if frame < welcomeFrames {
				screen.WriteString(hint + "\x1b[K\r\n")
			} else {
				screen.WriteString("\r\x1b[K")
			}
		}
		if _, err := io.WriteString(out, screen.String()); err != nil {
			return err
		}
		if frame == welcomeFrames {
			break
		}
		n, err := unix.Poll(poll, int(welcomeTick/time.Millisecond))
		if err != nil && !errors.Is(err, unix.EINTR) {
			return err
		}
		if n > 0 {
			if poll[0].Revents&unix.POLLIN != 0 {
				var key [1]byte
				if _, err := input.Read(key[:]); err == nil && key[0] == 3 {
					return exitStatus(130)
				}
			}
			frame = welcomeFrames - 1
		}
	}
	return nil
}

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

const darwinPasteboardPNG = `
ObjC.import('AppKit')
function run() {
  const board = $.NSPasteboard.generalPasteboard
  let data = board.dataForType('public.png')
  if (!data || data.isNil()) {
    const image = board.dataForType('public.tiff')
    if (!image || image.isNil()) return ''
    const bitmap = $.NSBitmapImageRep.imageRepWithData(image)
    if (!bitmap || bitmap.isNil()) return ''
    data = bitmap.representationUsingTypeProperties(4, $({}))
  }
  if (!data || data.isNil() || Number(data.length) > 16 * 1024 * 1024) return ''
  return ObjC.unwrap(data.base64EncodedStringWithOptions(0))
}
`

func currentClipboardCommand() (string, []string) {
	switch runtime.GOOS {
	case "darwin":
		return "/usr/bin/osascript", []string{"-l", "JavaScript", "-e", darwinPasteboardPNG}
	case "linux":
		if os.Getenv("WAYLAND_DISPLAY") != "" {
			return "/usr/bin/wl-paste", []string{"--type", "image/png"}
		}
		if os.Getenv("DISPLAY") != "" {
			return "/usr/bin/xclip", []string{"-selection", "clipboard", "-o", "-t", "image/png"}
		}
	}
	return "", nil
}

func canReadCurrentClipboard() bool {
	binary, _ := currentClipboardCommand()
	_, err := exec.LookPath(binary)
	return err == nil
}

func readCurrentClipboard(ctx context.Context) ([]byte, error) {
	binary, args := currentClipboardCommand()
	if binary == "" {
		return nil, errors.New("current clipboard image is unavailable")
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	limit := int64(bridgeMaximumPNG)
	if runtime.GOOS == "darwin" {
		limit = int64(base64.StdEncoding.EncodedLen(bridgeMaximumPNG) + 2)
	}
	data, err := io.ReadAll(io.LimitReader(pipe, limit+1))
	if len(data) > int(limit) {
		_ = cmd.Process.Kill()
	}
	if waitErr := cmd.Wait(); waitErr != nil {
		return nil, waitErr
	}
	if err != nil {
		return nil, err
	}
	if runtime.GOOS == "darwin" {
		data, err = base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
		if err != nil {
			return nil, err
		}
	}
	if len(data) > bridgeMaximumPNG || !validBridgePNG(data) {
		return nil, errors.New("current clipboard has no valid PNG")
	}
	return data, nil
}

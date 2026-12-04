package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"
)

const desktopTextLimit = 16 << 10

type desktopInputIdentity struct {
	BindingGeneration int64 `json:"binding_generation"`
	ExecutionEpoch    int64 `json:"execution_epoch"`
	DisplayGeneration int64 `json:"display_generation"`
}

func (c *client) addDesktopInputCommands(group *cobra.Command) {
	var output, format string
	screenshot := sub("screenshot MACHINE", "Capture the authorized desktop", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		switch format {
		case "png", "jpeg", "webp":
		default:
			return errors.New("--format must be png, jpeg, or webp")
		}
		base, err := c.machinePath(cmd.Context(), args[0], "/computer/screenshot")
		if err != nil {
			return err
		}
		var image struct {
			Data   []byte `json:"data,omitempty"`
			Format string `json:"format"`
			Width  int    `json:"width"`
			Height int    `json:"height"`
			Path   string `json:"path,omitempty"`
		}
		if err := c.postDesktop(cmd, base, nil, map[string]string{"format": format}, &image); err != nil {
			return err
		}
		if len(image.Data) == 0 || image.Format != format || image.Width < 1 || image.Height < 1 {
			return errors.New("platform returned an invalid desktop screenshot")
		}
		if output != "-" {
			if err := writePrivate(output, image.Data); err != nil {
				return err
			}
			image.Data, image.Path = nil, output
			if !c.jsonOutput {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "Saved %dx%d screenshot to %q\n", image.Width, image.Height, output)
				return err
			}
		}
		if c.jsonOutput {
			return c.print(cmd, image)
		}
		_, err = cmd.OutOrStdout().Write(image.Data)
		return err
	})
	screenshot.Flags().StringVarP(&output, "output", "o", "-", "Local image file or - for stdout")
	screenshot.Flags().StringVar(&format, "format", "png", "Image format: png, jpeg, or webp")

	var button string
	var count int
	click := sub("click MACHINE X Y", "Click a desktop coordinate in screen pixels", cobra.ExactArgs(3), func(cmd *cobra.Command, args []string) error {
		x, xErr := strconv.Atoi(args[1])
		y, yErr := strconv.Atoi(args[2])
		if xErr != nil || yErr != nil || x < 0 || y < 0 {
			return errors.New("X and Y must be nonnegative integers")
		}
		if button != "left" && button != "middle" && button != "right" {
			return errors.New("--button must be left, middle, or right")
		}
		if count < 1 || count > 3 {
			return errors.New("--count must be between 1 and 3")
		}
		return c.desktopInput(cmd, args[0], "click", map[string]any{"x": x, "y": y, "button": button, "count": count})
	})
	click.Flags().StringVar(&button, "button", "left", "Mouse button: left, middle, or right")
	click.Flags().IntVar(&count, "count", 1, "Number of clicks")

	typing := sub("type MACHINE TEXT", "Type UTF-8 text, or read it from stdin with -", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		value := args[1]
		if value == "-" {
			raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), desktopTextLimit+1))
			if err != nil {
				return err
			}
			value = string(raw)
		}
		if value == "" || len(value) > desktopTextLimit || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
			return errors.New("text must be nonempty UTF-8, at most 16 KiB, without NUL bytes")
		}
		return c.desktopInput(cmd, args[0], "type", map[string]any{"text": value})
	})
	release := sub("release MACHINE", "Release the desktop's held display size", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.desktopInput(cmd, args[0], "release", map[string]any{})
	})
	group.AddCommand(screenshot, click, typing, release)
}

func (c *client) desktopInput(cmd *cobra.Command, ref, kind string, action map[string]any) error {
	base, err := c.machinePath(cmd.Context(), ref, "/computer")
	if err != nil {
		return err
	}
	var request struct {
		desktopInputIdentity
		ID     string         `json:"action_id"`
		Action map[string]any `json:"action"`
	}
	if err := c.get(cmd.Context(), base+"/display", &request.desktopInputIdentity); err != nil {
		return err
	}
	if request.BindingGeneration < 1 || request.ExecutionEpoch < 1 || request.DisplayGeneration < 1 {
		return errors.New("platform returned an invalid desktop display identity")
	}
	headers, err := c.intent(cmd.Context(), 0)
	if err != nil {
		return err
	}
	request.ID, request.Action = headers.Get("Idempotency-Key"), action
	action["type"] = kind
	var raw json.RawMessage
	if err := c.postDesktop(cmd, base+"/actions", headers, request, &raw); err != nil {
		return fmt.Errorf("desktop action %s: %w", request.ID, err)
	}
	var result struct {
		ID    string         `json:"action_id"`
		State string         `json:"status"`
		Error apiErrorDetail `json:"error"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.ID != request.ID {
		return fmt.Errorf("desktop action %s returned an invalid receipt", request.ID)
	}
	if result.Error.Code != "" {
		result.Error.Message = fmt.Sprintf("%s (desktop action %s)", result.Error.Message, result.ID)
		return &apiError{Detail: result.Error}
	}
	if result.State != "completed" {
		return fmt.Errorf("desktop action %s ended in %s", result.ID, result.State)
	}
	if c.jsonOutput {
		return c.print(cmd, raw)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Desktop %s completed (%s)\n", kind, result.ID)
	return err
}

func (c *client) postDesktop(cmd *cobra.Command, path string, headers http.Header, request, result any) error {
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "application/json")
	resp, err := c.request(cmd.Context(), http.MethodPost, path, bytes.NewReader(body), headers)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(result)
}

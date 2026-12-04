package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
)

type fileV2Capabilities struct {
	Version           int    `json:"version"`
	Home              string `json:"home"`
	HomeBytes         string `json:"home_bytes"`
	MaxUploadBytes    int64  `json:"max_upload_bytes"`
	MaxArchiveEntries int    `json:"max_archive_entries"`
}

type fileV2Entry struct {
	Type string `json:"type"`
}

type fileV2Transfer struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Bytes   *int64 `json:"bytes"`
	SHA256  string `json:"sha256"`
}

func filesV2Base(id string) string { return res("machines", id) + "/files/v2" }

func fileV2Path(fields map[string]string, key, value string) {
	if utf8.ValidString(value) {
		fields[key] = value
	} else {
		fields[key+"_bytes"] = base64.StdEncoding.EncodeToString([]byte(value))
	}
}

func fileV2Query(base, route, target string, options map[string]string) string {
	query := make(url.Values, len(options)+1)
	fields := make(map[string]string, len(options)+1)
	fileV2Path(fields, "path", target)
	for key, value := range options {
		fields[key] = value
	}
	for key, value := range fields {
		query.Set(key, value)
	}
	return base + "/" + route + "?" + query.Encode()
}

func (caps fileV2Capabilities) target(value string) (string, error) {
	if strings.ContainsRune(value, 0) {
		return "", errors.New("file path contains a NUL byte")
	}
	if strings.HasPrefix(value, "/") {
		return path.Clean(value), nil
	}
	home := caps.Home
	if caps.HomeBytes != "" {
		decoded, err := base64.StdEncoding.DecodeString(caps.HomeBytes)
		if err != nil {
			return "", fmt.Errorf("invalid Guest home path: %w", err)
		}
		home = string(decoded)
	}
	if !path.IsAbs(home) {
		return "", errors.New("Guest did not report an absolute home directory")
	}
	if value == "~" {
		return home, nil
	}
	return path.Join(home, strings.TrimPrefix(value, "~/")), nil
}

func (c *client) filesV2Machine(ctx context.Context, ref string) (machine, fileV2Capabilities, error) {
	var m machine
	var err error
	if c.http != nil {
		if _, guest := c.http.Transport.(*guestRelayTransport); guest {
			m.ID, err = c.machineID(ctx, ref)
		}
	}
	if m.ID == "" && err == nil {
		m, err = c.machine(ctx, ref)
	}
	if err != nil {
		return m, fileV2Capabilities{}, err
	}
	var caps fileV2Capabilities
	if err = c.get(ctx, filesV2Base(m.ID)+"/capabilities", &caps); err != nil {
		return m, caps, err
	}
	if caps.Version < 2 {
		err = errors.New("CAPABILITY_UNSUPPORTED: this Guest supports file protocol v1; use files list, get or put")
	}
	return m, caps, err
}

func (c *client) addFilesV2(group *cobra.Command) {
	group.AddCommand(sub("probe MACHINE", "Read the negotiated Guest file protocol and limits", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		id, err := c.machineID(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		return c.show(cmd, filesV2Base(id)+"/capabilities")
	}))

	for _, operation := range []string{"list", "stat", "exists", "realpath", "read"} {
		var cursor, output string
		var limit int
		var offset, length int64
		var noFollow bool
		name := operation
		if operation == "list" {
			name = "ls"
		}
		command := sub(name+" MACHINE PATH", "Guest filesystem "+operation, cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			m, caps, err := c.filesV2Machine(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			target, err := caps.target(args[1])
			if err != nil {
				return err
			}
			options := map[string]string{}
			switch operation {
			case "list":
				if limit < 1 || limit > 200 {
					return errors.New("--limit must be between 1 and 200")
				}
				options["cursor"], options["limit"] = cursor, strconv.Itoa(limit)
			case "stat", "exists":
				options["follow"] = strconv.FormatBool(!noFollow)
			case "read":
				if offset < 0 || length < 0 {
					return errors.New("read offset and length must be nonnegative")
				}
				options["offset"] = strconv.FormatInt(offset, 10)
				if cmd.Flags().Changed("length") {
					options["length"] = strconv.FormatInt(length, 10)
				}
				return c.fileV2Read(cmd, fileV2Query(filesV2Base(m.ID), operation, target, options), output, false)
			}
			return c.show(cmd, fileV2Query(filesV2Base(m.ID), operation, target, options))
		})
		switch operation {
		case "list":
			command.Flags().StringVar(&cursor, "cursor", "", "Continuation cursor")
			command.Flags().IntVar(&limit, "limit", 100, "Entries per page")
		case "stat", "exists":
			command.Flags().BoolVar(&noFollow, "no-follow", false, "Inspect the symlink itself")
		case "read":
			command.Flags().Int64Var(&offset, "offset", 0, "First byte to read")
			command.Flags().Int64Var(&length, "length", 0, "Maximum number of bytes to read")
			command.Flags().StringVarP(&output, "output", "o", "-", "Local output file or - for stdout")
		}
		group.AddCommand(command)
	}

	for _, operation := range []string{"mkdir", "remove", "rename"} {
		var overwrite string
		var recursive bool
		name, usage, count := operation, " MACHINE PATH", 2
		switch operation {
		case "remove":
			name = "rm"
		case "rename":
			name, usage, count = "mv", " MACHINE PATH DESTINATION", 3
		}
		command := sub(name+usage, "Guest filesystem "+operation, cobra.ExactArgs(count), func(cmd *cobra.Command, args []string) error {
			m, caps, err := c.filesV2Machine(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			source, err := caps.target(args[1])
			if err != nil {
				return err
			}
			destination := ""
			if count == 3 {
				if err = fileV2CheckOverwrite(overwrite); err != nil {
					return err
				}
				destination, err = caps.target(args[2])
				if err != nil {
					return err
				}
			}
			return c.fileV2Operate(cmd, m, operation, source, destination, overwrite, recursive)
		})
		if operation == "rename" {
			command.Flags().StringVar(&overwrite, "overwrite", "reject", "Destination conflict policy: reject or replace")
		} else {
			overwrite = "reject"
			command.Flags().BoolVarP(&recursive, "recursive", "r", false, "Include parent directories or directory contents")
		}
		group.AddCommand(command)
	}

	group.AddCommand(c.fileV2CopyCommand())

	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		name := "status"
		if method == http.MethodDelete {
			name = "cancel"
		}
		group.AddCommand(sub(name+" MACHINE TRANSFER_ID", name+" a Guest file transfer", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			id, err := c.machineID(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			target := filesV2Base(id) + "/" + res("transfers", args[1])
			if method == http.MethodGet {
				return c.show(cmd, target)
			}
			headers, err := c.intent(cmd.Context(), 0)
			if err != nil {
				return err
			}
			response, err := c.request(cmd.Context(), http.MethodDelete, target, nil, headers)
			if err != nil {
				return err
			}
			defer response.Body.Close()
			var receipt json.RawMessage
			if err = json.NewDecoder(response.Body).Decode(&receipt); err != nil {
				return err
			}
			return c.print(cmd, receipt)
		}))
	}
}

func (c *client) fileV2CopyCommand() *cobra.Command {
	var recursive, follow bool
	var overwrite string
	cmd := sub("cp SOURCE DESTINATION", "Copy files to or from an authorized machine (MACHINE:PATH)", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		if err := fileV2CheckOverwrite(overwrite); err != nil {
			return err
		}
		err := c.fileV2Copy(cmd, args[0], args[1], overwrite, recursive, follow)
		var missing machineNameNotFound
		if errors.As(err, &missing) {
			if _, guest := c.http.Transport.(*guestRelayTransport); guest {
				return &apiError{Status: http.StatusForbidden, Detail: apiErrorDetail{Code: "FORBIDDEN",
					Message: fmt.Sprintf("machine name %q is unavailable to this Guest; use the ID of an authorized machine", string(missing))}}
			}
		}
		return err
	})
	cmd.Flags().BoolVarP(&recursive, "recursive", "r", false, "Copy directories, preserving their names inside destination directories")
	cmd.Flags().BoolVar(&follow, "follow-target", false, "Follow an existing Guest destination symlink for file upload")
	cmd.Flags().StringVar(&overwrite, "overwrite", "reject", "Destination conflict policy: reject or replace")
	return cmd
}

func fileV2CheckOverwrite(value string) error {
	if value != "reject" && value != "replace" {
		return errors.New("--overwrite must be reject or replace")
	}
	return nil
}

func (c *client) fileV2Operate(cmd *cobra.Command, m machine, operation, source, destination, overwrite string, recursive bool) error {
	fields := map[string]string{}
	fileV2Path(fields, "path", source)
	if destination != "" {
		fileV2Path(fields, "destination", destination)
	}
	body := map[string]any{"operation": operation, "recursive": recursive}
	if destination != "" {
		body["overwrite"] = overwrite
	}
	for key, value := range fields {
		body[key] = value
	}
	content, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return c.fileV2Mutate(cmd, m, http.MethodPost, filesV2Base(m.ID)+"/operations", bytes.NewReader(content), http.Header{"Content-Type": {"application/json"}})
}

func (c *client) fileV2Mutate(cmd *cobra.Command, m machine, method, target string, body io.Reader, headers http.Header) error {
	intent, err := c.intent(cmd.Context(), m.Revision)
	if err != nil {
		return err
	}
	for key, values := range headers {
		intent[key] = values
	}
	transferID := intent.Get("Idempotency-Key")
	if !c.jsonOutput {
		fmt.Fprintf(cmd.ErrOrStderr(), "File transfer %s\n", transferID)
	}
	resp, err := c.request(cmd.Context(), method, target, body, intent)
	if err != nil {
		var platform *apiError
		if errors.As(err, &platform) && platform.Detail.Code != "OUTCOME_UNKNOWN" && platform.Detail.Effect != "unknown" &&
			(platform.Detail.Code != "" || platform.Status < http.StatusInternalServerError) {
			return err
		}
		if cmd.Context().Err() != nil {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(cmd.Context()), 4*time.Second)
			defer cancel()
			endpoint := filesV2Base(m.ID) + "/" + res("transfers", transferID)
			if reply, cancelErr := c.request(ctx, http.MethodDelete, endpoint, nil, intent); cancelErr == nil {
				defer reply.Body.Close()
				return c.fileV2Report(cmd, reply.Body, transferID, headers)
			}
		}
		return fmt.Errorf("file transfer %s outcome requires reconciliation with files status %s %s: %w", transferID, m.ID, transferID, err)
	}
	defer resp.Body.Close()
	return c.fileV2Report(cmd, resp.Body, transferID, headers)
}

func (c *client) fileV2Report(cmd *cobra.Command, body io.Reader, transferID string, headers http.Header) error {
	var raw json.RawMessage
	if err := json.NewDecoder(body).Decode(&raw); err != nil {
		return fmt.Errorf("read file transfer %s receipt: %w", transferID, err)
	}
	var transfer fileV2Transfer
	if err := json.Unmarshal(raw, &transfer); err != nil {
		return err
	}
	if transfer.ID != transferID {
		return fmt.Errorf("file transfer %s returned an unmatched receipt", transferID)
	}
	if transfer.State == "completed" && headers.Get("X-Content-SHA256") != "" {
		size, err := strconv.ParseInt(headers.Get("X-File-Size"), 10, 64)
		if err != nil || transfer.Bytes == nil || *transfer.Bytes != size || transfer.SHA256 != headers.Get("X-Content-SHA256") {
			return fmt.Errorf("file transfer %s returned a receipt that does not match the uploaded bytes", transferID)
		}
	}
	if err := c.print(cmd, raw); err != nil {
		return err
	}
	if transfer.State != "completed" {
		return fmt.Errorf("file transfer %s ended in %s (%s): %s", transfer.ID, transfer.State, transfer.Code, transfer.Message)
	}
	return nil
}

func splitFileRemote(value string) (id, target string, remote bool) {
	id, target, ok := strings.Cut(value, ":")
	return id, target, ok && id != "" && !strings.ContainsAny(id, "/\\")
}

func (c *client) fileV2Copy(cmd *cobra.Command, source, destination, overwrite string, recursive, follow bool) error {
	sourceID, sourcePath, fromRemote := splitFileRemote(source)
	destinationID, destinationPath, toRemote := splitFileRemote(destination)
	if follow && (fromRemote || !toRemote) {
		return errors.New("--follow-target applies to local regular file uploads")
	}
	switch {
	case fromRemote && toRemote:
		m, caps, err := c.filesV2Machine(cmd.Context(), sourceID)
		if err != nil {
			return err
		}
		to, err := c.machineID(cmd.Context(), destinationID)
		if err != nil {
			return err
		}
		if m.ID != to {
			return errors.New("copy requires source and destination on the same Guest; use local download and upload for separate machines")
		}
		from, err := caps.target(sourcePath)
		if err != nil {
			return err
		}
		target, err := c.fileV2CopyTarget(cmd.Context(), m.ID, caps, destinationPath, path.Base(from))
		if err != nil {
			return err
		}
		return c.fileV2Operate(cmd, m, "copy", from, target, overwrite, recursive)
	case toRemote:
		m, caps, err := c.filesV2Machine(cmd.Context(), destinationID)
		if err != nil {
			return err
		}
		return c.fileV2Upload(cmd, m, caps, source, destinationPath, overwrite, recursive, follow)
	case fromRemote:
		m, caps, err := c.filesV2Machine(cmd.Context(), sourceID)
		if err != nil {
			return err
		}
		from, err := caps.target(sourcePath)
		if err != nil {
			return err
		}
		return c.fileV2Download(cmd, m.ID, from, destination, overwrite, recursive)
	default:
		return errors.New("provide at least one Guest endpoint as MACHINE:PATH")
	}
}

func (c *client) fileV2CopyTarget(ctx context.Context, id string, caps fileV2Capabilities, remote, name string) (string, error) {
	target, err := caps.target(remote)
	if err != nil {
		return "", err
	}
	var entry fileV2Entry
	if err := c.get(ctx, fileV2Query(filesV2Base(id), "stat", target, map[string]string{"follow": "false"}), &entry); err != nil {
		var api *apiError
		if !errors.As(err, &api) || api.Detail.Code != "NOT_FOUND" || strings.HasSuffix(remote, "/") {
			return "", err
		}
		return target, nil
	}
	if entry.Type == "directory" {
		return path.Join(target, filepath.ToSlash(name)), nil
	}
	if strings.HasSuffix(remote, "/") {
		return "", errors.New("the Guest destination is not a directory")
	}
	return target, nil
}

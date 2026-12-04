package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
)

// Run as the selected Guest user and pass the file on the non-PTY stdin.
// The digest also guards against a partial stream replacing the old file.
const envPushScript = `
set -eu
umask 077
target=$1
case "$target" in
    /*) ;;
    '~') target=$HOME ;;
    '~/'*) target=$HOME/${target#??} ;;
    *) target=$HOME/$target ;;
esac
if [ -d "$target" ]; then
    target=${target%/}/$2
fi
name=${target##*/}
parent=${target%/*}
cd -P -- "${parent:-/}"
if [ -z "$name" ] || [ -L "$name" ] || { [ -e "$name" ] && [ ! -f "$name" ]; }; then
    printf '%s\n' 'The destination must be a regular file.' >&2
    exit 1
fi
temp=$(mktemp -- .sandboxctl-env.XXXXXXXX)
trap 'rm -f -- "$temp"' EXIT
trap 'exit 1' HUP INT TERM
cat > "$temp"
digest=$(sha256sum < "$temp")
if [ "${digest%% *}" != "$3" ]; then
    printf '%s\n' 'The uploaded file did not match the original bytes.' >&2
    exit 1
fi
chmod 600 "$temp"
mv -fT -- "$temp" "$name"
printf '%s' "$target"
`

func (c *client) envPush() *cobra.Command {
	var file, destination, user string
	cmd := sub("push MACHINE", "Upload a literal .env file with private permissions", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if !safeSSHUser.MatchString(user) {
			return errors.New("invalid Guest user")
		}
		info, err := os.Stat(file)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("the local .env source must be a regular file")
		}
		source, err := os.Open(file)
		if err != nil {
			return err
		}
		defer source.Close()
		hasher := sha256.New()
		if _, err := io.Copy(hasher, fileV2ContextReader{cmd.Context(), source}); err != nil {
			return err
		}
		if _, err := source.Seek(0, io.SeekStart); err != nil {
			return err
		}
		filename := filepath.Base(file)
		target := destination
		if target == "" {
			target = filename
		}
		argv := []string{"/bin/sh", "-c", envPushScript, "sandboxctl-env", target, filename, fmt.Sprintf("%x", hasher.Sum(nil))}
		if user != "root" {
			argv = append([]string{"/usr/sbin/runuser", "-u", user, "--"}, argv...)
		}
		m, err := c.machine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		body := commandArgs(argv, "/", "root")
		body["interactive"], body["wait_seconds"], body["timeout_seconds"] = true, 0, 300
		var output execOutput
		if err := c.postReceipt(cmd, res("machines", m.ID)+"/exec", body, m.Revision, 0, &output); err != nil {
			return err
		}
		if !validResourceID(output.ID) || output.Next > output.End {
			return errors.New("platform returned an invalid native exec receipt")
		}
		writer := cmd.OutOrStdout()
		var published bytes.Buffer
		cmd.SetOut(&published)
		cmd.SetIn(source)
		if err := c.attachTerminal(cmd, output); err != nil {
			return err
		}
		cmd.SetOut(writer)
		if c.jsonOutput {
			return c.print(cmd, map[string]string{"machine_id": m.ID, "path": published.String(), "mode": "0600"})
		}
		_, err = fmt.Fprintf(writer, "Uploaded %q to %s (0600)\n", published.String(), m.ID)
		return err
	})
	cmd.Flags().StringVar(&file, "file", ".env", "Local file to upload without parsing")
	cmd.Flags().StringVar(&destination, "dest", "", "Destination path or directory, relative to the Guest user's home by default")
	cmd.Flags().StringVar(&user, "user", defaultSSHUser, "Guest user who should own the file")
	return cmd
}

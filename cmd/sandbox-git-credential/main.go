package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"sandbox-platform/internal/gitcredentials"
)

const guestRelayPort = "6001"

func main() {
	args := os.Args[1:]
	switch name := filepath.Base(os.Args[0]); name {
	case "git", "gh":
		// The image installs these names as links to this helper.
		if os.Getenv("SANDBOX_GIT_GUEST_RELAY_PORT") == "" {
			if err := os.Setenv("SANDBOX_GIT_GUEST_RELAY_PORT", guestRelayPort); err != nil {
				fmt.Fprintln(os.Stderr, "sandbox-git-credential:", gitcredentials.ErrUnavailable)
				os.Exit(1)
			}
		}
		args = append([]string{name}, args...)
	}
	if err := run(args); err != nil {
		message := gitcredentials.ErrUnavailable
		switch {
		case errors.Is(err, gitcredentials.ErrReauth):
			message = gitcredentials.ErrReauth
		case errors.Is(err, gitcredentials.ErrConfiguration):
			message = gitcredentials.ErrConfiguration
		}
		fmt.Fprintln(os.Stderr, "sandbox-git-credential:", message)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return gitcredentials.ErrInvalid
	}
	client := gitcredentials.Client{Socket: os.Getenv("SANDBOX_GIT_RELAY_SOCKET"), TokenFile: os.Getenv("SANDBOX_GIT_RELAY_TOKEN_FILE")}
	if port := os.Getenv("SANDBOX_GIT_GUEST_RELAY_PORT"); port != "" && !client.Enabled() {
		value, err := strconv.ParseUint(port, 10, 32)
		if err != nil || value == 0 {
			return gitcredentials.ErrInvalid
		}
		client.GuestRelayPort = uint32(value)
	}
	ctx := context.Background()
	switch args[0] {
	case "get", "store", "erase":
		return gitcredentials.Helper(ctx, client, args[0], os.Stdin, os.Stdout)
	case "git":
		return runGit(ctx, client, args[1:])
	case "gh":
		return runGH(ctx, client, args[1:])
	default:
		return gitcredentials.ErrInvalid
	}
}

func runGit(ctx context.Context, client gitcredentials.Client, args []string) error {
	if !client.Enabled() || helpOrVersion(args) {
		return replace("git", args, os.Environ())
	}
	identity, err := client.Get(ctx, gitcredentials.Request{Tool: gitcredentials.Identity, Protocol: "https", Host: "github.com"})
	if err != nil {
		return err
	}
	if !identity.Managed {
		return replace("git", args, os.Environ())
	}
	self, err := os.Executable()
	if err != nil || strings.ContainsAny(self, "\r\n") {
		return gitcredentials.ErrUnavailable
	}
	if len(args) != 0 && args[0] == "credential" {
		return gitcredentials.ErrInvalid
	}
	env := os.Environ()
	env = setenv(env, "GIT_TRACE_REDACT", "1")
	env = unsetenv(env, "GIT_TRACE_CURL")
	env = unsetenv(env, "GIT_CURL_VERBOSE")
	keys := [][2]string{
		{"credential.https://github.com.helper", ""},
		{"credential.https://github.com.helper", "!" + shellQuote(self)},
		{"credential.https://github.com.useHttpPath", "true"},
		{"url.https://github.com/.insteadOf", "git@github.com:"},
		{"url.https://github.com/.insteadOf", "ssh://git@github.com/"},
	}
	if identity.CommitName != "" {
		keys = append(keys, [2]string{"user.name", identity.CommitName})
	}
	if identity.CommitEmail != "" {
		keys = append(keys, [2]string{"user.email", identity.CommitEmail})
	}
	count, err := configCount(os.Getenv("GIT_CONFIG_COUNT"))
	if err != nil {
		return err
	}
	for i, pair := range keys {
		index := strconv.Itoa(count + i)
		env = setenv(env, "GIT_CONFIG_KEY_"+index, pair[0])
		env = setenv(env, "GIT_CONFIG_VALUE_"+index, pair[1])
	}
	env = setenv(env, "GIT_CONFIG_COUNT", strconv.Itoa(count+len(keys)))
	return replace("git", args, env)
}

func configCount(value string) (int, error) {
	if value == "" {
		return 0, nil
	}
	count, err := strconv.Atoi(value)
	if err != nil || count < 0 || count > 10000 {
		return 0, gitcredentials.ErrInvalid
	}
	return count, nil
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func runGH(ctx context.Context, client gitcredentials.Client, args []string) error {
	host := os.Getenv("GH_HOST")
	if !client.Enabled() || helpOrVersion(args) {
		return replace("gh", args, os.Environ())
	}
	// An explicit environment token or a different host belongs to the
	// caller, as does a previously configured native GitHub login.
	if (host != "" && !strings.EqualFold(host, "github.com")) || os.Getenv("GH_TOKEN") != "" || os.Getenv("GITHUB_TOKEN") != "" {
		return replace("gh", args, os.Environ())
	}
	// The managed token is for normal github.com commands. Native account
	// management, explicit host overrides and print-token commands stay local.
	for i, arg := range args {
		if strings.HasPrefix(arg, "--hostname") || strings.Contains(strings.ToLower(arg), ".ghe.com") ||
			(i == 0 && (arg == "auth" || arg == "config" || arg == "alias" || arg == "extension")) {
			return replace("gh", args, os.Environ())
		}
	}
	if repo := os.Getenv("GH_REPO"); strings.Count(repo, "/") > 1 && !strings.HasPrefix(repo, "github.com/") {
		return replace("gh", args, os.Environ())
	}
	// gh can check its local credential store without validating an external
	// account. With no output streams attached, the probe discards the token.
	gh, err := nativePath("gh")
	if err != nil {
		return err
	}
	native := exec.CommandContext(ctx, gh, "auth", "token", "--hostname", "github.com")
	if native.Run() == nil {
		return replace("gh", args, os.Environ())
	}
	value, err := client.Get(ctx, gitcredentials.Request{Tool: gitcredentials.GH, Protocol: "https", Host: "github.com"})
	if err != nil {
		return err
	}
	if value.Password == "" {
		return replace("gh", args, os.Environ())
	}
	env := setenv(os.Environ(), "GH_HOST", "github.com")
	env = setenv(env, "GH_TOKEN", value.Password)
	env = unsetenv(env, "GH_DEBUG")
	return replace("gh", args, env)
}

func replace(program string, args, env []string) error {
	path, err := nativePath(program)
	if err != nil {
		return err
	}
	return syscall.Exec(path, append([]string{program}, args...), env)
}

func helpOrVersion(args []string) bool {
	if len(args) != 1 {
		return false
	}
	switch args[0] {
	case "--version", "--help", "-h":
		return true
	default:
		return false
	}
}

func nativePath(program string) (string, error) {
	path, err := exec.LookPath(program)
	if err != nil {
		return "", err
	}
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	wrapper, err := os.Stat(self)
	if err != nil {
		return "", err
	}
	target, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !os.SameFile(target, wrapper) {
		return path, nil
	}

	// Preserve an image's original /usr/local binary in front of /usr/bin.
	dirs := append([]string{"/usr/local/libexec/sandbox-platform"}, filepath.SplitList(os.Getenv("PATH"))...)
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) {
			continue
		}
		candidate, err := exec.LookPath(filepath.Join(dir, program))
		if err != nil {
			continue
		}
		target, err := os.Stat(candidate)
		if err == nil && !os.SameFile(target, wrapper) {
			return candidate, nil
		}
	}
	return "", exec.ErrNotFound
}

func setenv(env []string, name, value string) []string {
	return append(unsetenv(env, name), name+"="+value)
}

func unsetenv(env []string, name string) []string {
	prefix := name + "="
	out := env[:0]
	for _, item := range env {
		if !strings.HasPrefix(item, prefix) {
			out = append(out, item)
		}
	}
	return out
}

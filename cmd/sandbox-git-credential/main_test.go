package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"sandbox-platform/internal/gitcredentials"
)

func TestMain(m *testing.M) {
	if name := filepath.Base(os.Args[0]); name == "git" || name == "gh" {
		main()
		os.Exit(0)
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "get", "store", "erase", "git", "gh":
			main()
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

func TestGitCredentialHelperWithLocalRelay(t *testing.T) {
	nativeGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("local git is unavailable")
	}
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	entrypoints := filepath.Join(dir, "bin")
	if err := os.Mkdir(entrypoints, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"git", "gh"} {
		if err := os.Symlink(helper, filepath.Join(entrypoints, name)); err != nil {
			t.Fatal(err)
		}
	}
	pathList := strings.Join([]string{entrypoints, dir, os.Getenv("PATH")}, string(os.PathListSeparator))
	t.Setenv("PATH", pathList)
	grant := filepath.Join(dir, "grant")
	if err := os.WriteFile(grant, []byte("fixture-grant"), 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(dir, "relay.sock"))
	if err != nil {
		t.Fatal(err)
	}
	const secret = "fixture-central-token"
	var calls atomic.Int64
	var ghCalls atomic.Int64
	var expired atomic.Bool
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in gitcredentials.Request
		if r.Method != "POST" || r.URL.Path != gitcredentials.Path ||
			r.Header.Get("Authorization") != "Bearer fixture-grant" || json.NewDecoder(r.Body).Decode(&in) != nil || !in.Valid() {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		calls.Add(1)
		if expired.Load() {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"ACCOUNT_REAUTH_REQUIRED","message":"fixture-central-token"}}`))
			return
		}
		out := gitcredentials.Response{Username: "selected-account", Password: secret}
		switch in.Tool {
		case gitcredentials.Identity:
			out = gitcredentials.Response{Managed: true, CommitName: "Selected Committer", CommitEmail: "commits@example.test"}
		case gitcredentials.Git:
			if in.Path != "owner/repo.git" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		case gitcredentials.GH:
			ghCalls.Add(1)
		}
		_ = json.NewEncoder(w).Encode(out)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	t.Setenv("SANDBOX_GIT_RELAY_SOCKET", listener.Addr().String())
	t.Setenv("SANDBOX_GIT_RELAY_TOKEN_FILE", grant)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	t.Setenv("GH_CONFIG_DIR", dir)
	t.Setenv("GH_HOST", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_REPO", "")

	run := func(input, program string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), program, args...)
		cmd.Dir = dir
		env := os.Environ()
		for _, value := range env {
			if !strings.HasPrefix(value, "GIT_AUTHOR_NAME=") && !strings.HasPrefix(value, "GIT_AUTHOR_EMAIL=") {
				cmd.Env = append(cmd.Env, value)
			}
		}
		cmd.Stdin = strings.NewReader(input)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("local command failed: %v: %s", err, strings.ReplaceAll(stderr.String(), secret, "[redacted]"))
		}
		if strings.Contains(stderr.String(), secret) {
			t.Fatal("credential leaked to stderr")
		}
		return string(out)
	}
	wrappedGit := filepath.Join(entrypoints, "git")
	run("", nativeGit, "init", "--quiet")
	run("", nativeGit, "config", "--local", "user.email", "local@example.test")
	const githubHelper = "credential.https://github.com.helper"
	run("", nativeGit, "config", "--local", githubHelper, "fixture-local-helper")
	if name := run("", wrappedGit, "var", "GIT_AUTHOR_IDENT"); !strings.HasPrefix(name, "Selected Committer <commits@example.test>") {
		t.Fatal("Git did not apply the selected commit identity")
	}
	if name := run("", wrappedGit, "-c", "user.email=explicit@example.test", "var", "GIT_AUTHOR_IDENT"); !strings.HasPrefix(name, "Selected Committer <explicit@example.test>") {
		t.Fatal("Git lost the caller's explicit configuration")
	}
	child := "alias.fixture-child=!" + shellQuote(nativeGit) + " config --get-all " + githubHelper
	wantHelpers := "fixture-local-helper\n\n!" + shellQuote(helper) + "\n"
	if helpers := run("", wrappedGit, "-c", child, "fixture-child"); helpers != wantHelpers {
		t.Fatalf("child Git lost the managed helper reset or ordering: %q", helpers)
	}
	if email := run("", nativeGit, "config", "--local", "user.email"); email != "local@example.test\n" {
		t.Fatal("managed Git rewrote the user's configuration")
	}
	if url := run("", wrappedGit, "ls-remote", "--get-url", "git@github.com:owner/repo.git"); url != "https://github.com/owner/repo.git\n" {
		t.Fatal("GitHub SSH remote was not rewritten")
	}
	if url := run("", wrappedGit, "ls-remote", "--get-url", "git@unrelated.invalid:owner/repo.git"); url != "git@unrelated.invalid:owner/repo.git\n" {
		t.Fatal("unrelated SSH remote was rewritten")
	}
	in := "protocol=https\nhost=github.com\npath=owner/repo.git\n\n"
	out := run(in, nativeGit, "-c", githubHelper+"=", "-c", githubHelper+"=!"+shellQuote(helper),
		"-c", "credential.https://github.com.useHttpPath=true", "credential", "fill")
	if !strings.Contains(out, "username=selected-account\n") || !strings.Contains(out, "password="+secret+"\n") {
		t.Fatal("Git did not obtain the matching credential through the helper protocol")
	}
	before := calls.Load()
	if out := run("protocol=https\nhost=unrelated.invalid\npath=owner/repo.git\n\n", helper, "get"); out != "" {
		t.Fatal("credential response for an unsupported host")
	}
	for _, method := range []string{"store", "erase"} {
		if out := run(in, helper, method); out != "" {
			t.Fatal("credential response for a non-get action")
		}
	}
	if calls.Load() != before {
		t.Fatal("an unscoped request reached the relay")
	}

	gh := filepath.Join(dir, "gh")
	if err := os.WriteFile(gh, []byte(`#!/bin/sh
if [ "$1 $2" = 'auth token' ]; then
    test "$FIXTURE_NATIVE_LOGIN" = 1 || exit 1
    printf '%s
' 'fixture-native-secret'
    exit 0
fi
test "$GH_TOKEN" = "$EXPECT_GH_TEST_TOKEN" || exit 2
printf '%s\n' 'scope checked'
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EXPECT_GH_TEST_TOKEN", secret)
	if out := run("", filepath.Join(entrypoints, "gh"), "repo", "view", "owner/repo"); out != "scope checked\n" || ghCalls.Load() != 1 {
		t.Fatal("gh did not receive the selected credential in its environment")
	}
	t.Setenv("FIXTURE_NATIVE_LOGIN", "1")
	t.Setenv("EXPECT_GH_TEST_TOKEN", "")
	if out := run("", filepath.Join(entrypoints, "gh"), "repo", "view", "owner/repo"); out != "scope checked\n" || ghCalls.Load() != 1 {
		t.Fatal("managed selection overrode the native gh credential")
	}
	t.Setenv("GH_TOKEN", "fixture-independent")
	t.Setenv("EXPECT_GH_TEST_TOKEN", "fixture-independent")
	if out := run("", filepath.Join(entrypoints, "gh"), "repo", "view", "owner/repo"); out != "scope checked\n" || ghCalls.Load() != 1 {
		t.Fatal("managed selection overrode the explicit gh environment")
	}

	expired.Store(true)
	command := exec.CommandContext(t.Context(), helper, "get")
	command.Stdin = strings.NewReader(in)
	outBytes, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(outBytes), "requires reauthorization") || strings.Contains(string(outBytes), secret) {
		t.Fatal("Git helper did not report a redacted reauthorization error")
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/pflag"
	"sandbox-platform/internal/deployops"
	"sandbox-platform/internal/deploytui"
)

type flagSwitch struct {
	p  *bool
	on bool
}

func (f flagSwitch) String() string { return fmt.Sprint(*f.p == f.on) }
func (f flagSwitch) Type() string   { return "bool" }
func (f flagSwitch) Set(s string) error {
	switch s {
	case "true":
		*f.p = f.on
	case "false":
		*f.p = !f.on
	default:
		return fmt.Errorf("expected true or false")
	}
	return nil
}

func parse(args []string, w io.Writer) (deployops.Options, bool, error) {
	o := deployops.Defaults()
	// An installed binary remembers custom roots, including when invoked through its PATH link.
	if exe, e := os.Executable(); e == nil {
		dir := filepath.Dir(filepath.Dir(exe))
		var layout struct{ Install, Etc, Data, Run string }
		if b, e := os.ReadFile(filepath.Join(dir, "deploy-layout.json")); e == nil && json.Unmarshal(b, &layout) == nil && layout.Install == dir {
			o.Install, o.Etc, o.Data, o.Run = dir, layout.Etc, layout.Data, layout.Run
		}
	}
	if exe, e := os.Executable(); e == nil {
		if b, e := os.ReadFile(filepath.Join(filepath.Dir(exe), "release-tag")); e == nil {
			o.Tag = strings.TrimSpace(string(b))
		}
	}
	if s := os.Getenv("DEEPFORK_RELEASE_TAG"); s != "" {
		o.Tag = s
	}
	if s := os.Getenv("DEEPFORK_RELEASE_REPO"); s != "" {
		o.Repo = s
	}
	for k, p := range map[string]*bool{"DEEPFORK_HUGEPAGE_2MB": &o.Huge, "DEEPFORK_TRUSTED_KSM": &o.KSM} {
		switch os.Getenv(k) {
		case "", "0":
		case "1":
			*p = true
		default:
			return o, false, fmt.Errorf("%s must be 0 or 1", k)
		}
	}
	fs := pflag.NewFlagSet("deepfork-deploy", pflag.ContinueOnError)
	fs.SetOutput(w)
	str := func(p *string, k, help string) { fs.StringVar(p, k, *p, help) }
	num := func(p *int, k, help string) { fs.IntVar(p, k, *p, help) }
	sw := func(p *bool, k string, on bool, help string) {
		fs.Var(flagSwitch{p, on}, k, help)
		fs.Lookup(k).NoOptDefVal = "true"
	}
	help := fs.BoolP("help", "h", false, "Show commands and options")
	fs.BoolVarP(&o.Yes, "yes", "y", false, "Confirm the plan without opening the TUI")
	fs.BoolVar(&o.Dry, "dry-run", false, "Preview without changing the host")
	str(&o.Lang, "lang", "Interface language (en / zh)")
	str(&o.Tag, "release-tag", "Release tag")
	str(&o.Repo, "repo", "Release repository OWNER/REPO")
	str(&o.Artifacts, "artifacts-dir", "Local release artifacts")
	str(&o.Install, "install-dir", "Installed binaries")
	str(&o.Etc, "etc-dir", "Configuration and TLS directory")
	str(&o.Data, "data-dir", "Persistent data directory")
	str(&o.Run, "run-dir", "Runtime socket directory")
	str(&o.Listen, "listen", "Console listen HOST:PORT")
	str(&o.Origin, "public-origin", "Public console URL")
	str(&o.Origin, "access-address", "Access hostname, IP or URL")
	str(&o.AppsDomain, "apps-domain", "Wildcard preview domain")
	str(&o.Cert, "tls-cert", "TLS certificate PEM")
	str(&o.Key, "tls-key", "TLS private key PEM")
	str(&o.User, "owner-username", "Initial administrator username")
	str(&o.Password, "owner-password", "Initial administrator password (blank generates a password)")
	sw(&o.Warm, "warm-pool", true, "Enable the Debian warm pool")
	sw(&o.Warm, "no-warm-pool", false, "Disable the warm pool")
	num(&o.WarmCPU, "warm-pool-cpu", "vCPU per warm instance")
	num(&o.WarmMem, "warm-pool-mem", "MiB per warm instance")
	num(&o.CPU, "vcpu-oversub", "vCPU broker ceiling")
	num(&o.Mem, "mem-oversub", "Memory broker ceiling")
	num(&o.Storage, "storage-oversub", "Storage broker ceiling")
	sw(&o.Huge, "enable-hugepage-2mb", true, "Enable 2 MiB guest memory")
	sw(&o.Huge, "disable-hugepage-2mb", false, "Disable 2 MiB guest memory")
	sw(&o.KSM, "enable-trusted-ksm", true, "Enable trusted KSM")
	sw(&o.KSM, "disable-trusted-ksm", false, "Disable trusted KSM")
	str(&o.SystemImage, "system-image", "Debian .ext4 or .tar.gz")
	str(&o.WorkerID, "worker-id", "Worker ID")
	str(&o.WorkerName, "worker-name", "Worker display name")
	str(&o.Endpoint, "worker-endpoint", "Worker HOST:PORT")
	str(&o.RuntimeID, "runtime-id", "Global runtime ID")
	str(&o.Bundle, "pair-bundle", "Pairing bundle path")
	str(&o.Receipt, "receipt", "Worker receipt path")
	str(&o.SSH, "ssh-target", "Pair over SSH with USER@HOST")
	str(&o.Deb, "deb", "Trusted local Linux kernel package")
	str(&o.Stock, "stock-release", "Stock kernel fallback release")
	fs.BoolVar(&o.Apply, "apply", false, "Apply the selected kernel operation")
	fs.BoolVar(&o.Rollback, "rollback", false, "Return to the verified stock kernel")
	fs.BoolVar(&o.Promote, "promote", false, "Promote a verified running PMD kernel")
	fs.BoolVar(&o.Verify, "verify", false, "Check the current boot and fallback")
	sw(&o.Purge, "keep-data", false, "Keep VM data and configuration on uninstall")
	sw(&o.Purge, "purge-data", true, "Remove VM data and configuration on uninstall (default)")
	sw(&o.Purge, "purge", true, "Alias for --purge-data")
	if e := fs.Parse(args); e != nil {
		return o, false, e
	}
	o.TagExplicit = fs.Changed("release-tag") || os.Getenv("DEEPFORK_RELEASE_TAG") != ""
	if *help {
		fmt.Fprint(w, "deepfork-deploy [COMMAND] [OPTIONS]\n\n  all-in-one     Control plane and local KVM worker\n  control-plane  Web console, API and mTLS CA\n  worker-node    KVM runtime and node gateway\n  upgrade        Replace binaries and verify health\n  pair           Post-install SSH / bundle wizard\n  pair-export, pair-import, pair-bind\n  kernel         Test boot, verify, promote or roll back\n  doctor         Check host prerequisites\n  status         Inspect installed services\n  uninstall      Remove installed services\n\nWith no command, open the installer or the installed operations dashboard.\n")
		fs.PrintDefaults()
		return o, true, nil
	}
	if fs.NArg() > 1 {
		return o, false, errors.New("specify one command")
	}
	if fs.NArg() == 1 {
		o.Command = fs.Arg(0)
	}
	if o.Command == "kernel-cow" {
		o.Command = "kernel"
	}
	switch o.Command {
	case "", deployops.All, deployops.Control, deployops.Worker, "pair", "pair-export", "pair-import", "pair-bind", "upgrade", "kernel", "doctor", "status", "uninstall":
	default:
		return o, false, fmt.Errorf("unknown command %q", o.Command)
	}
	if o.Lang != "en" && o.Lang != "zh" {
		return o, false, errors.New("--lang expects zh or en")
	}
	return o, false, nil
}
func run(ctx context.Context, args []string, in, out *os.File) error {
	o, help, err := parse(args, out)
	if err != nil || help {
		return err
	}
	h := deployops.Probe(ctx, o)
	if deploytui.IsTerminal(in, out) && !o.Yes {
		return deploytui.Run(ctx, in, out, deploytui.New(o, h))
	}
	return deploytui.Plain(ctx, out, o, h)
}
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		if errors.Is(err, context.Canceled) {
			os.Exit(130)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

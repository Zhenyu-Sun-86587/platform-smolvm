package deployops

import (
	"bufio"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"
)

const minRAMMiB = 2048
const minDiskGiB = 8

type Service struct{ Name, Unit, State string }

var services = []Service{{"platformd", "deepfork-platformd.service", ""}, {"resourced", "deepfork-resourced.service", ""}, {"serve", "deepfork-serve.service", ""}, {"sandbox-node", "deepfork-node.service", ""}}

type Host struct {
	Name, IP, Model, Kernel, ABI, Features, THP, KSM, FS, Mount, Route, Nested string
	CPUs                                                                       int
	RAM, FreeRAM, Disk, FreeDisk                                               uint64 // MiB for memory, GiB for storage
	KVM, Cgroup, Systemd                                                       bool
	Role, Pending, Origin, Version, SHA, MemoryHigh, Slice, ArmedKernel        string
	Services                                                                   []Service
}

func read(path string) string { b, _ := os.ReadFile(path); return strings.TrimSpace(string(b)) }
func exists(path string) bool { _, err := os.Stat(path); return err == nil }
func words(s string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			m[k] = v
		}
	}
	return m
}

func KernelMode(abi, features string) string {
	a := words(abi)
	if runtime.GOARCH != "amd64" || a["abi_id"] != "smolvm_cow_v1" || a["syscall_nr"] != "500" {
		return "Stock"
	}
	for _, word := range strings.FieldsFunc(strings.ToLower(abi+"\n"+features), func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' || r == ',' || r == ':' }) {
		k, v, ok := strings.Cut(word, "=")
		if k == "features" && ok {
			k = v
			ok = false
		}
		if strings.Contains(k, "pmd") && (!ok || v == "1" || v == "yes" || v == "true" || v == "enabled") {
			return "CoW 2MB PMD"
		}
	}
	return "CoW v1"
}
func (h Host) Mode() string { return KernelMode(h.ABI, h.Features) }
func (h Host) StockKernel() bool {
	return h.Kernel != "" && !strings.Contains(h.Kernel, "smolvm-cow") && h.Mode() == "Stock"
}

// The wizard arms a version-specific, non-recovery entry in the advanced submenu.
func armedKernel(ctx context.Context, boot string) string {
	path := filepath.Join(boot, "grub/grubenv")
	if !exists(path) {
		return ""
	}
	parent, child, ok := strings.Cut(nextBootEntry(ctx, path), ">")
	device, advanced := strings.CutPrefix(parent, "gnulinux-advanced-")
	if !ok || !advanced || device == "" {
		return ""
	}
	for _, release := range []string{KernelRelease, "6.18.65-smolvm-cow-canary"} {
		if child == "gnulinux-"+release+"-advanced-"+device {
			image, err := os.Stat(filepath.Join(boot, "vmlinuz-"+release))
			if err == nil && image.Mode().IsRegular() && image.Size() > 0 {
				return release
			}
		}
	}
	return ""
}

func nextBootEntry(ctx context.Context, path string) string {
	if tool, err := exec.LookPath("grub-editenv"); err == nil {
		ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer cancel()
		list, err := exec.CommandContext(ctx, tool, path, "list").Output()
		if err != nil {
			return ""
		}
		return words(string(list))["next_entry"]
	}
	// Without the GRUB tools, inspect the standard on-disk environment block.
	env := read(path)
	if strings.HasPrefix(env, "# GRUB Environment Block\n") {
		return words(env)["next_entry"]
	}
	return ""
}

func (h Host) Recommend() string {
	if h.KVM && h.Cgroup && h.FreeRAM >= minRAMMiB && h.FreeDisk >= minDiskGiB {
		return All
	}
	return Control
}

func primaryIP() (string, string) {
	// UDP connect asks the kernel for a route without transmitting a packet.
	conn, err := net.Dial("udp4", "1.1.1.1:53")
	if err == nil {
		defer conn.Close()
		if ip, ok := conn.LocalAddr().(*net.UDPAddr); ok {
			return ip.IP.String(), "IPv4 route"
		}
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ip, ok := a.(*net.IPNet); ok && ip.IP.IsGlobalUnicast() {
			return ip.IP.String(), ""
		}
	}
	return "127.0.0.1", ""
}

func storage(path string, h *Host) {
	for !exists(path) && path != filepath.Dir(path) {
		path = filepath.Dir(path)
	}
	if resolved, e := filepath.EvalSymlinks(path); e == nil {
		path = resolved
	}
	var st unix.Statfs_t
	if unix.Statfs(path, &st) == nil {
		h.Disk = st.Blocks * uint64(st.Bsize) >> 30
		h.FreeDisk = st.Bavail * uint64(st.Bsize) >> 30
	}
	for _, line := range strings.Split(read("/proc/self/mountinfo"), "\n") {
		left, right, ok := strings.Cut(line, " - ")
		l, r := strings.Fields(left), strings.Fields(right)
		if !ok || len(l) < 5 || len(r) < 1 {
			continue
		}
		m := strings.ReplaceAll(l[4], `\040`, " ")
		if (m == "/" || path == m || strings.HasPrefix(path, m+"/")) && len(m) >= len(h.Mount) {
			h.Mount = m
			h.FS = r[0]
		}
	}
}

func binaryInfo(path string) string {
	f, e := os.Open(path)
	if e != nil {
		return ""
	}
	defer f.Close()
	hash := sha256.New()
	if _, e = io.Copy(hash, f); e != nil {
		return ""
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

func inspectServices(ctx context.Context, h *Host) {
	args := []string{"show", "--no-pager", "-p", "Id,LoadState,ActiveState,MemoryHigh", "smolvmdeep.slice"}
	for _, s := range services {
		args = append(args, s.Unit)
	}
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	out, _ := exec.CommandContext(ctx, "systemctl", args...).Output()
	states := map[string]string{}
	for _, block := range strings.Split(string(out), "\n\n") {
		m := words(block)
		if m["LoadState"] != "loaded" {
			continue
		}
		states[m["Id"]] = m["ActiveState"]
		if m["Id"] == "smolvmdeep.slice" {
			h.MemoryHigh = m["MemoryHigh"]
			if h.MemoryHigh == "18446744073709551615" {
				h.MemoryHigh = "infinity"
			}
			h.Slice = m["ActiveState"]
		}
	}
	for _, s := range services {
		s.State = states[s.Unit]
		if s.State == "" {
			s.State = "absent"
		}
		h.Services = append(h.Services, s)
	}
}

func hostMemoryKiB(info string) (total, available uint64) {
	for _, line := range strings.Split(info, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		n, _ := strconv.ParseUint(f[1], 10, 64)
		switch f[0] {
		case "MemAvailable:":
			available = n
		case "MemTotal:":
			total = n
		}
	}
	return total, available
}

func Probe(ctx context.Context, o Options) Host {
	h := Host{CPUs: runtime.NumCPU(), Kernel: read("/proc/sys/kernel/osrelease"), ABI: read("/sys/kernel/smolvm_cow/abi"), THP: read("/sys/kernel/mm/transparent_hugepage/enabled"), KSM: read("/sys/kernel/mm/ksm/run"), Systemd: exists("/run/systemd/system")}
	if KernelMode(h.ABI, "") != "Stock" {
		h.Features, _ = runKernelWizard(ctx, "", "--query-pmd")
	}
	h.ArmedKernel = armedKernel(ctx, "/boot")
	h.Name, _ = os.Hostname()
	h.IP, h.Route = primaryIP()
	for _, line := range strings.Split(read("/proc/cpuinfo"), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(k) == "model name" {
			h.Model = strings.TrimSpace(v)
			break
		}
	}
	total, available := hostMemoryKiB(read("/proc/meminfo"))
	h.RAM, h.FreeRAM = total/1024, available/1024
	storage(o.Data, &h)
	if fi, e := os.Stat("/dev/kvm"); e == nil && fi.Mode()&os.ModeCharDevice != 0 {
		f, e := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
		if e == nil {
			h.KVM = true
			f.Close()
		}
	}
	h.Cgroup = strings.Contains(" "+read("/sys/fs/cgroup/cgroup.controllers")+" ", " memory ")
	for _, path := range glob("/sys/module/kvm_*/parameters/nested") {
		h.Nested = read(path)
		if h.Nested != "" {
			break
		}
	}
	inspectServices(ctx, &h)
	h.Pending = read(filepath.Join(o.Install, "installing"))
	platform := filepath.Join(o.Install, "bin/platformd")
	worker := filepath.Join(o.Install, "runtime/smolvm-resourced")
	cp, wk := exists(platform), exists(worker)
	// Existing system units also identify installs whose config directory is private.
	if o.Install == Defaults().Install {
		cp = cp || h.Services[0].State != "absent"
		wk = wk || h.Services[1].State != "absent"
	}
	switch {
	case cp && wk:
		h.Role = All
	case cp:
		h.Role = Control
	case wk:
		h.Role = Worker
	}
	var cfg struct {
		API struct {
			Origin string `yaml:"public_origin"`
		} `yaml:"api"`
	}
	if data, e := os.ReadFile(filepath.Join(o.Etc, "platform.yaml")); e == nil && yaml.Unmarshal(data, &cfg) == nil {
		h.Origin = cfg.API.Origin
	}
	if h.Role != "" {
		path := worker
		if cp {
			path = platform
		}
		h.SHA = binaryInfo(path)
		h.Version = read(filepath.Join(o.Install, "release-tag"))
		if h.Version == "" {
			var meta struct{ Version string }
			for _, base := range []string{o.Install, filepath.Dir(path)} {
				if b, e := os.ReadFile(filepath.Join(base, "release-manifest.json")); e == nil && yaml.Unmarshal(b, &meta) == nil && meta.Version != "" {
					h.Version = meta.Version
					break
				}
			}
		}
	}
	return h
}
func glob(s string) []string { p, _ := filepath.Glob(s); return p }
func (h Host) RequiredServices() []Service {
	var result []Service
	for _, s := range h.Services {
		if (s.Name == "platformd" && HasConsole(h.Role)) || ((s.Name == "serve" || s.Name == "resourced") && HasWorker(h.Role)) || (s.Name == "sandbox-node" && s.State != "absent") {
			result = append(result, s)
		}
	}
	return result
}

type Check struct{ Name, State, Detail string }

func Doctor(ctx context.Context, h Host, o Options) []Check {
	var checks []Check
	add := func(name string, ok bool, bad, detail string) {
		s := "ok"
		if !ok {
			s = bad
		}
		checks = append(checks, Check{name, s, detail})
	}
	workerIssue := "fail"
	if h.Role == Control {
		workerIssue = "warn"
	}
	add("KVM", h.KVM, workerIssue, T(o.Lang, "/dev/kvm · read/write required for workers", "/dev/kvm · 计算节点需要读写权限"))
	add("cgroup v2", h.Cgroup, workerIssue, "memory controller")
	add("systemd", h.Systemd, "fail", "/run/systemd/system")
	add("Kernel", true, "warn", h.Kernel+" · "+h.Mode())
	add("Nested KVM", h.Nested == "1" || strings.EqualFold(h.Nested, "y"), "warn", fallback(h.Nested, "unavailable"))
	add("THP / KSM", h.THP != "" && h.KSM != "", "warn", fallback(h.THP, "—")+" / run="+fallback(h.KSM, "—"))
	sliceState := "warn"
	if h.MemoryHigh != "" && h.MemoryHigh != "infinity" {
		sliceState = "fail"
	}
	add("smolvmdeep.slice", h.MemoryHigh == "infinity" && h.Slice == "active", sliceState, "MemoryHigh="+fallback(h.MemoryHigh, "unavailable")+" · "+fallback(h.Slice, "absent"))
	add("RAM", h.FreeRAM >= minRAMMiB, "warn", fmt.Sprintf("%d MiB available", h.FreeRAM))
	add("Disk", h.FreeDisk >= minDiskGiB, "warn", fmt.Sprintf("%d GiB free · %s %s", h.FreeDisk, h.Mount, h.FS))
	resolvers := []string{}
	for _, line := range strings.Split(read("/etc/resolv.conf"), "\n") {
		f := strings.Fields(line)
		if len(f) > 1 && f[0] == "nameserver" {
			resolvers = append(resolvers, f[1])
		}
	}
	dnsCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	ips, err := net.DefaultResolver.LookupHost(dnsCtx, "github.com")
	cancel()
	dns := strings.Join(resolvers, ", ")
	if err != nil {
		dns += " · lookup unavailable"
	} else {
		dns += " · github.com " + ips[0]
	}
	add("DNS", err == nil, "warn", dns)
	add("Egress", h.Route != "", "warn", fallback(h.Route, "no default IPv4 route")+" · "+h.IP)
	occupied := listeningPorts()
	for _, p := range []struct {
		port, name string
		expected   bool
	}{{portOf(o.Listen), "Console", HasConsole(h.Role)}, {"9443", "Gateway", len(h.Services) > 3 && h.Services[3].State == "active"}} {
		if p.name == "Console" && h.Origin != "" {
			if u, e := neturlPort(h.Origin); e == nil {
				p.port = u
			}
		}
		open := occupied[p.port]
		detail := "available"
		if open {
			detail = "listening"
		}
		add(p.name+" TCP "+p.port, open == p.expected, "warn", detail)
	}
	for _, target := range []struct{ name, path string }{{"platformd", "bin/platformd"}, {"sandbox-node", "bin/sandbox-node"}, {"sandboxctl", "bin/sandboxctl"}, {"smolvm", "runtime/smolvm-bin"}, {"smolvm-resourced", "runtime/smolvm-resourced"}} {
		path := filepath.Join(o.Install, target.path)
		if !exists(path) {
			if cmd, e := exec.LookPath(target.name); e == nil {
				path = cmd
			}
		}
		add(target.name, exists(path), "warn", path)
	}
	return checks
}
func neturlPort(s string) (string, error) {
	u, e := url.Parse(s)
	if e != nil {
		return "", e
	}
	if u.Port() != "" {
		return u.Port(), nil
	}
	if u.Scheme == "https" {
		return "443", nil
	}
	return "80", nil
}
func portOf(a string) string { _, p, _ := net.SplitHostPort(a); return p }
func listeningPorts() map[string]bool {
	out := map[string]bool{}
	for _, p := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		f, e := os.Open(p)
		if e != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			cols := strings.Fields(sc.Text())
			if len(cols) < 4 || cols[3] != "0A" {
				continue
			}
			_, s, _ := strings.Cut(cols[1], ":")
			v, e := strconv.ParseUint(s, 16, 16)
			if e == nil {
				out[strconv.FormatUint(v, 10)] = true
			}
		}
		f.Close()
	}
	return out
}
func fallback(s, other string) string {
	if s != "" {
		return s
	}
	return other
}

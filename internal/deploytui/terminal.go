package deploytui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
	"sandbox-platform/internal/brand"
	"sandbox-platform/internal/deployops"
)

func IsTerminal(in, out *os.File) bool {
	return term.IsTerminal(int(in.Fd())) && term.IsTerminal(int(out.Fd())) && os.Getenv("TERM") != "dumb"
}

func ready(fd, ms int) (bool, error) {
	p := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, e := unix.Poll(p, ms)
	if e == unix.EINTR {
		return false, nil
	}
	return n != 0, e
}
func readKey(fd int) (string, error) {
	byteRead := func() (byte, error) {
		var b [1]byte
		n, e := unix.Read(fd, b[:])
		if n == 0 && e == nil {
			e = io.EOF
		}
		return b[0], e
	}
	b, e := byteRead()
	if e != nil {
		return "", e
	}
	switch b {
	case 3:
		return "ctrl-c", nil
	case 27:
		ok, e := ready(fd, 35)
		if !ok || e != nil {
			return "esc", e
		}
		c, e := byteRead()
		if e != nil {
			return "", e
		}
		if c != '[' && c != 'O' {
			return "esc", nil
		}
		seq := ""
		for len(seq) < 8 {
			ok, e := ready(fd, 35)
			if !ok || e != nil {
				return "esc", e
			}
			c, e = byteRead()
			if e != nil {
				return "", e
			}
			seq += string(c)
			if c >= '@' && c <= '~' {
				break
			}
		}
		return map[string]string{"A": "up", "B": "down", "C": "right", "D": "left", "H": "home", "F": "end", "1~": "home", "4~": "end", "3~": "delete"}[seq], nil
	case 13, 10:
		return "enter", nil
	case 9:
		return "tab", nil
	case 21:
		return "clear", nil
	case 1:
		return "home", nil
	case 5:
		return "end", nil
	case 127, 8:
		return "backspace", nil
	}
	if b < 32 {
		return "", nil
	}
	buf := []byte{b}
	for !utf8.FullRune(buf) && len(buf) < 4 {
		c, e := byteRead()
		if e != nil {
			return "", e
		}
		buf = append(buf, c)
	}
	return string(buf), nil
}
func Run(ctx context.Context, in, out *os.File, m *Model) (err error) {
	fd := int(in.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	fmt.Fprint(out, "\x1b[?1049h\x1b[?25l")
	defer func() { fmt.Fprint(out, "\x1b[?25h\x1b[?1049l"); term.Restore(fd, state) }()
	p := Colors()
	last := ""
	draw := func() {
		w, h, e := term.GetSize(int(out.Fd()))
		if e != nil || w < 1 || h < 1 {
			w, h = 80, 24
		}
		frame := m.Render(w, h, p)
		if frame != last {
			fmt.Fprint(out, "\x1b[H\x1b[2J", frame)
			last = frame
		}
	}
	if m.View == doctorView {
		m.Checks = deployops.Doctor(ctx, m.H, m.O)
	}
	type finished struct {
		result deployops.Result
		err    error
	}
	events := make(chan deployops.Event, 64)
	done := make(chan finished, 1)
	var cancel context.CancelFunc
	closing := false
	nextProbe := time.Now().Add(5 * time.Second)
	for {
		select {
		case ev := <-events:
			m.Events[ev.Index] = ev
			continue
		case f := <-done:
			// Both channels can be ready after a short operation.
			for len(events) > 0 {
				ev := <-events
				m.Events[ev.Index] = ev
			}
			cancel()
			cancel = nil
			m.Result = f.result
			m.Err = f.err
			m.View = doneView
			if f.err == nil && !m.Plan.ReadOnly() {
				m.H = f.result.Host
			}
			if closing {
				return context.Canceled
			}
		default:
		}
		if ctx.Err() != nil {
			if cancel == nil {
				return ctx.Err()
			}
			cancel()
			closing = true
		}
		if m.View == dashView && time.Now().After(nextProbe) {
			m.H = deployops.Probe(ctx, m.O)
			nextProbe = time.Now().Add(5 * time.Second)
		}
		draw()
		ok, e := ready(fd, 85)
		if e != nil {
			return e
		}
		if !ok {
			if m.View == runView {
				m.Frame++
			}
			continue
		}
		k, e := readKey(fd)
		if e != nil && e != io.EOF {
			return e
		}
		if e == io.EOF {
			k = "ctrl-c"
		}
		if m.View == runView {
			if k == "ctrl-c" {
				cancel()
				closing = true
			}
			continue
		}
		switch m.Key(k) {
		case "quit":
			if k == "ctrl-c" {
				return context.Canceled
			}
			return m.Err
		case "doctor":
			m.Checks = deployops.Doctor(ctx, m.H, m.O)
		case "run":
			runCtx, runCancel := context.WithCancel(ctx)
			defer runCancel()
			cancel = runCancel
			draw()
			go func(plan deployops.Plan) {
				r, e := plan.Execute(runCtx, func(ev deployops.Event) { events <- ev })
				done <- finished{r, e}
			}(m.Plan)
		}
	}
}

func PrintStatus(w io.Writer, o deployops.Options, h deployops.Host) {
	fmt.Fprintf(w, "%s  %s\n%s  %s\nKernel  %s · %s\nKVM  %t   cgroup v2  %t\nMemoryHigh=%s\n", deployops.T(o.Lang, "Installed role", "部署形态"), deployops.RoleName(h.Role, o.Lang), deployops.T(o.Lang, "Host", "主机"), h.Name, h.Kernel, h.Mode(), h.KVM, h.Cgroup, or(h.MemoryHigh, "unavailable"))
	if h.Role != "" {
		fmt.Fprintf(w, "Release  %s\nSHA-256  %s\n", or(h.Version, "unversioned"), or(h.SHA, "unknown"))
	}
	if h.Origin != "" {
		fmt.Fprintln(w, "Web console  "+h.Origin)
	}
	for _, s := range h.Services {
		fmt.Fprintf(w, "%-28s %s\n", s.Unit, s.State)
	}
}
func Plain(ctx context.Context, w io.Writer, o deployops.Options, h deployops.Host) error {
	t := func(en, zh string) string { return deployops.T(o.Lang, en, zh) }
	if o.Command == "" {
		if h.Pending != "" {
			o.Command = h.Pending
			if !o.Yes {
				o.Dry = true
			}
		} else if h.Role != "" {
			o.Command = "status"
		} else {
			o.Command = h.Recommend()
			if !o.Yes {
				o.Dry = true
			}
		}
	}
	switch o.Command {
	case "status":
		PrintStatus(w, o, h)
		return nil
	case "doctor":
		bad := false
		for _, c := range deployops.Doctor(ctx, h, o) {
			fmt.Fprintf(w, "%-5s %-20s %s\n", strings.ToUpper(c.State), c.Name, c.Detail)
			bad = bad || c.State == "fail"
		}
		if bad {
			return errors.New(t("host prerequisites need attention", "请检查未通过的宿主机条件"))
		}
		return nil
	case "pair":
		switch {
		case o.Endpoint != "":
			o.Command = "pair-export"
		case o.Bundle != "":
			o.Command = "pair-import"
		case o.Receipt != "":
			o.Command = "pair-bind"
		default:
			fmt.Fprintln(w, t("Pair from the controller or worker using one of these commands.", "请在控制面或计算节点运行对应的配对命令。"))
			fmt.Fprintln(w, "deepfork-deploy pair-export --worker-endpoint HOST:9443 [--ssh-target USER@HOST]\ndeepfork-deploy pair-import --pair-bundle FILE\ndeepfork-deploy pair-bind --receipt FILE")
			return nil
		}
	}
	p, err := deployops.BuildPlan(o, h)
	if err != nil {
		return err
	}
	if !p.ReadOnly() && !o.Yes {
		return errors.New(t("add --yes to confirm this operation or --dry-run to inspect the plan", "使用 --yes 确认，或使用 --dry-run 预览计划"))
	}
	mode := t("Apply", "执行")
	if p.ReadOnly() {
		mode = t("Dry run", "演练")
	}
	fmt.Fprintf(w, "%s / %s / %s\n", brand.Name, mode, (&Model{O: o}).actionName(o.Command))
	for i, s := range p.Steps {
		fmt.Fprintf(w, "%02d  %s\n%s\n", i+1, s.Title, s.Detail)
	}
	var log progressLog
	r, err := p.Execute(ctx, func(ev deployops.Event) {
		if ev.Progress.Phase != "" {
			log.write(w, ev.Progress, time.Now())
		}
		if !p.ReadOnly() && ev.Done && ev.Err == nil {
			fmt.Fprintf(w, "✓ %s (%s)\n", p.Steps[ev.Index].Title, duration(ev.Elapsed))
		}
	})
	if err != nil {
		return err
	}
	if r.Output != "" {
		fmt.Fprintln(w, r.Output)
	}
	if p.ReadOnly() {
		fmt.Fprintln(w, t("Preview complete.", "演练完成。"))
	} else {
		fmt.Fprintln(w, t("Operation complete.", "执行完成。"))
	}
	for _, step := range kernelRebootSteps(o, r, o.Lang) {
		fmt.Fprintln(w, step)
	}
	if deployops.IsRole(o.Command) {
		if deployops.HasConsole(o.Command) {
			fmt.Fprintf(w, "Web console  %s\n%s  %s\n", p.Options.Origin, t("Administrator", "管理员账号"), o.User)
			if r.Password != "" {
				fmt.Fprintf(w, "%s  %s\n", t("Password", "管理员密码"), r.Password)
			}
		}
		fmt.Fprintln(w, "sudo deepfork-deploy pair")
		if h.KVM && h.Mode() != "CoW 2MB PMD" {
			fmt.Fprintln(w, "sudo deepfork-deploy kernel")
		}
	}
	return nil
}

// kernelRebootSteps is shown only after a successful one-shot install.
func kernelRebootSteps(o deployops.Options, r deployops.Result, lang string) []string {
	if o.Command != "kernel" || !o.Apply || o.Dry || o.Rollback || o.Verify || o.Promote {
		return nil
	}
	release := r.Host.ArmedKernel
	if release == "" {
		release = deployops.KernelRelease
		if o.Deb != "" {
			// An explicit package may contain the legacy canary.
			release = deployops.T(lang, "The selected kernel", "所选")
		}
	}
	return []string{
		fmt.Sprintf(deployops.T(lang, "%s is installed and armed for the next boot. Run:", "%s 内核已安装并设好单次试启动。请立即手动执行："), release),
		"sudo reboot",
		deployops.T(lang, "After rebooting, run sudo deepfork-deploy kernel to verify and promote it (another reboot automatically falls back to your stock kernel).", "重启重新登录后，再运行 sudo deepfork-deploy kernel 选择「验证当前启动」并「设为默认内核」（若试启动失败，再次重启将自动回退原内核）。"),
	}
}

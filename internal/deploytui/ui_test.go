package deploytui

import (
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/deployops"
)

func capable() deployops.Host {
	return deployops.Host{IP: "10.0.0.9", KVM: true, Cgroup: true, FreeDisk: 16, FreeRAM: 4096}
}
func TestRightBorderUsesTerminalCells(t *testing.T) {
	p := Palette{24}
	for _, w := range []int{18, 47, 92} {
		for _, line := range p.card(w, "宿主机 Host", "环境", []string{"中文 / ＡＢ / e\u0301", p.paint(rose, "❯ 仅算力节点 Worker ⚙", true), strings.Repeat("中国Ａ", 50)}) {
			if n := Width(line); n != w {
				t.Fatalf("width %d, want %d: %q", n, w, line)
			}
			body := ansi.ReplaceAllString(line, "")
			r := []rune(body)
			if Width(string(r[:len(r)-1])) != w-1 {
				t.Fatalf("border shifted: %s", body)
			}
		}
	}
	if Width("中Ａe\u0301文") != 7 {
		t.Fatal("incorrect CJK, fullwidth or combining width")
	}
}
func TestRoutingAndNavigation(t *testing.T) {
	o := deployops.Defaults()
	h := capable()
	m := New(o, h)
	if m.View != roleView || m.Cursor != 0 {
		t.Fatal(m.View, m.Cursor)
	}
	h.Role = deployops.All
	if New(o, h).View != dashView {
		t.Fatal("legacy installed host must enter dashboard")
	}
	h.KVM = false
	h.Role = ""
	noKVM := New(o, h)
	if noKVM.Cursor != 1 {
		t.Fatal(noKVM.Cursor)
	}
	noKVM.Key("up")
	noKVM.Key("enter")
	if noKVM.View != roleView || noKVM.Notice == "" {
		t.Fatal("KVM requirement")
	}
	m.Key("enter")
	m.Cursor = 1
	m.Key("enter")
	m.Key("clear")
	for _, r := range "管理员" {
		m.Key(string(r))
	}
	m.Key("enter")
	m.Cursor = 2
	m.Key("enter")
	for _, r := range "Example-S3cret" {
		m.Key(string(r))
	}
	if strings.Contains(m.Render(100, 32, Palette{}), "Example-S3cret") {
		t.Fatal("masked input leaked")
	}
	m.Key("enter")
	m.Key("a")
	m.Cursor = len(m.fields()) - 1
	m.Key("enter")
	if m.View != reviewView {
		t.Fatal(m.Notice)
	}
	m.Key("esc")
	if m.View != formView || !m.Advanced || m.O.User != "管理员" || m.O.Password != "Example-S3cret" {
		t.Fatal("back lost fields or toggle")
	}
	m.Key("esc")
	m.Key("enter")
	if m.O.User != "管理员" {
		t.Fatal("role navigation lost input")
	}
}
func TestRenderSizesAndColor(t *testing.T) {
	o := deployops.Defaults()
	o.Lang = "zh"
	m := New(o, capable())
	for _, size := range [][2]int{{100, 32}, {80, 24}, {44, 16}} {
		for _, view := range []string{roleView, formView, dashView, kernelView, pairView, doctorView} {
			m.View = view
			m.Form = deployops.All
			m.Advanced = true
			frame := m.Render(size[0], size[1], Palette{256})
			for _, line := range strings.Split(frame, "\r\n") {
				if Width(line) > size[0] {
					t.Fatal(size, view, line)
				}
			}
			if strings.Count(frame, "\r\n") >= size[1] {
				t.Fatal("frame overflows screen", view, size)
			}
		}
	}
	t.Setenv("NO_COLOR", "1")
	if s := m.Render(100, 32, Colors()); strings.Contains(s, "\x1b") {
		t.Fatal("NO_COLOR")
	}
}

func TestExpandedSettingsFit100x32(t *testing.T) {
	for _, lang := range []string{"zh", "en"} {
		o := deployops.Defaults()
		o.Lang = lang
		m := New(o, capable())
		m.Key("enter")
		m.Key("a")
		lines := strings.Split(m.Render(100, 32, Palette{}), "\r\n")
		header, bottom, review, footer := -1, -1, -1, -1
		for i, l := range lines {
			switch {
			case strings.Contains(l, m.t("Advanced settings", "高级设置")):
				header = i
			case header >= 0 && strings.Contains(l, "╰") && strings.Contains(l, "╯"):
				bottom = i
			case strings.Contains(l, m.t("Review plan", "确认执行计划")) && strings.Contains(l, "→"):
				review = i
			case strings.Contains(l, "Esc"):
				footer = i
			}
		}
		if header < 0 || bottom <= header || review <= bottom || footer <= review || footer >= 32 {
			t.Fatalf("%s: incomplete expanded form\n%s", lang, strings.Join(lines, "\n"))
		}
	}
}

func TestKernelShortcutsAndProgressAt100x32(t *testing.T) {
	for _, lang := range []string{"en", "zh"} {
		o := deployops.Defaults()
		o.Lang = lang
		m := New(o, capable())
		check := func(wants ...string) {
			t.Helper()
			frame := m.Render(100, 32, Palette{256})
			lines := strings.Split(frame, "\r\n")
			if len(lines) > 32 {
				t.Fatal("overflow", m.View)
			}
			for _, l := range lines {
				if Width(l) > 100 {
					t.Fatalf("overflow in %s: %s", m.View, l)
				}
			}
			frame = ansi.ReplaceAllString(frame, "")
			for _, want := range wants {
				if !strings.Contains(frame, want) {
					t.Fatalf("%s missing %q\n%s", m.View, want, frame)
				}
			}
		}
		check("Kernel CoW", "6.18.65", "Worker Node")
		m.Key("K")
		if m.View != kernelView {
			t.Fatal(m.View)
		}
		check(m.t("Auto-download", "自动下载"))
		m.Key("enter")
		check("GitHub Release")
		m.Key("enter") // Both optional fields are blank; review is already focused.
		if m.View != reviewView || !m.Plan.Options.Apply || m.Plan.Options.Deb != "" {
			t.Fatal(m.View, m.Notice)
		}
		m = New(o, capable())
		m.Key("enter")
		m.Key("enter")
		if result := m.Key("enter"); result != "run" {
			t.Fatal(result, m.Notice)
		}
		m.Events[0] = deployops.Event{Done: true}
		m.Events[1] = deployops.Event{Index: 1, Progress: deployops.Progress{Phase: "Downloading package", Bytes: 378 << 20, Total: 899 << 20, BytesPerSecond: 2.4 * (1 << 20)}}
		check("1/6", "Downloading package", "████████░░░░░░░░░░░░", "42% · 378 / 899 MiB · 2.4 MiB/s · ETA 03:38")
		m.View = doneView
		m.H.Role = deployops.All
		check(m.t("Press K", "按 K"), "6.18.65", m.t("Web console", "Web 控制台"))
		m.Key("k")
		if m.View != kernelView || m.Cursor != 0 {
			t.Fatal(m.View, m.Cursor)
		}
		m.Key("esc")
		check("(kernel)", m.t("stock kernel → upgrade", "原生内核 → 可升级"))
		m.H.ABI, m.H.Features, m.H.Kernel = "abi_id=smolvm_cow_v1\nsyscall_nr=500", "pmd_2mb=1", "6.18.65-smolvm-cow-pmd-ksm"
		check(m.t("PMD CoW ready", "PMD CoW 已就绪"))
		m.View = doneView
		m.Key("k")
		if m.View != doneView {
			t.Fatal("shortcut offered on PMD kernel")
		}
		m = New(o, deployops.Host{})
		m.Key("k")
		if m.View != roleView {
			t.Fatal("shortcut offered without KVM")
		}
	}
}

func TestPlainProgressMilestones(t *testing.T) {
	start := time.Now()
	var out strings.Builder
	var log progressLog
	p := deployops.Progress{Phase: "Download", Total: 1000, BytesPerSecond: 50}
	for n := range 1001 {
		p.Bytes = int64(n)
		p.Complete = n == 1000
		log.write(&out, p, start.Add(time.Duration(n)*time.Millisecond))
	}
	if lines := strings.Count(out.String(), "\n"); lines != 11 {
		t.Fatalf("%d lines: %s", lines, out.String())
	}
	out.Reset()
	p = deployops.Progress{Phase: "Chunked", Total: -1, BytesPerSecond: 12}
	for n := range 8 {
		p.Bytes = int64(n) * 12
		p.Complete = n == 7
		log.write(&out, p, start.Add(time.Duration(n)*time.Second))
	}
	if lines := strings.Count(out.String(), "\n"); lines != 3 || strings.ContainsAny(out.String(), "%\r\x1b") || !strings.Contains(out.String(), "84 B") || strings.Contains(out.String(), "ETA") {
		t.Fatal(out.String())
	}
}

func TestKernelRebootGuidance(t *testing.T) {
	for _, lang := range []string{"en", "zh"} {
		o := deployops.Defaults()
		o.Command, o.Lang = "kernel", lang
		h := deployops.Host{Kernel: "6.8.0-151-generic", ArmedKernel: deployops.KernelRelease}
		m := New(o, h)
		menu := m.Render(100, 32, Palette{})
		hint := m.t("Reboot into 6.18.65 first", "需先重启进入 6.18.65")
		if strings.Count(menu, hint) != 2 || !strings.Contains(menu, "sudo reboot") {
			t.Fatal(menu)
		}
		for _, host := range []deployops.Host{{Kernel: h.Kernel}, {Kernel: deployops.KernelRelease, ArmedKernel: h.ArmedKernel}} {
			if frame := New(o, host).Render(100, 32, Palette{}); strings.Contains(frame, "sudo reboot") {
				t.Fatal(frame)
			}
		}
		m.Key("enter")
		m.Key("enter")
		m.Key("enter")
		m.View = doneView
		m.Result = deployops.Result{Host: h, Output: strings.Repeat("installation log\n", 100)}
		for _, size := range [][2]int{{80, 24}, {44, 16}} {
			frame := m.Render(size[0], size[1], Palette{})
			if !strings.Contains(frame, "sudo reboot") || !strings.Contains(frame, deployops.KernelRelease) {
				t.Fatal(frame)
			}
		}
		for _, other := range []deployops.Options{
			{Command: "kernel", Dry: true}, {Command: "kernel", Verify: true},
			{Command: "kernel", Apply: true, Promote: true}, {Command: "kernel", Apply: true, Rollback: true},
		} {
			if steps := kernelRebootSteps(other, m.Result, lang); steps != nil {
				t.Fatal(other, steps)
			}
		}
	}
}

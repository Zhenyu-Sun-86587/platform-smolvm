package deploytui

import (
	"strings"
	"testing"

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

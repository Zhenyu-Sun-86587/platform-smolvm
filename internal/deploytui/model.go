package deploytui

import (
	"errors"
	"strconv"
	"strings"

	"sandbox-platform/internal/deployops"
)

const (
	roleView   = "role"
	formView   = "form"
	reviewView = "review"
	runView    = "progress"
	doneView   = "done"
	dashView   = "dashboard"
	doctorView = "doctor"
	pairView   = "pair"
	kernelView = "kernel"
)

type Model struct {
	O                        deployops.Options
	H                        deployops.Host
	View, From, Form, Notice string
	Cursor                   int
	Advanced, Editing        bool
	Buffer                   []rune
	Pos                      int
	Plan                     deployops.Plan
	Events                   []deployops.Event
	Result                   deployops.Result
	Err                      error
	Checks                   []deployops.Check
	Frame, Scroll            int
}

var roles = []string{deployops.All, deployops.Control, deployops.Worker}
var actions = []string{"upgrade", "pair", "kernel", "doctor", "uninstall"}

func New(o deployops.Options, h deployops.Host) *Model {
	m := &Model{O: o, H: h}
	if m.O.Origin == "" {
		m.O.Origin = h.IP
		if u, e := deployops.Address(h.IP, o.Listen); e == nil {
			m.O.Origin = strings.TrimPrefix(u, "https://")
		}
	}
	switch o.Command {
	case "":
		if deployops.IsRole(h.Pending) {
			m.openForm(h.Pending)
		} else if h.Role != "" {
			m.View = dashView
		} else {
			m.role()
		}
	case "status":
		m.View = dashView
	case "doctor":
		m.View = doctorView
	case "pair":
		m.View = pairView
	case "kernel":
		if o.Promote || o.Rollback || o.Verify || o.Apply || o.Deb != "" {
			m.openForm("kernel")
			m.review("kernel")
		} else {
			m.View = kernelView
		}
	default:
		m.openForm(o.Command)
	}
	return m
}
func (m *Model) t(en, zh string) string { return deployops.T(m.O.Lang, en, zh) }
func (m *Model) kernelShortcut() bool {
	return m.H.KVM && m.H.Mode() == "Stock" && (m.View == roleView ||
		m.View == doneView && m.Err == nil && deployops.IsRole(m.Plan.Options.Command))
}
func (m *Model) role() {
	m.O.Command = ""
	m.View = roleView
	m.Cursor = 0
	if m.H.Recommend() == deployops.Control {
		m.Cursor = 1
	}
}
func (m *Model) openForm(cmd string) {
	m.O.Command = cmd
	if cmd == "upgrade" && !m.O.TagExplicit && m.O.Artifacts == "" {
		m.O.Tag = "latest"
	}
	m.Form = cmd
	m.View = formView
	m.Editing = false
	m.Advanced = false
	m.Cursor = len(m.fields()) - 1
}
func (m *Model) review(cmd string) bool {
	m.O.Command = cmd
	p, err := deployops.BuildPlan(m.O, m.H)
	if err != nil {
		m.Notice = err.Error()
		return false
	}
	m.Plan = p
	m.Form = cmd
	m.View = reviewView
	m.Cursor = 0
	m.Scroll = 0
	return true
}

type field struct {
	name, kind, value string
	save              func(string) error
}

func (m *Model) fields() []field {
	o := &m.O
	t := m.t
	var f []field
	str := func(en, zh string, ptr *string) {
		f = append(f, field{t(en, zh), "text", *ptr, func(s string) error { *ptr = s; return nil }})
	}
	// Related numeric settings share a row and are committed together.
	numbers := func(en, zh string, ptrs ...*int) {
		var values []string
		for _, ptr := range ptrs {
			values = append(values, strconv.Itoa(*ptr))
		}
		f = append(f, field{t(en, zh), "text", strings.Join(values, " / "), func(s string) error {
			parts := strings.FieldsFunc(s, func(r rune) bool { return r == '/' || r == ' ' || r == ',' })
			if len(parts) != len(ptrs) {
				return errors.New(t("Separate the values with /", "使用 / 分隔数值"))
			}
			ns := make([]int, len(ptrs))
			for i, v := range parts {
				n, err := strconv.Atoi(v)
				if err != nil || n < 1 {
					return errors.New(t("Enter positive integers", "请输入正整数"))
				}
				ns[i] = n
			}
			for i, ptr := range ptrs {
				*ptr = ns[i]
			}
			return nil
		}})
	}
	toggle := func(en, zh string, ptr *bool) {
		value := t("OFF", "关")
		if *ptr {
			value = t("ON", "开")
		}
		f = append(f, field{t(en, zh), "toggle", value, func(string) error { *ptr = !*ptr; return nil }})
	}
	if deployops.IsRole(m.Form) {
		if deployops.HasConsole(m.Form) {
			str("Access address", "访问地址", &o.Origin)
			str("Admin username", "管理员账号", &o.User)
			f = append(f, field{t("Admin password", "管理员密码"), "password", o.Password, func(s string) error {
				if err := deployops.CheckPassword(s); err != nil {
					return errors.New(t(err.Error(), "密码至少 8 位，留空可自动生成"))
				}
				o.Password = s
				return nil
			}})
		}
		f = append(f, field{t("Advanced options", "高级选项"), "advanced", "", nil})
		if m.Advanced {
			if deployops.HasConsole(m.Form) {
				str("TLS certificate", "TLS 证书", &o.Cert)
				str("TLS private key", "TLS 私钥", &o.Key)
			}
			if deployops.HasWorker(m.Form) {
				toggle("Debian warm pool", "Debian 预热池", &o.Warm)
				numbers("Pool size · vCPU / MiB", "预热规格 · vCPU / MiB", &o.WarmCPU, &o.WarmMem)
				numbers("Ceilings · CPU/RAM/disk", "超分上限 · CPU/内存/磁盘", &o.CPU, &o.Mem, &o.Storage)
				toggle("2 MiB huge pages", "2 MiB 大页内存", &o.Huge)
				toggle("Pressure-triggered KSM", "压力触发可信 KSM", &o.KSM)
			}
			str("Artifact directory", "本地产物目录", &o.Artifacts)
			str("Release tag", "发布版本", &o.Tag)
			str("Data directory", "持久化目录", &o.Data)
		}
	} else {
		switch m.Form {
		case "pair-export":
			str("Worker ID", "节点 ID", &o.WorkerID)
			str("Worker endpoint", "节点地址", &o.Endpoint)
			str("Bundle output", "配对包路径", &o.Bundle)
			if m.From == "ssh" {
				str("SSH target", "SSH 目标", &o.SSH)
			}
		case "pair-import":
			str("Pairing bundle", "配对包", &o.Bundle)
			str("Receipt output", "回执路径", &o.Receipt)
		case "pair-bind":
			str("Worker receipt", "节点回执", &o.Receipt)
		case "upgrade":
			str("Release tag", "发布版本", &o.Tag)
			str("Artifact directory", "本地产物目录", &o.Artifacts)
		case "kernel":
			if !o.Rollback && !o.Promote && !o.Verify {
				str("Trusted kernel .deb", "本地内核 .deb", &o.Deb)
			}
			str("Stock kernel release", "回退内核版本", &o.Stock)
		case "uninstall":
			toggle("Delete data and configuration", "同时删除数据与配置", &o.Purge)
		}
	}
	return append(f, field{name: t("Review plan", "确认执行计划"), kind: "continue"})
}
func (m *Model) size() int {
	switch m.View {
	case roleView:
		return len(roles)
	case dashView:
		return len(actions)
	case pairView, kernelView:
		return 4
	case formView:
		return len(m.fields())
	}
	return 1
}
func (m *Model) back() string {
	m.Notice = ""
	m.Scroll = 0
	switch m.View {
	case formView:
		switch {
		case deployops.IsRole(m.Form):
			m.role()
			for i, r := range roles {
				if r == m.Form {
					m.Cursor = i
				}
			}
		case strings.HasPrefix(m.Form, "pair-"):
			m.View = pairView
			m.Cursor = 0
		case m.Form == "kernel":
			m.View = kernelView
			m.Cursor = 0
		default:
			m.View = dashView
			m.Cursor = 0
		}
	case reviewView:
		m.View = formView
		m.Cursor = len(m.fields()) - 1
	case doctorView, pairView, kernelView, doneView:
		if m.H.Role != "" {
			m.View = dashView
			m.Cursor = 0
			m.Err = nil
		} else if m.View == doneView {
			return "quit"
		} else {
			m.role()
		}
	case roleView, dashView:
		return "quit"
	}
	return ""
}
func (m *Model) Key(key string) string {
	if key == "ctrl-c" {
		return "quit"
	}
	if m.Editing {
		switch key {
		case "esc":
			m.Editing = false
			m.Notice = ""
		case "enter":
			f := m.fields()[m.Cursor]
			if err := f.save(string(m.Buffer)); err != nil {
				m.Notice = err.Error()
			} else {
				m.Editing = false
				m.Notice = ""
			}
		case "backspace":
			if m.Pos > 0 {
				m.Buffer = append(m.Buffer[:m.Pos-1], m.Buffer[m.Pos:]...)
				m.Pos--
			}
		case "delete":
			if m.Pos < len(m.Buffer) {
				m.Buffer = append(m.Buffer[:m.Pos], m.Buffer[m.Pos+1:]...)
			}
		case "clear":
			m.Buffer = nil
			m.Pos = 0
		case "home":
			m.Pos = 0
		case "end":
			m.Pos = len(m.Buffer)
		case "left":
			m.Pos = max(0, m.Pos-1)
		case "right":
			m.Pos = min(len(m.Buffer), m.Pos+1)
		default:
			if r := []rune(key); len(r) == 1 && r[0] >= ' ' {
				m.Buffer = append(m.Buffer, 0)
				copy(m.Buffer[m.Pos+1:], m.Buffer[m.Pos:])
				m.Buffer[m.Pos] = r[0]
				m.Pos++
			}
		}
		return ""
	}
	if key == "tab" || key == "l" || key == "L" {
		if m.O.Lang == "zh" {
			m.O.Lang = "en"
		} else {
			m.O.Lang = "zh"
		}
		if m.View == reviewView {
			p, e := deployops.BuildPlan(m.O, m.H)
			if e == nil {
				m.Plan = p
			}
		}
		return ""
	}
	if key == "q" {
		return "quit"
	}
	if key == "esc" {
		return m.back()
	}
	if key == "up" || key == "down" {
		d := 1
		if key == "up" {
			d = -1
		}
		if m.View == reviewView || m.View == doctorView || m.View == doneView {
			m.Scroll = max(0, m.Scroll+d)
			return ""
		}
		m.Cursor = (m.Cursor + d + m.size()) % m.size()
		m.Notice = ""
		return ""
	}
	if (key == "a" || key == "A") && m.View == formView && deployops.IsRole(m.Form) {
		m.Advanced = !m.Advanced
		for i, f := range m.fields() {
			if f.kind == "advanced" {
				m.Cursor = i
				break
			}
		}
		return ""
	}
	if (key == "k" || key == "K") && m.kernelShortcut() {
		m.Cursor, m.Scroll = 0, 0
		m.View, m.Notice = kernelView, ""
		return ""
	}
	if key != "enter" && key != " " {
		return ""
	}
	switch m.View {
	case roleView:
		cmd := roles[m.Cursor]
		if deployops.HasWorker(cmd) && (!m.H.KVM || !m.H.Cgroup) && !m.O.Dry {
			m.Notice = m.t("Worker roles require accessible KVM and cgroup v2.", "计算节点需要可读写的 KVM 与 cgroup v2。")
			return ""
		}
		m.openForm(cmd)
	case formView:
		f := m.fields()[m.Cursor]
		switch f.kind {
		case "continue":
			if m.Form == "pair-export" && m.From == "ssh" && m.O.SSH == "" {
				m.Notice = m.t("Enter the SSH target.", "请输入 SSH 目标。")
				break
			}
			m.review(m.Form)
		case "advanced":
			m.Advanced = !m.Advanced
		case "toggle":
			f.save("")
		default:
			m.Editing = true
			m.Buffer = []rune(f.value)
			m.Pos = len(m.Buffer)
			m.Notice = ""
		}
	case dashView:
		action := actions[m.Cursor]
		m.Cursor = 0
		switch action {
		case "pair":
			m.View = pairView
		case "kernel":
			m.View = kernelView
		case "doctor":
			m.View = doctorView
			return "doctor"
		default:
			m.openForm(action)
		}
	case pairView:
		m.From = ""
		m.O.SSH = ""
		choice := []string{"pair-export", "pair-export", "pair-import", "pair-bind"}[m.Cursor]
		if m.Cursor == 0 {
			m.From = "ssh"
		}
		m.openForm(choice)
	case kernelView:
		m.O.Verify = m.Cursor == 1
		m.O.Promote = m.Cursor == 2
		m.O.Rollback = m.Cursor == 3
		if m.Cursor != 0 {
			m.O.Deb = ""
		}
		m.O.Apply = !m.O.Verify && !m.O.Dry
		m.openForm("kernel")
	case reviewView:
		m.Events = make([]deployops.Event, len(m.Plan.Steps))
		for i := range m.Events {
			m.Events[i].Index = -1
		}
		m.Err = nil
		m.Result = deployops.Result{}
		m.View = runView
		m.Scroll = 0
		return "run"
	case doneView, doctorView:
		return m.back()
	}
	return ""
}
func (m *Model) actionName(cmd string) string {
	switch cmd {
	case "upgrade":
		return m.t("Upgrade release", "升级版本")
	case "pair":
		return m.t("Pair a worker", "多节点配对")
	case "kernel":
		return m.t("Kernel acceleration", "内核加速")
	case "doctor":
		return m.t("Host doctor", "环境体检")
	case "uninstall":
		return m.t("Uninstall", "卸载服务")
	case "pair-export":
		return m.t("Issue pairing bundle", "签发配对包")
	case "pair-import":
		return m.t("Import pairing bundle", "导入配对包")
	case "pair-bind":
		return m.t("Bind worker receipt", "绑定节点回执")
	}
	return deployops.RoleName(cmd, m.O.Lang)
}
func (m *Model) summaryPassword() string {
	if m.O.Dry {
		if m.O.Password != "" {
			return m.t("Provided · hidden in preview", "已提供 · 演练中隐藏")
		}
		return m.t("Generated on apply", "执行部署时自动生成")
	}
	return m.Result.Password
}

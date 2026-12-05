package deploytui

import (
	"fmt"
	"strings"
	"time"

	"sandbox-platform/internal/brand"
	"sandbox-platform/internal/deployops"
)

type screen struct {
	*Model
	p     Palette
	w     int
	rows  []string
	focus int
}

func (s *screen) dim(v string) string    { return s.p.paint(muted, v, false) }
func (s *screen) bright(v string) string { return s.p.paint(white, v, true) }
func (s *screen) accent(v string) string { return s.p.paint(rose, v, true) }
func (s *screen) good(v string) string   { return s.p.paint(green, v, false) }
func (s *screen) warn(v string) string   { return s.p.paint(amber, v, false) }
func (s *screen) box(title, tag string, rows []string) {
	s.rows = append(s.rows, s.p.card(s.w, title, tag, rows)...)
}
func (s *screen) section(title string) { s.rows = append(s.rows, "", s.bright(title)) }
func (s *screen) facts(label, value string) string {
	return s.dim(label) + "  " + s.bright(clean(value))
}
func (s *screen) columns(a, b string) string { half := (s.w - 6) / 2; return pad(a, half) + b }
func (s *screen) state(ok bool, yes, no string) string {
	if ok {
		return s.good("● " + yes)
	}
	return s.warn("○ " + no)
}
func (s *screen) host() {
	h := s.H
	t := s.t
	mem := fmt.Sprintf("%.1f / %.1f GiB", float64(h.FreeRAM)/1024, float64(h.RAM)/1024)
	disk := fmt.Sprintf("%d GiB · %s", h.FreeDisk, h.FS)
	thp := "—"
	for _, p := range strings.Fields(h.THP) {
		if strings.HasPrefix(p, "[") {
			thp = strings.Trim(p, "[]")
		}
	}
	rows := []string{
		s.columns(s.facts(t("Host", "主机"), h.Name), s.facts("IPv4", h.IP)),
		s.facts("CPU", fmt.Sprintf("%d vCPU", h.CPUs)) + "  " + s.dim(clean(h.Model)),
		s.columns(s.facts(t("RAM free / total", "可用 / 总内存"), mem), s.facts(t("Free disk", "可用磁盘"), disk)),
		s.columns(s.facts("Kernel", h.Kernel), s.facts(t("Fork engine", "内存引擎"), h.Mode())),
		"",
		s.columns("KVM  "+s.state(h.KVM, t("ready", "就绪"), t("unavailable", "不可用")), "cgroup v2  "+s.state(h.Cgroup, t("ready", "就绪"), t("unavailable", "不可用"))),
		s.columns(s.facts("THP", thp), s.facts("KSM run", or(h.KSM, "—"))),
	}
	s.box(t("Host environment", "宿主机环境"), "HOST", rows)
}
func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
func (s *screen) option(idx int, label, detail, tag string) []string {
	cursor := "  "
	if idx == s.Cursor {
		cursor = s.accent("❯ ")
		label = s.bright(label)
	} else {
		label = s.p.paint(white, label, false)
	}
	r := []string{cursor + label}
	if tag != "" {
		r[0] += "   " + tag
	}
	if detail != "" {
		r = append(r, "  "+s.dim(detail))
	}
	return r
}
func (s *screen) roleBody() {
	t := s.t
	s.host()
	s.section(t("Choose a deployment role", "选择部署形态"))
	s.rows = append(s.rows, "")
	names := []string{t("All-in-One", "一体机  All-in-One"), t("Control Plane", "仅控制面  Control Plane"), t("Worker Node", "仅算力节点  Worker Node")}
	details := []string{t("Console, API and a local KVM worker on this host.", "在本机部署控制台、API 与 KVM 计算节点。"), t("Web console, API and mTLS authority. Pair workers later.", "Web 控制台、API 与 mTLS CA，可在安装后配对远程节点。"), t("KVM runtime and node gateway. Pair with a controller later.", "部署 KVM 运行时与节点网关，安装完成后再配对控制面。")}
	for i, role := range roles {
		tag := ""
		if role == s.H.Recommend() {
			tag = s.good(t("● Recommended", "● 推荐"))
			if role == deployops.All {
				tag += s.dim(t(" · best first install", " · 最佳开箱体验"))
			}
		}
		if deployops.HasWorker(role) && !s.H.KVM {
			tag = s.warn(t("○ KVM unavailable", "○ KVM 不可用"))
		}
		if s.Cursor == i {
			s.focus = len(s.rows)
		}
		s.rows = append(s.rows, s.option(i, names[i], details[i], tag)...)
		s.rows = append(s.rows, "")
	}
}
func (s *screen) pills(role string, preview bool) string {
	var parts []string
	for _, sv := range s.H.Services {
		wanted := sv.Name == "platformd" && deployops.HasConsole(role) || (sv.Name == "resourced" || sv.Name == "serve") && deployops.HasWorker(role) || sv.Name == "sandbox-node" && (role == deployops.Worker || sv.State == "active")
		if !wanted {
			continue
		}
		if preview {
			parts = append(parts, s.dim("○ "+sv.Name))
		} else if sv.State == "active" {
			parts = append(parts, s.good("● "+sv.Name)+s.dim(" active"))
		} else if sv.State == "absent" && sv.Name == "sandbox-node" {
			parts = append(parts, s.dim("○ "+sv.Name+" · "+s.t("awaiting pair", "待配对")))
		} else {
			parts = append(parts, s.warn("○ "+sv.Name+" "+sv.State))
		}
	}
	return strings.Join(parts, "   ")
}
func (s *screen) kernelStatus() string {
	switch s.H.Mode() {
	case "CoW 2MB PMD":
		return s.t("Current: ", "当前：") + s.H.Kernel + s.t(" · PMD CoW ready", " · PMD CoW 已就绪")
	case "Stock":
		if !s.H.KVM {
			return s.t("Stock kernel · KVM unavailable", "原生内核 · KVM 不可用")
		}
		return s.t("Current: stock kernel → upgrade to 6.18.65 PMD CoW", "当前：原生内核 → 可升级 6.18.65 PMD CoW")
	default:
		return s.t("Current: CoW v1 → upgrade to 6.18.65 PMD CoW", "当前：CoW v1 → 可升级 6.18.65 PMD CoW")
	}
}
func (s *screen) dashboard() {
	h := s.H
	t := s.t
	sha := h.SHA
	if len(sha) > 12 {
		sha = sha[:12]
	}
	version := or(h.Version, t("unversioned", "未标注版本"))
	high := s.warn("MemoryHigh=" + or(h.MemoryHigh, "—"))
	if h.MemoryHigh == "infinity" {
		high = s.good("✓ MemoryHigh=infinity")
	}
	rows := []string{s.columns(s.facts(t("Role", "部署形态"), deployops.RoleName(h.Role, s.O.Lang)), s.facts("Host", h.Name)),
		s.columns(s.facts(t("Release", "版本"), version), s.facts("SHA-256", or(sha, "—"))),
		s.facts(t("Endpoint", "控制台"), or(h.Origin, "—")), "",
		s.pills(h.Role, false), s.columns(s.dim(clean(h.Kernel))+"  "+s.bright(h.Mode()), high)}
	s.box(t("Live deployment", "部署状态"), t("LIVE", "实时"), rows)
	s.section(t("Operations", "运维操作"))
	s.rows = append(s.rows, "")
	details := []string{t("Stage binaries and verify service health", "更新程序与内嵌控制台，保留运行数据"), t("Connect workers via SSH or an mTLS bundle", "通过 SSH 或 mTLS 配对包接入算力节点"), s.kernelStatus(), t("Inspect KVM, networking, storage and policy", "检查虚拟化、网络、存储及内存策略"), t("Remove services and purge data by default (toggle to keep)", "移除服务并默认清理数据（可切换保留）")}
	for i, a := range actions {
		if i == s.Cursor {
			s.focus = len(s.rows)
		}
		label := s.actionName(a)
		if a == "kernel" {
			label += " (kernel)"
		}
		s.rows = append(s.rows, s.option(i, label, details[i], "")...)
	}
}
func (s *screen) formBody() {
	t := s.t
	f := s.fields()
	title := s.actionName(s.Form)
	if deployops.HasConsole(s.Form) {
		title = t("Access and administrator", "访问与账号")
	} else if s.Form == deployops.Worker {
		title = t("Worker setup", "算力节点设置")
	}
	var desc string
	switch s.Form {
	case deployops.All, deployops.Control:
		desc = t("Choose how to reach the console and sign in for the first time.", "设置控制台访问入口与首次登录凭据。")
	case deployops.Worker:
		desc = t("The runtime will be ready to pair after installation.", "安装运行时后，可随时与控制面配对。")
	case "uninstall":
		desc = t("Review the directories before confirming removal.", "确认卸载前请核对持久化目录与配置目录。")
	case "upgrade":
		desc = t("The existing database, certificates and settings stay in place.", "升级保留现有数据库、证书与配置。")
	case "kernel":
		desc = s.H.Kernel + "  ·  " + s.H.Mode()
		if !s.O.Verify && !s.O.Promote && !s.O.Rollback {
			desc = t("Leave .deb blank to download the verified GitHub Release package.", "本地 .deb 留空时自动从 GitHub Release 下载并校验内核包。")
		}
	default:
		desc = t("Pair the controller and worker using their installation credentials.", "使用安装凭据完成控制面与算力节点配对。")
	}
	if !s.Advanced {
		s.rows = append(s.rows, s.bright(title), s.dim(desc), "")
	}
	labelW := min(26, max(12, (s.w-6)/3))
	rows := []string{}
	group := title
	meta := ""
	if deployops.IsRole(s.Form) {
		meta = s.actionName(s.Form)
	}
	current := -1
	flush := func() {
		if len(rows) == 0 {
			return
		}
		if current >= 0 {
			s.focus = len(s.rows) + 1 + current
		}
		s.box(group, meta, rows)
		rows = nil
		current = -1
	}
	for i, field := range f {
		active := i == s.Cursor
		if field.kind == "advanced" || field.kind == "continue" {
			flush()
			s.rows = append(s.rows, "")
		}
		cursor := "  "
		if active {
			cursor = s.accent("❯ ")
		}
		switch field.kind {
		case "continue":
			if active {
				s.focus = len(s.rows)
			}
			s.rows = append(s.rows, cursor+s.accent(field.name+"  →"))
		case "advanced":
			if active {
				s.focus = len(s.rows)
			}
			arrow := "▸ "
			if s.Advanced {
				arrow = "▾ "
			}
			s.rows = append(s.rows, cursor+s.bright(arrow+field.name)+"   "+s.dim(t("Defaults are ready to use", "默认全部走最优值")))
			group = t("Advanced settings", "高级设置")
			meta = t("OPTIONAL", "可选")

		default:
			if active {
				current = len(rows)
			}
			val := clean(field.value)
			if field.kind == "password" {
				if val == "" {
					val = t("Generate on apply", "留空自动生成")
				} else {
					val = strings.Repeat("•", min(24, len([]rune(val))))
				}
			}
			if val == "" {
				val = t("automatic", "自动")
			}
			styled := s.p.paint(white, val, false)
			if field.kind == "toggle" {
				if val == t("ON", "开") {
					styled = s.good("● " + val)
				} else {
					styled = s.dim("○ " + val)
				}
			}
			if active && s.Editing {
				before, after := string(s.Buffer[:s.Pos]), string(s.Buffer[s.Pos:])
				if field.kind == "password" {
					before = strings.Repeat("•", s.Pos)
					after = strings.Repeat("•", len(s.Buffer)-s.Pos)
				}
				styled = s.bright(clean(before)) + s.accent("▏") + s.bright(clean(after))
			}
			rows = append(rows, cursor+pad(s.dim(field.name), labelW)+styled)
			if field.kind == "password" && (!s.Advanced || active) {
				rows = append(rows, "  "+s.dim(t("Leave blank for a strong random password, or enter 8+ characters.", "直接回车自动生成高强度随机密码，或手动输入 ≥8 位密码。")))
			}
			if field.name == t("2 MiB huge pages", "2 MiB 大页内存") {
				hint := t("Off by default. Toggle live in Web Settings → Advanced.", "默认关闭，装完可在 Web 设置 → 高级模式随时热开关。")
				if s.H.Mode() == "CoW 2MB PMD" {
					hint = t("6.18.65 PMD CoW detected · enabling is recommended.", "检测到 6.18.65 PMD CoW 内核，推荐开启。")
				}
				rows = append(rows, "  "+s.dim(hint))
			}
			if field.name == t("Pressure-triggered KSM", "压力触发可信 KSM") {
				rows = append(rows, "  "+s.dim(t("Native leaf dedup within one workspace. Toggle live in Web Settings.", "仅对单工作区 Native 叶页去重，可在 Web 设置中热开关。")))
			}
		}
	}
	flush()
}
func (s *screen) menuBody() {
	t := s.t
	kernel := s.View == kernelView
	title := s.actionName("pair")
	tag := "mTLS"
	lead := t("Choose the operation on this host.", "选择要在本机执行的操作。")
	items := []string{t("Pair over SSH", "SSH 一键配对"), t("Export a pairing bundle", "导出配对包"), t("Import a pairing bundle", "导入配对包"), t("Bind a worker receipt", "绑定节点回执")}
	hints := []string{t("Controller → worker → verified receipt", "控制面 → 节点 → 验证回执"), t("Issue a private mTLS bundle on the controller", "在控制面签发 mTLS 配对包"), t("Start the node gateway and write its receipt", "启动节点网关并生成回执"), t("Add the route and wait for the worker handshake", "接入路由并等待节点握手")}
	if kernel {
		title = s.actionName("kernel")
		tag = "6.18.65"
		lead = s.H.Kernel + " · " + s.H.Mode()
		items = []string{t("Auto-download and install 6.18.65 PMD CoW for one test boot", "自动下载并并行安装 6.18.65 PMD CoW 内核（单次试启动）"), t("Verify current boot", "验证当前启动"), t("Promote tested kernel", "将已验证内核设为默认"), t("Roll back to stock", "回退至原内核")}
		hints = []string{"grub-reboot · " + t("persistent stock fallback", "保留原内核默认回退项"), "Kernel ABI · PMD · GRUB", t("Requires a verified running canary", "需要验证正在运行的试用内核"), t("Restore the verified stock boot entry", "恢复已验证的原内核启动项")}
	}
	rows := []string{s.bright(lead)}
	if kernel && s.H.StockKernel() {
		hint := t("Reboot into 6.18.65 first", "需先重启进入 6.18.65")
		hints[1], hints[2] = hint, hint
		if release := s.H.ArmedKernel; release != "" {
			banner := fmt.Sprintf(t("%s is installed and armed for next boot. Run sudo reboot before verifying or promoting.", "已安装 %s 并设好下次试启动，请先执行 sudo reboot 重启进入新内核后再回来验证/设为默认。"), release)
			for _, line := range wrap(banner, s.w-6) {
				rows = append(rows, s.warn(line))
			}
		}
	}
	s.box(title, tag, rows)
	s.rows = append(s.rows, "")
	for i, item := range items {
		if i == s.Cursor {
			s.focus = len(s.rows)
		}
		s.rows = append(s.rows, s.option(i, item, hints[i], "")...)
		s.rows = append(s.rows, "")
	}
}
func (s *screen) reviewBody() {
	t := s.t
	o := s.Plan.Options
	s.rows = append(s.rows, s.bright(s.actionName(o.Command))+"   "+s.dim(t("Review before running", "执行前核对")), "")
	for _, step := range s.Plan.Steps {
		s.rows = append(s.rows, s.accent("○ ")+s.bright(step.Title))
		for _, d := range strings.Split(step.Detail, "\n") {
			s.rows = append(s.rows, "  "+s.dim(clean(d)))
		}
	}
	if o.Command == "uninstall" && o.Purge {
		s.rows = append(s.rows, s.p.paint(red, t("VM data, database, credentials and configuration will be deleted.", "将删除虚拟机数据、数据库、凭据与配置。"), true))
	}
	s.rows = append(s.rows, "")
	apply := t("Apply this plan", "确认执行")
	if s.Plan.ReadOnly() {
		apply = t("Run preview", "开始演练")
	} else if o.Command == "uninstall" {
		apply = t("Confirm uninstall", "确认卸载")
	}
	s.rows = append(s.rows, s.accent("❯ "+apply+"  ↵"))
}
func duration(d time.Duration) string {
	if d < time.Millisecond {
		return "<1 ms"
	}
	if d < time.Second {
		return fmt.Sprintf("%d ms", d.Milliseconds())
	}
	return d.Round(100 * time.Millisecond).String()
}
func (s *screen) overallProgress() string {
	complete := 0
	for _, ev := range s.Events {
		if ev.Done && ev.Err == nil {
			complete++
		}
	}
	total := len(s.Plan.Steps)
	return fmt.Sprintf("%s  [%s]  %d/%d", s.t("Progress", "进度"), s.accent(progressBar(complete, total, 14)), complete, total)
}

func (s *screen) transferRows(p deployops.Progress) []string {
	rows := []string{"   " + s.bright(clean(p.Phase))}
	metrics := transferStats(p)
	if metrics == "" {
		return rows
	}
	width := max(1, s.w-9)
	if p.Total > 0 {
		barWidth := min(20, width-2-Width(metrics))
		if barWidth >= 4 {
			return append(rows, "   "+s.accent(progressBar(percent(p), 100, barWidth))+"  "+metrics)
		}
		pct, rest, _ := strings.Cut(metrics, " · ")
		rows = append(rows, "   "+s.accent(progressBar(percent(p), 100, min(16, max(1, width-6))))+"  "+pct)
		metrics = rest
	}
	for _, line := range wrap(metrics, width) {
		rows = append(rows, "   "+line)
	}
	return rows
}
func (s *screen) progressBody() {
	t := s.t
	o := s.Plan.Options
	var rows []string
	spin := []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
	for i, step := range s.Plan.Steps {
		mark := s.dim("○")
		elapsed := ""
		if i < len(s.Events) {
			ev := s.Events[i]
			if ev.Index >= 0 {
				if ev.Done {
					mark = s.good("✓")
					elapsed = s.dim(duration(ev.Elapsed))
					if ev.Err != nil {
						mark = s.p.paint(red, "×", true)
					}
				} else {
					mark = s.accent(string(spin[s.Frame%len(spin)]))
				}
			}
		}
		rows = append(rows, spread(mark+"  "+step.Title, elapsed, s.w-6))
		if i < len(s.Events) && s.Events[i].Index >= 0 && !s.Events[i].Done {
			if p := s.Events[i].Progress; p.Phase != "" {
				rows = append(rows, s.transferRows(p)...)
			}
			s.focus = len(rows) // Account for the card's top border.
		}
	}
	if s.View == doneView && s.Err == nil {
		if steps := kernelRebootSteps(o, s.Result, s.O.Lang); steps != nil {
			var guidance []string
			for _, step := range steps {
				for _, line := range wrap(step, s.w-6) {
					guidance = append(guidance, s.warn(line))
				}
			}
			s.box(t("Next step · reboot", "下一步 · 手动重启"), "", guidance)
			s.rows = append(s.rows, "")
		}
	}
	s.box(t("Step progress", "执行进度"), s.actionName(o.Command), rows)
	if s.View != doneView {
		return
	}
	s.rows = append(s.rows, "")
	if s.Err != nil {
		lines := []string{}
		for _, line := range strings.Split(s.Err.Error(), "\n") {
			for _, v := range wrap(clean(line), s.w-6) {
				lines = append(lines, s.p.paint(red, v, false))
			}
		}
		s.box(t("Action needed", "需要处理"), "", lines)
		return
	}
	title := t("Deployment complete", "部署完成")
	if s.Plan.ReadOnly() {
		title = t("Preview complete", "演练完成")
	} else if !deployops.IsRole(o.Command) {
		title = t("Operation complete", "操作完成")
	}
	rows = nil
	if deployops.IsRole(o.Command) {
		if deployops.HasConsole(o.Command) {
			rows = append(rows, s.facts(t("Web console", "Web 控制台"), o.Origin), s.facts(t("Administrator", "管理员账号"), o.User), s.facts(t("Password", "管理员密码"), s.summaryPassword()), "")
		}
		state := t("Service health", "服务健康")
		if o.Dry {
			state = t("Planned services", "计划服务")
		}
		rows = append(rows, s.dim(state)+"   "+s.pills(o.Command, o.Dry), "", s.accent("→ ")+s.bright("sudo deepfork-deploy pair")+"  "+s.dim(t("Add a worker", "多节点扩展")))
	} else {
		for _, line := range strings.Split(s.Result.Output, "\n") {
			if line != "" {
				rows = append(rows, wrap(clean(line), s.w-6)...)
			}
		}
		if len(rows) == 0 {
			rows = append(rows, s.good("✓ ")+s.actionName(o.Command))
		}
	}
	s.box(title, func() string {
		if s.Plan.ReadOnly() {
			return "DRY RUN"
		}
		return "OK"
	}(), rows)
}
func wrap(s string, n int) []string {
	var out []string
	var b strings.Builder
	used := 0
	for _, r := range s {
		w := cell(r)
		if used+w > n {
			out = append(out, b.String())
			b.Reset()
			used = 0
		}
		b.WriteRune(r)
		used += w
	}
	return append(out, b.String())
}
func (s *screen) doctorBody() {
	var rows []string
	for _, c := range s.Checks {
		mark := s.good("✓ PASS")
		if c.State == "warn" {
			mark = s.warn("△ WARN")
		}
		if c.State == "fail" {
			mark = s.p.paint(red, "× FAIL", true)
		}
		rows = append(rows, mark+"   "+pad(c.Name, 19)+"  "+s.dim(clean(c.Detail)))
	}
	s.box(s.actionName("doctor"), s.H.Name, rows)
}
func (m *Model) Render(cols, height int, p Palette) string {
	margin := min(4, max(0, (cols-38)/2))
	w := max(8, min(100, cols-2*margin))
	margin = max(0, (cols-w)/2)
	s := screen{Model: m, p: p, w: w}
	t := m.t
	ops := m.View == dashView || m.View == pairView || m.View == kernelView || m.View == doctorView || (!deployops.IsRole(m.O.Command) && m.O.Command != "")
	context := t("Installer", "部署向导")
	if ops {
		context = t("Operations", "运维控制台")
	}
	mode := s.dim("SELF-HOST")
	if m.O.Dry {
		mode = s.warn("DRY RUN")
	}
	lang := "EN"
	if m.O.Lang == "zh" {
		lang = "中文"
	}
	top := []string{"", spread(p.badge(brand.Name)+s.dim("  /  ")+context, mode+s.dim("  ·  "+lang), w), ""}
	if !ops {
		labels := []string{t("Probe", "探测环境"), t("Role", "部署形态"), t("Account", "访问与账号"), t("Deploy", "确认执行")}
		if m.O.Command == deployops.Worker {
			labels[2] = t("Worker", "节点设置")
		}
		idx := 1
		if m.View == formView {
			idx = 2
		} else if m.View != roleView {
			idx = 3
		}
		var crumbs []string
		for i, label := range labels {
			v := fmt.Sprint(i+1) + " " + label
			if i == idx {
				v = s.accent(v)
			} else {
				v = s.dim(v)
			}
			crumbs = append(crumbs, v)
		}
		top = append(top, strings.Join(crumbs, s.dim("  ›  ")), "")
	}
	switch m.View {
	case roleView:
		s.roleBody()
	case dashView:
		s.dashboard()
	case formView:
		s.formBody()
	case reviewView:
		s.reviewBody()
	case pairView, kernelView:
		s.menuBody()
	case runView, doneView:
		top = append(top, s.overallProgress())
		s.progressBody()
	case doctorView:
		s.doctorBody()
	}
	footer := t("↑↓ Select   Enter Confirm   Esc Back   Tab Language   Ctrl+C Quit", "↑↓ 选择   Enter 确认   Esc 返回   Tab 语言   Ctrl+C 退出")
	if m.Editing {
		footer = t("Enter Save   Ctrl+U Clear   Esc Cancel", "Enter 保存   Ctrl+U 清空   Esc 取消编辑")
	} else if m.View == formView && deployops.IsRole(m.Form) {
		footer = t("↑↓ Select   Enter Edit / confirm   A Advanced   Esc Back   Tab Language", "↑↓ 选择   Enter 编辑 / 确认   A 高级选项   Esc 返回   Tab 语言")
	} else if m.View == runView {
		footer = t("Ctrl+C Cancel operation", "Ctrl+C 取消操作")
	}
	bottom := []string{s.p.paint(line, strings.Repeat("─", w), false), s.dim(footer)}
	if m.kernelShortcut() {
		action := t("K  Kernel acceleration (Kernel CoW · 6.18.65)", "K  内核加速（Kernel CoW · 6.18.65）")
		if m.View == doneView {
			action = t("Press K to install Kernel CoW 6.18.65", "按 K 立即进入 Kernel CoW 6.18.65 内核加速向导")
		}
		bottom = append([]string{s.accent(action)}, bottom...)
	}
	if m.Notice != "" {
		bottom = append([]string{s.warn(clean(m.Notice))}, bottom...)
	}
	available := max(1, height-len(top)-len(bottom)-1)
	offset := min(m.Scroll, max(0, len(s.rows)-available))
	if s.focus > offset+available-1 {
		offset = s.focus - available + 1
	}
	body := s.rows[min(offset, len(s.rows)):min(offset+available, len(s.rows))]
	lines := append(top, body...)
	for len(lines) < height-len(bottom)-1 {
		lines = append(lines, "")
	}
	lines = append(lines, bottom...)
	for i, v := range lines {
		if v != "" {
			lines[i] = strings.Repeat(" ", margin) + cut(v, w)
		}
	}
	return strings.Join(lines, "\r\n")
}

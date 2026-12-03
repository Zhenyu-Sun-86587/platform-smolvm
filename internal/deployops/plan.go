package deployops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type Step struct {
	Title, Detail, Remedy string
	action                func(*engine) error
}
type Plan struct {
	Options Options
	Host    Host
	Steps   []Step
}
type Event struct {
	Progress Progress
	Index    int
	Done     bool
	Elapsed  time.Duration
	Err      error
}
type Result struct {
	Password, Output string
	Host             Host
}

func BuildPlan(o Options, h Host) (Plan, error) {
	if IsRole(o.Command) && HasConsole(o.Command) && (h.Role == "" || h.Pending != "") && h.Origin != "" && exists(o.Etc+"/owner-password") {
		o.Origin = h.Origin
		o.User = fallback(read(o.Etc+"/owner-username"), "owner")
	}
	if IsRole(o.Command) && HasConsole(o.Command) && o.Origin == "" {
		o.Origin = h.IP
	}
	if o.Command == "upgrade" && !o.TagExplicit && o.Tag == DefaultTag && o.Artifacts == "" {
		o.Tag = "latest"
	}
	if err := o.Validate(); err != nil {
		return Plan{}, err
	}
	p := Plan{Options: o, Host: h}
	t := func(en, zh string) string { return T(o.Lang, en, zh) }
	add := func(en, zh, detail, remedy string, fn func(*engine) error) {
		p.Steps = append(p.Steps, Step{t(en, zh), detail, remedy, fn})
	}
	source := t("GitHub Release", "GitHub Release 发布包") + " · " + o.Repo + " @ " + o.Tag + " · SHA-256"
	if o.Artifacts != "" {
		source = t("Local artifacts directory", "本地产物目录") + " · " + o.Artifacts
	}
	artifactStep := func() {
		add("Resolve release artifacts", "校验发布产物", source, t("Check the release tag and checksum, or pass --artifacts-dir.", "检查发布版本与校验和，或指定 --artifacts-dir。"), (*engine).artifacts)
	}
	role := o.Command
	switch {
	case IsRole(role):
		artifactStep()
		add("Prepare host and service account", "准备目录与服务账号", o.Install+" · "+o.Etc+" · "+o.Data, t("Check root permissions, storage and the service account.", "检查 root 权限、磁盘与服务账号。"), (*engine).prepare)
		if HasWorker(role) {
			broker := fmt.Sprintf("MemoryHigh=infinity · vCPU=%d, mem=%d, storage=%d\n", o.CPU, o.Mem, o.Storage) + memoryEnv(o)
			add("Start KVM runtime and broker", "启动 KVM 运行时与资源服务", broker, t("Run doctor and inspect journalctl -u deepfork-resourced -u deepfork-serve.", "运行 doctor 并检查 journalctl -u deepfork-resourced -u deepfork-serve。"), (*engine).worker)
			add("Import Debian system template", "导入 Debian 系统模板", fallback(o.SystemImage, "system-debian.ext4 / system-debian.tar.gz")+" · RuntimeBundle/1", t("Check the Debian image and worker socket.", "检查 Debian 镜像与 worker socket。"), (*engine).importImage)
		}
		if HasConsole(role) {
			detail := o.Origin + " · " + o.User + " · " + fallback(o.Cert, t("automatic HTTPS", "自动 HTTPS"))
			if role == All {
				detail += fmt.Sprintf(" · warm pool=%t (%d vCPU / %d MiB) · admission ≤4×", o.Warm, o.WarmCPU, o.WarmMem)
			}
			add("Configure console and administrator", "配置控制台与管理员", detail, t("Check certificate paths, platform.yaml and platformd logs.", "检查证书路径、platform.yaml 与 platformd 日志。"), (*engine).console)
		}
		if role == Worker && o.Bundle != "" {
			add("Import supplied pairing bundle", "导入指定的配对包", o.Bundle, "Check the bundle issued by the control plane.", (*engine).pairImport)
		}
		add("Verify services and finish", "验证服务并完成部署", t("Check role services and record the release", "检查当前形态的服务并记录版本"), t("Run deepfork-deploy doctor and inspect systemctl status.", "运行 deepfork-deploy doctor 并检查 systemctl status。"), (*engine).finish)
	case role == "upgrade":
		if h.Role == "" {
			return p, errors.New(t("No installed services found to upgrade.", "未检测到可升级的安装。"))
		}
		artifactStep()
		add("Stage binaries and embedded web console", "预备二进制与内嵌控制台", o.Install+" · "+h.Role, t("Check free space and release contents.", "检查磁盘空间和发布包内容。"), (*engine).stageUpgrade)
		add("Stop services and switch release", "停止服务并切换版本", t("Keep data, database, TLS and operator settings", "保留数据、数据库、TLS 和运行配置"), t("Inspect service stop and start logs.", "检查服务启停日志。"), (*engine).switchUpgrade)
		add("Verify health and commit release", "验证健康状态并完成升级", t("Restore the previous release and migrated databases if health checks fail", "健康检查失败时恢复上一版本及迁移前的数据库"), t("Check the reported failure and retry the upgrade.", "修复报错后重试升级。"), (*engine).verifyUpgrade)
	case role == "pair-export":
		add("Issue worker mTLS pairing bundle", "签发节点 mTLS 配对包", o.Endpoint+" → "+o.Bundle, "Check the controller owner login and TLS directory.", (*engine).pairExport)
		if o.SSH != "" {
			add("Pair over SSH and bind receipt", "通过 SSH 配对并绑定回执", o.SSH+" · pair-import → pair-bind", "Check SSH access, sudo and the installed worker runtime.", (*engine).pairSSH)
		}
	case role == "pair-import":
		add("Import bundle and start gateway", "导入配对包并启动节点网关", o.Bundle+" → deepfork-node.service → "+o.Receipt, "Check the worker runtime and the pairing bundle.", (*engine).pairImport)
	case role == "pair-bind":
		add("Bind worker and verify handshake", "绑定节点并验证握手", o.Receipt+" → "+filepath.Join(o.Etc, "platform.yaml"), "Check the receipt, endpoint and node service.", (*engine).pairBind)
	case role == "kernel":
		detail := t("Side-by-side install · stock fallback · grub-reboot once", "并行安装 · 保留原内核回退项 · grub-reboot 单次引导")
		if o.Rollback {
			detail = t("Restore the verified stock default and next boot", "恢复原内核默认引导与下次启动项")
		} else if o.Promote {
			detail = t("Verify the running PMD ABI and promote the tested kernel", "校验运行中的 PMD ABI 后设为默认内核")
		} else if o.Verify {
			detail = t("Verify running kernel, ABI, boot files and GRUB fallback", "校验当前内核、ABI、启动文件与 GRUB 回退项")
		} else if o.Deb != "" {
			detail += "\n" + o.Deb
		} else {
			detail += "\n" + kernelAsset + "\n" + o.Repo + " @ " + o.Tag + " · SHA-256"
		}
		add("Kernel acceleration · 6.18.65", "内核加速 · 6.18.65", detail, t("Check --stock-release, --deb and console access.", "请检查 --stock-release、--deb 及控制台访问权限。"), (*engine).kernel)
	case role == "uninstall":
		detail := "deepfork-*.service · smolvmdeep.slice · " + o.Install + "\n" + t("Keep", "保留") + " " + o.Data + " · " + o.Etc
		if o.Purge {
			detail = strings.Replace(detail, t("Keep", "保留"), t("DELETE", "删除"), 1)
		}
		add("Remove installed services", "卸载已安装服务", detail, t("Inspect remaining units and directory permissions.", "检查剩余单元及目录权限。"), (*engine).uninstall)
	default:
		return p, fmt.Errorf("unknown operation %q", role)
	}
	return p, nil
}
func bit(v bool) int {
	if v {
		return 1
	}
	return 0
}
func memoryEnv(o Options) string {
	return fmt.Sprintf("Environment=\"SMOLVM_WORKER_HUGEPAGE_2MB=%d\"\nEnvironment=\"SMOLVM_WORKER_KSM_TRUSTED=%d\"", bit(o.Huge), bit(o.KSM))
}
func (p Plan) ReadOnly() bool {
	return p.Options.Dry || p.Options.Command == "kernel" && !p.Options.Apply
}
func (p Plan) Execute(ctx context.Context, send func(Event)) (result Result, err error) {
	o := p.Options
	e := engine{ctx: ctx, client: releaseClient, o: o, h: p.Host}
	if !p.ReadOnly() {
		if os.Geteuid() != 0 {
			return result, errors.New(T(o.Lang, "use sudo to apply this plan, or add --dry-run", "使用 sudo 执行，或添加 --dry-run 预览"))
		}
		lock, x := os.OpenFile("/run/deepfork-deploy.lock", os.O_CREATE|os.O_RDWR, 0600)
		if x != nil {
			return result, x
		}
		defer lock.Close()
		if x = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); x != nil {
			return result, errors.New("another deployment operation is running")
		}
		current := Probe(ctx, o)
		e.h = current
		if IsRole(o.Command) && current.Pending != "" && current.Pending != o.Command {
			return result, fmt.Errorf("resume the interrupted %s installation", current.Pending)
		}
		if IsRole(o.Command) && current.Role != "" && current.Pending == "" {
			return result, errors.New("an installation already exists; select upgrade to preserve its configuration")
		}
		if IsRole(o.Command) && HasWorker(o.Command) && (!current.KVM || !current.Cgroup) {
			return result, errors.New("worker requires read/write /dev/kvm and a cgroup v2 memory controller")
		}
		if IsRole(o.Command) && HasConsole(o.Command) && exists(filepath.Join(o.Data, "platform/platform.db")) && (!exists(o.Etc+"/platform.yaml") || !exists(o.Etc+"/owner-password")) {
			return result, errors.New("restore the saved platform.yaml and owner-password for the existing database")
		}
		defer func() {
			if err != nil && e.switched {
				err = errors.Join(err, e.restoreUpgrade())
			}
			if e.stage != "" && !e.keepStage {
				os.RemoveAll(e.stage)
			}
		}()
	}
	for i, s := range p.Steps {
		if err = ctx.Err(); err != nil {
			return result, err
		}
		start := time.Now()
		e.progress = func(p Progress) { send(Event{Index: i, Elapsed: time.Since(start), Progress: p}) }
		send(Event{Index: i})
		if !p.ReadOnly() || o.Command == "kernel" {
			err = s.action(&e)
		}
		send(Event{Index: i, Done: true, Elapsed: time.Since(start), Err: err})
		if err != nil {
			return result, fmt.Errorf("%s: %w\n%s", s.Title, err, s.Remedy)
		}
	}
	result = Result{Password: e.password, Output: e.output, Host: p.Host}
	if !p.ReadOnly() {
		result.Host = Probe(ctx, o)
	}
	return result, nil
}

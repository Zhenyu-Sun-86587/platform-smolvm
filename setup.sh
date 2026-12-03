#!/usr/bin/env bash
# Deepfork-smolvm Interactive Self-Hosted Deployment & Pairing Wizard
# Supports: All-in-One, Control Plane Only, Worker Node Only, Multi-Node Pairing (Bundle + SSH),
# Host Doctor, Optional Kernel CoW Wizard, Status, and Uninstall.
# Bilingual UI: English (default) / 中文 (selectable at startup or via --lang en|zh).

set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
SELFHOST_DIR="$SCRIPT_DIR/packaging/install/selfhost"
HELPER="$SELFHOST_DIR/selfhost_helper.py"
DOCTOR="$SELFHOST_DIR/doctor.sh"
KCOW_WIZARD="$SELFHOST_DIR/kernel-cow-wizard.sh"

# ---- Defaults ----
LANG_CODE="en"
LANG_EXPLICIT=false
DRY_RUN=false
NON_INTERACTIVE=false
SUBCMD=""

GITHUB_REPO="Zhenyu-Sun-86587/platform-smolvm"
RELEASE_TAG="v2026.12.02-ux-baseline"
ARTIFACTS_DIR=""
DOWNLOAD_CACHE_DIR="/var/tmp/deepfork-selfhost-release"

INSTALL_DIR="/opt/deepfork-smolvm"
ETC_DIR="/etc/deepfork-smolvm"
DATA_DIR="/var/lib/deepfork-smolvm"
RUN_DIR="/run/deepfork-smolvm"
SERVICE_USER="sandbox-platform"

LISTEN_ADDR=""
PUBLIC_ORIGIN=""
APPS_DOMAIN=""
TLS_CERT=""
TLS_KEY=""
OWNER_PASSWORD=""
ENABLE_WARM_POOL=""
WARM_POOL_CPU="2"
WARM_POOL_MEM="2048"
VCPU_OVERSUB="16"
MEM_OVERSUB="16"
STORAGE_OVERSUB="16"
HUGEPAGE_2MB="${DEEPFORK_HUGEPAGE_2MB:-0}"
TRUSTED_KSM="${DEEPFORK_TRUSTED_KSM:-0}"
SYSTEM_IMAGE=""

WORKER_ID=""
WORKER_NAME=""
WORKER_ENDPOINT=""
RUNTIME_ID=""
PAIR_BUNDLE=""
RECEIPT_FILE=""
SSH_TARGET=""
KEEP_DATA=""

# ---- Bilingual Helper ----
msg() {
    local en="$1"
    local zh="${2:-$1}"
    if [[ "$LANG_CODE" == "zh" ]]; then
        printf '%s' "$zh"
    else
        printf '%s' "$en"
    fi
}

say() {
    printf '%s\n' "$(msg "$1" "${2:-$1}")"
}

info() {
    printf '\033[1;34m[INFO]\033[0m %s\n' "$(msg "$1" "${2:-$1}")"
}

ok() {
    printf '\033[1;32m[OK]\033[0m %s\n' "$(msg "$1" "${2:-$1}")"
}

warn() {
    printf '\033[1;33m[WARN]\033[0m %s\n' "$(msg "$1" "${2:-$1}")" >&2
}

die() {
    printf '\033[1;31m[ERROR]\033[0m %s\n' "$(msg "$1" "${2:-$1}")" >&2
    exit 1
}

banner() {
    local en="$1" zh="${2:-$1}"
    printf '\n\033[1;36m============================================================\033[0m\n'
    printf '\033[1;36m  %s\033[0m\n' "$(msg "$en" "$zh")"
    printf '\033[1;36m============================================================\033[0m\n'
}

usage() {
    cat <<'HELP'
Usage: sudo ./setup.sh [COMMAND] [OPTIONS]

Commands (omit COMMAND for interactive menu):
  all-in-one        Deploy Control Plane + local KVM Worker on one host
  control-plane     Deploy Control Plane only (platformd + embedded Web UI + mTLS CA)
  worker-node       Deploy KVM Worker Node only (resourced + smolvm serve + sandbox-node)
  pair              Interactive multi-node pairing wizard (Export / SSH Auto / Import / Bind)
  pair-export       [Control Plane] Issue mTLS pairing bundle for a new Worker Node
  pair-import       [Worker Node] Import pairing bundle, start sandbox-node, write receipt
  pair-bind         [Control Plane] Bind Worker receipt into platformd and verify ready
  doctor            Run read-only host prerequisite check (KVM, cgroup v2, Kernel CoW)
  kernel-cow        Launch optional Kernel CoW host kernel installer/rollback wizard
  status            Show installed Deepfork-smolvm services, endpoint, and health
  uninstall         Stop and remove Deepfork-smolvm services (prompts before removing data)

Common Options:
  --lang en|zh                 UI language (default: en)
  --dry-run                    Print full deployment/pairing plan without changing the system
  --yes                        Accept defaults non-interactively
  --artifacts-dir DIR          Use local pre-built artifacts directory instead of GitHub Release
  --release-tag TAG            GitHub Release tag to download (default: v2026.12.02-ux-baseline)
  --repo OWNER/REPO            GitHub repository for releases (default: Zhenyu-Sun-86587/platform-smolvm)
  --install-dir DIR            Program/runtime install dir (default: /opt/deepfork-smolvm)
  --etc-dir DIR                Config & TLS directory (default: /etc/deepfork-smolvm)
  --data-dir DIR               Persistent VM disk & DB directory (default: /var/lib/deepfork-smolvm)
  --run-dir DIR                Runtime socket directory (default: /run/deepfork-smolvm)

Control Plane / All-in-One Options:
  --listen HOST:PORT           API/Web listen address (default: 0.0.0.0:8443)
  --public-origin URL          Public console URL (default: https://<host-ip>:8443)
  --apps-domain DOMAIN         Optional wildcard preview domain (e.g. apps.example.com)
  --tls-cert FILE              Custom TLS certificate (optional; self-signed generated if omitted)
  --tls-key FILE               Custom TLS private key
  --owner-password PASS        Initial owner login password (auto-generated if omitted)
  --warm-pool                  Enable default Debian warm pool (All-in-One)
  --no-warm-pool               Disable warm pool

Worker / Pairing Options:
  --system-image FILE          Override Debian System image (.tar.gz or .ext4)
  --vcpu-oversub RATIO         Worker vCPU broker ceiling (default: 16)
  --mem-oversub RATIO          Worker memory broker ceiling (default: 16)
  --storage-oversub RATIO      Worker storage broker ceiling (default: 16)
  --enable-hugepage-2mb | --disable-hugepage-2mb
                               2 MiB guest memory (DEEPFORK_HUGEPAGE_2MB=0, default OFF)
  --enable-trusted-ksm | --disable-trusted-ksm
                               Trusted KSM (DEEPFORK_TRUSTED_KSM=0, default OFF)
                               Both can be changed live for the local worker in the
                               Web Console under Settings -> Advanced Mode.
  --worker-id ID               Worker ID for pairing (e.g. worker-b)
  --worker-name NAME           Display name for Worker
  --worker-endpoint HOST:PORT  Worker sandbox-node HTTPS listen/reach address (e.g. 10.10.0.113:9443)
  --runtime-id ID              Global runtime_instance_id (default: runtime-<worker-id>)
  --pair-bundle FILE           Path to pair-<worker>.tar.gz
  --receipt FILE               Path to node-ready-<worker>.json
  --ssh-target USER@HOST       Optional SSH target for automated remote node pairing
  -h, --help                   Show this help
HELP
}

# ---- Parse Arguments ----
while (( $# > 0 )); do
    case "$1" in
        all-in-one|control-plane|worker-node|pair|pair-export|pair-import|pair-bind|doctor|kernel-cow|status|uninstall)
            [[ -z "$SUBCMD" ]] || die "Multiple commands specified: $SUBCMD and $1" "指定了多个命令：$SUBCMD 和 $1"
            SUBCMD="$1"
            ;;
        --lang)
            (( $# >= 2 )) || { usage >&2; exit 2; }
            [[ "$2" == "en" || "$2" == "zh" ]] || die "Invalid --lang: $2 (expected en or zh)" "无效的 --lang：$2（仅支持 en 或 zh）"
            LANG_CODE="$2"
            LANG_EXPLICIT=true
            shift
            ;;
        --dry-run) DRY_RUN=true ;;
        --yes|-y) NON_INTERACTIVE=true ;;
        --artifacts-dir) (( $# >= 2 )) || exit 2; ARTIFACTS_DIR="$2"; shift ;;
        --release-tag) (( $# >= 2 )) || exit 2; RELEASE_TAG="$2"; shift ;;
        --repo) (( $# >= 2 )) || exit 2; GITHUB_REPO="$2"; shift ;;
        --install-dir) (( $# >= 2 )) || exit 2; INSTALL_DIR="$2"; shift ;;
        --etc-dir) (( $# >= 2 )) || exit 2; ETC_DIR="$2"; shift ;;
        --data-dir) (( $# >= 2 )) || exit 2; DATA_DIR="$2"; shift ;;
        --run-dir) (( $# >= 2 )) || exit 2; RUN_DIR="$2"; shift ;;
        --listen) (( $# >= 2 )) || exit 2; LISTEN_ADDR="$2"; shift ;;
        --public-origin) (( $# >= 2 )) || exit 2; PUBLIC_ORIGIN="$2"; shift ;;
        --apps-domain) (( $# >= 2 )) || exit 2; APPS_DOMAIN="$2"; shift ;;
        --tls-cert) (( $# >= 2 )) || exit 2; TLS_CERT="$2"; shift ;;
        --tls-key) (( $# >= 2 )) || exit 2; TLS_KEY="$2"; shift ;;
        --owner-password) (( $# >= 2 )) || exit 2; OWNER_PASSWORD="$2"; shift ;;
        --warm-pool) ENABLE_WARM_POOL="yes" ;;
        --no-warm-pool) ENABLE_WARM_POOL="no" ;;
        --vcpu-oversub) (( $# >= 2 )) || exit 2; VCPU_OVERSUB="$2"; shift ;;
        --mem-oversub) (( $# >= 2 )) || exit 2; MEM_OVERSUB="$2"; shift ;;
        --storage-oversub) (( $# >= 2 )) || exit 2; STORAGE_OVERSUB="$2"; shift ;;
        --enable-hugepage-2mb) HUGEPAGE_2MB=1 ;;
        --disable-hugepage-2mb) HUGEPAGE_2MB=0 ;;
        --enable-trusted-ksm) TRUSTED_KSM=1 ;;
        --disable-trusted-ksm) TRUSTED_KSM=0 ;;
        --system-image) (( $# >= 2 )) || exit 2; SYSTEM_IMAGE="$2"; shift ;;
        --worker-id) (( $# >= 2 )) || exit 2; WORKER_ID="$2"; shift ;;
        --worker-name) (( $# >= 2 )) || exit 2; WORKER_NAME="$2"; shift ;;
        --worker-endpoint) (( $# >= 2 )) || exit 2; WORKER_ENDPOINT="$2"; shift ;;
        --runtime-id) (( $# >= 2 )) || exit 2; RUNTIME_ID="$2"; shift ;;
        --pair-bundle) (( $# >= 2 )) || exit 2; PAIR_BUNDLE="$2"; shift ;;
        --receipt) (( $# >= 2 )) || exit 2; RECEIPT_FILE="$2"; shift ;;
        --ssh-target) (( $# >= 2 )) || exit 2; SSH_TARGET="$2"; shift ;;
        --keep-data) KEEP_DATA="yes" ;;
        --purge-data) KEEP_DATA="no" ;;
        -h|--help) usage; exit 0 ;;
        *)
            printf 'Unknown option: %s\n' "$1" >&2
            usage >&2
            exit 2
            ;;
    esac
    shift
done

[[ "$HUGEPAGE_2MB" =~ ^[01]$ ]] || die "DEEPFORK_HUGEPAGE_2MB must be 0 or 1"
[[ "$TRUSTED_KSM" =~ ^[01]$ ]] || die "DEEPFORK_TRUSTED_KSM must be 0 or 1"

# ---- Helpers ----
primary_ip() {
    local ip=""
    if command -v ip >/dev/null 2>&1; then
        ip="$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="src") {print $(i+1); exit}}' || true)"
    fi
    if [[ -z "$ip" ]]; then
        ip="$(hostname -I 2>/dev/null | awk '{print $1}' || true)"
    fi
    printf '%s' "${ip:-127.0.0.1}"
}

prompt_val() {
    local var_name="$1" en_prompt="$2" zh_prompt="$3" default_val="$4"
    local current="${!var_name:-}"
    if [[ -n "$current" ]]; then
        return 0
    fi
    if "$NON_INTERACTIVE" || [[ ! -t 0 ]]; then
        printf -v "$var_name" '%s' "$default_val"
        return 0
    fi
    local input=""
    local label
    label="$(msg "$en_prompt" "$zh_prompt")"
    if [[ -n "$default_val" ]]; then
        read -r -p "$label [$default_val]: " input || true
    else
        read -r -p "$label: " input || true
    fi
    printf -v "$var_name" '%s' "${input:-$default_val}"
}

prompt_yn() {
    local en_prompt="$1" zh_prompt="$2" default_yn="$3"
    if "$NON_INTERACTIVE" || [[ ! -t 0 ]]; then
        [[ "$default_yn" == "y" ]]
        return
    fi
    local hint="[Y/n]"
    [[ "$default_yn" == "n" ]] && hint="[y/N]"
    local ans=""
    read -r -p "$(msg "$en_prompt" "$zh_prompt") $hint: " ans || true
    ans="${ans,,}"
    if [[ -z "$ans" ]]; then
        [[ "$default_yn" == "y" ]]
        return
    fi
    [[ "$ans" == "y" || "$ans" == "yes" ]]
}

require_root_unless_dry() {
    if "$DRY_RUN"; then
        return 0
    fi
    if (( EUID != 0 )); then
        die "Please run with sudo (e.g. sudo ./setup.sh ...), or pass --dry-run to preview." \
            "请使用 sudo 运行（例如 sudo ./setup.sh ...），或加 --dry-run 预览计划。"
    fi
}

check_tools() {
    local need=(python3 openssl tar)
    local missing=()
    for cmd in "${need[@]}"; do
        command -v "$cmd" >/dev/null 2>&1 || missing+=("$cmd")
    done
    if ! "$DRY_RUN" && ! command -v systemctl >/dev/null 2>&1; then
        missing+=(systemctl)
    fi
    if (( ${#missing[@]} > 0 )); then
        die "Missing required host tools: ${missing[*]}" "缺少宿主机必需工具：${missing[*]}"
    fi
}

select_language_interactive() {
    if "$LANG_EXPLICIT" || "$NON_INTERACTIVE" || [[ ! -t 0 ]]; then
        return 0
    fi
    printf '\n'
    printf '============================================================\n'
    printf '  Deepfork-smolvm Self-Hosted Deployment Wizard\n'
    printf '============================================================\n'
    printf 'Select language / 选择语言:\n'
    printf '  [1] English (default)\n'
    printf '  [2] 中文\n'
    local choice=""
    read -r -p "Choice [1]: " choice || true
    case "$choice" in
        2|zh|ZH) LANG_CODE="zh" ;;
        *) LANG_CODE="en" ;;
    esac
}

# ---- Artifact Source Resolution (GitHub Release default, or local directory) ----
choose_artifact_source() {
    local need_role="$1"
    if [[ -n "$ARTIFACTS_DIR" ]]; then
        return 0
    fi
    # Auto-detect local build-artifacts if user has a cached release or workspace build
    local detected=""
    for cand in \
        "$DOWNLOAD_CACHE_DIR/$RELEASE_TAG/build-artifacts" \
        "$DOWNLOAD_CACHE_DIR/"*"/build-artifacts" \
        "$SCRIPT_DIR/build-artifacts" \
        "$SCRIPT_DIR/../.build/release-final-"*"/build-artifacts" \
        "$SCRIPT_DIR/.build/release-final-"*"/build-artifacts"
    do
        if [[ -d "$cand" && -f "$cand/platformd" ]]; then
            detected="$(cd -- "$cand" && pwd)"
            break
        fi
    done

    if "$NON_INTERACTIVE" || [[ ! -t 0 ]]; then
        # Default to GitHub Release unless explicitly passed --artifacts-dir
        return 0
    fi

    printf '\n'
    say "Artifact & Base Image Source ($need_role):" "产物与基础镜像来源（$need_role）："
    say "  [1] Download pre-built release from GitHub ($GITHUB_REPO @ $RELEASE_TAG) [default]" \
        "  [1] 从 GitHub 下载预编译发布包（$GITHUB_REPO @ $RELEASE_TAG）[默认]"
    if [[ -n "$detected" ]]; then
        say "  [2] Use detected local artifacts ($detected)" \
            "  [2] 使用已检测到的本地产物目录（$detected）"
        say "  [3] Specify another local artifacts directory" \
            "  [3] 手动指定其他本地产物目录"
    else
        say "  [2] Specify a local artifacts directory" \
            "  [2] 手动指定本地产物目录"
    fi

    local c=""
    read -r -p "$(msg 'Select source [1]: ' '请选择来源 [1]：')" c || true
    case "$c" in
        ""|1)
            local tag_in=""
            read -r -p "$(msg "Release tag [$RELEASE_TAG]: " "发布版本 Tag [$RELEASE_TAG]：")" tag_in || true
            [[ -n "$tag_in" ]] && RELEASE_TAG="$tag_in"
            ARTIFACTS_DIR=""
            ;;
        2)
            if [[ -n "$detected" ]]; then
                ARTIFACTS_DIR="$detected"
            else
                read -r -p "$(msg 'Local artifacts directory path: ' '本地产物目录路径：')" ARTIFACTS_DIR || true
                [[ -n "$ARTIFACTS_DIR" ]] || die "Local artifacts directory cannot be empty." "本地产物目录不能为空。"
            fi
            ;;
        3)
            read -r -p "$(msg 'Local artifacts directory path: ' '本地产物目录路径：')" ARTIFACTS_DIR || true
            [[ -n "$ARTIFACTS_DIR" ]] || die "Local artifacts directory cannot be empty." "本地产物目录不能为空。"
            ;;
        *)
            die "Invalid selection: $c" "无效选择：$c"
            ;;
    esac
}

prepare_artifacts() {
    if [[ -n "$ARTIFACTS_DIR" ]]; then
        if "$DRY_RUN"; then
            info "[DRY-RUN] Would use local artifacts directory: $ARTIFACTS_DIR" \
                 "[演练] 将使用本地产物目录：$ARTIFACTS_DIR"
            return 0
        fi
        [[ -d "$ARTIFACTS_DIR" ]] || die "Artifacts directory not found: $ARTIFACTS_DIR" "找不到产物目录：$ARTIFACTS_DIR"
        ARTIFACTS_DIR="$(cd -- "$ARTIFACTS_DIR" && pwd)"
        # Auto-unwrap parent cache/release directories containing build-artifacts/
        if [[ ! -f "$ARTIFACTS_DIR/platformd" && ! -f "$ARTIFACTS_DIR/runtime/smolvm" ]]; then
            for nested in \
                "$ARTIFACTS_DIR/build-artifacts" \
                "$ARTIFACTS_DIR/$RELEASE_TAG/build-artifacts" \
                "$ARTIFACTS_DIR/"*"/build-artifacts"
            do
                if [[ -d "$nested" && ( -f "$nested/platformd" || -f "$nested/runtime/smolvm" ) ]]; then
                    ARTIFACTS_DIR="$(cd -- "$nested" && pwd)"
                    break
                fi
            done
        fi
        ok "Using local artifacts: $ARTIFACTS_DIR" "已选用本地产物目录：$ARTIFACTS_DIR"
        return 0
    fi

    local asset="deepfork-smolvm-${RELEASE_TAG}-linux-amd64.tar.gz"
    local base_url="https://github.com/${GITHUB_REPO}/releases/download/${RELEASE_TAG}"
    local url="${base_url}/${asset}"
    local sha_url="${base_url}/${asset}.sha256"

    if "$DRY_RUN"; then
        info "[DRY-RUN] Would download GitHub Release: $url" "[演练] 将从 GitHub Release 下载：$url"
        info "[DRY-RUN] Would verify SHA-256 checksum: $sha_url" "[演练] 将校验 SHA-256：$sha_url"
        ARTIFACTS_DIR="${DOWNLOAD_CACHE_DIR}/${RELEASE_TAG}/build-artifacts"
        return 0
    fi

    command -v curl >/dev/null 2>&1 || die "curl is required to download GitHub Release." "下载 GitHub Release 需要 curl。"
    local tag_cache="${DOWNLOAD_CACHE_DIR}/${RELEASE_TAG}"
    local extracted="${tag_cache}/build-artifacts"
    mkdir -p "$tag_cache"

    if [[ -d "$extracted" && -f "$extracted/platformd" ]]; then
        ok "Reusing verified cached release: $extracted" "复用本地已校验的缓存发布包：$extracted"
        ARTIFACTS_DIR="$extracted"
        return 0
    fi

    info "Downloading release archive from GitHub ($asset)..." "正在从 GitHub 下载预编译发布包（$asset）..."
    curl -fL --retry 3 --progress-bar -o "${tag_cache}/${asset}" "$url" \
        || die "Download failed: $url (check tag/network or use --artifacts-dir)" \
               "下载失败：$url（请检查网络/Tag，或使用 --artifacts-dir 指定本地目录）"

    info "Downloading and verifying SHA-256 checksum..." "正在下载并校验 SHA-256 摘要..."
    curl -fsSL --retry 3 -o "${tag_cache}/${asset}.sha256" "$sha_url" \
        || die "Failed to download checksum: $sha_url" "校验文件下载失败：$sha_url"
    (cd "$tag_cache" && sha256sum -c "${asset}.sha256") \
        || die "SHA-256 verification failed for ${asset}" "${asset} SHA-256 校验失败！"

    info "Extracting release archive..." "正在解压发布包..."
    rm -rf "$extracted"
    mkdir -p "$extracted"
    tar -xzf "${tag_cache}/${asset}" -C "$extracted" --strip-components=1
    ARTIFACTS_DIR="$extracted"
    ok "Release artifacts ready at: $ARTIFACTS_DIR" "发布包产物已就绪：$ARTIFACTS_DIR"
}

# ---- Host System Setup Primitives ----
ensure_service_account_and_dirs() {
    local role="$1"
    if "$DRY_RUN"; then
        info "[DRY-RUN] Would create service user '$SERVICE_USER' (with kvm group) and directories under $INSTALL_DIR, $ETC_DIR, $DATA_DIR, $RUN_DIR" \
             "[演练] 将创建系统用户 '$SERVICE_USER'（加入 kvm 组）及目录 $INSTALL_DIR、$ETC_DIR、$DATA_DIR、$RUN_DIR"
        return 0
    fi
    if ! id -u "$SERVICE_USER" >/dev/null 2>&1; then
        useradd --system --home-dir /nonexistent --shell /usr/sbin/nologin --user-group "$SERVICE_USER"
    fi
    if getent group kvm >/dev/null 2>&1; then
        usermod -aG kvm "$SERVICE_USER" || true
    fi

    mkdir -p "$INSTALL_DIR/bin" "$INSTALL_DIR/lib" "$ETC_DIR/tls" "$ETC_DIR/worker-manifests" "$DATA_DIR" "$RUN_DIR"
    chown root:root "$INSTALL_DIR" "$INSTALL_DIR/bin" "$INSTALL_DIR/lib" "$DATA_DIR"
    chmod 0755 "$INSTALL_DIR" "$INSTALL_DIR/bin" "$INSTALL_DIR/lib" "$DATA_DIR"
    install -m 0755 -o root -g root "$HELPER" "$INSTALL_DIR/lib/selfhost_helper.py"
    chown root:"$SERVICE_USER" "$ETC_DIR" "$ETC_DIR/tls" "$ETC_DIR/worker-manifests" "$RUN_DIR"
    chmod 0750 "$ETC_DIR" "$ETC_DIR/tls" "$ETC_DIR/worker-manifests"
    chmod 0755 "$RUN_DIR"

    # Persist /run/deepfork-smolvm, private /run/deepfork-smolvm/api, and VMM socket roots across reboots
    mkdir -p "$RUN_DIR/api" /run/smolvm-custom/managed
    chown root:root "$RUN_DIR/api" /run/smolvm-custom /run/smolvm-custom/managed
    chmod 0755 "$RUN_DIR/api" /run/smolvm-custom
    chmod 0711 /run/smolvm-custom/managed
    cat > /etc/tmpfiles.d/deepfork-smolvm.conf <<EOF
d $RUN_DIR 0755 root $SERVICE_USER -
d $RUN_DIR/api 0755 root root -
d /run/smolvm-custom 0755 root root -
d /run/smolvm-custom/managed 0711 root root -
EOF

    if [[ "$role" == "all-in-one" || "$role" == "control-plane" ]]; then
        mkdir -p "$DATA_DIR/platform" "$DATA_DIR/official"
        chown "$SERVICE_USER:$SERVICE_USER" "$DATA_DIR/platform" "$DATA_DIR/official"
        chmod 0700 "$DATA_DIR/platform" "$DATA_DIR/official"
    fi
    if [[ "$role" == "all-in-one" || "$role" == "worker-node" ]]; then
        mkdir -p "$DATA_DIR/worker" "$DATA_DIR/serve" "$DATA_DIR/images" "$DATA_DIR/guest-relay" "$DATA_DIR/node"
        chown root:root "$DATA_DIR/worker" "$DATA_DIR/serve" "$DATA_DIR/images"
        chmod 0700 "$DATA_DIR/worker"
        chmod 0755 "$DATA_DIR/serve" "$DATA_DIR/images"
        chown "$SERVICE_USER:$SERVICE_USER" "$DATA_DIR/guest-relay" "$DATA_DIR/node"
        chmod 0755 "$DATA_DIR/guest-relay"
        chmod 0700 "$DATA_DIR/node"
    fi
}

install_smolvmdeep_slice() {
    if "$DRY_RUN"; then
        info "[DRY-RUN] Would install /etc/systemd/system/smolvmdeep.slice (MemoryMax=75%, MemoryHigh=infinity, MemorySwapMax=0)" \
             "[演练] 将写入 /etc/systemd/system/smolvmdeep.slice（强制 MemoryMax=75%、MemoryHigh=infinity、MemorySwapMax=0）"
        return 0
    fi
    cat > /etc/systemd/system/smolvmdeep.slice <<'EOF'
[Unit]
Description=Deepfork-smolvm managed VM slice

[Slice]
MemoryAccounting=yes
CPUAccounting=yes
TasksAccounting=yes
MemoryMax=75%
MemoryHigh=infinity
MemorySwapMax=0
EOF
    systemctl daemon-reload
    systemctl start smolvmdeep.slice
    ok "Installed and started smolvmdeep.slice (MemoryHigh=infinity)" "已安装并启动 smolvmdeep.slice（MemoryHigh=infinity）"
}

worker_memory_environment() {
    printf 'Environment="SMOLVM_WORKER_HUGEPAGE_2MB=%s"\n' "$HUGEPAGE_2MB"
    printf 'Environment="SMOLVM_WORKER_KSM_TRUSTED=%s"\n' "$TRUSTED_KSM"
}

install_worker_stack() {
    local bundle_dir="$INSTALL_DIR/runtime"
    if "$DRY_RUN"; then
        install_smolvmdeep_slice
        info "[DRY-RUN] Would build RuntimeBundle/1 at $bundle_dir from $ARTIFACTS_DIR" \
             "[演练] 将从 $ARTIFACTS_DIR 构建 RuntimeBundle/1 至 $bundle_dir"
        info "[DRY-RUN] Would install deepfork-resourced.service and deepfork-serve.service (oversub: vCPU=$VCPU_OVERSUB, mem=$MEM_OVERSUB, storage=$STORAGE_OVERSUB)" \
             "[演练] 将安装 deepfork-resourced.service 与 deepfork-serve.service（超分：vCPU=$VCPU_OVERSUB、内存=$MEM_OVERSUB、存储=$STORAGE_OVERSUB）"
        worker_memory_environment
        info "[DRY-RUN] Would import Debian System base image into worker catalog" \
             "[演练] 将导入 Debian System 基础系统盘镜像到 Worker 目录"
        return 0
    fi

    # Verify KVM prerequisite before installing Worker
    if [[ ! -c /dev/kvm ]]; then
        die "/dev/kvm not found. A Worker host requires Linux KVM virtualization." \
            "未检测到 /dev/kvm。计算节点（Worker）必须启用 Linux KVM 虚拟化。"
    fi

    install_smolvmdeep_slice

    info "Staging verified RuntimeBundle/1 into $bundle_dir..." "正在组装 RuntimeBundle/1 至 $bundle_dir..."
    python3 "$HELPER" build-bundle --artifacts-dir "$ARTIFACTS_DIR" --bundle-dir "$bundle_dir" >/dev/null

    local kvm_gid admin_uid
    kvm_gid="$(getent group kvm | cut -d: -f3 || echo 0)"
    admin_uid="$(id -u "$SERVICE_USER")"

    cat > /etc/systemd/system/deepfork-resourced.service <<EOF
[Unit]
Description=Deepfork-smolvm Worker Resource Daemon
After=network-online.target smolvmdeep.slice
Wants=network-online.target
Requires=smolvmdeep.slice

[Service]
Type=exec
Environment="SMOLVM_WORKER_SLICE_NAME=smolvmdeep.slice"
Environment="SMOLVM_WORKER_VCPU_OVERSUB_RATIO=$VCPU_OVERSUB"
Environment="SMOLVM_WORKER_MEMORY_OVERSUB_RATIO=$MEM_OVERSUB"
Environment="SMOLVM_WORKER_STORAGE_OVERSUB_RATIO=$STORAGE_OVERSUB"
$(worker_memory_environment)
ExecStartPre=/bin/mkdir -p $RUN_DIR $DATA_DIR/worker
ExecStart=$bundle_dir/smolvm-resourced serve --state-dir $DATA_DIR/worker --socket $RUN_DIR/worker.sock --socket-gid $kvm_gid --admin-uid $admin_uid
ExecStartPost=/bin/sh -ec 'for i in \$(seq 1 60); do if [ -S "$RUN_DIR/worker.sock" ]; then chown root:kvm "$RUN_DIR/worker.sock" 2>/dev/null || true; chmod 0660 "$RUN_DIR/worker.sock"; exit 0; fi; sleep 0.25; done; exit 1'
UMask=0077
Slice=system.slice
OOMScoreAdjust=-900
Restart=on-failure
RestartSec=2s
TimeoutStopSec=60s

[Install]
WantedBy=multi-user.target
EOF

    cat > /etc/systemd/system/deepfork-serve.service <<EOF
[Unit]
Description=Deepfork-smolvm VMM Serve Engine
After=deepfork-resourced.service
Requires=deepfork-resourced.service

[Service]
Type=exec
Environment="LD_LIBRARY_PATH=$bundle_dir/lib"
Environment="SMOLVM_LIB_DIR=$bundle_dir/lib"
Environment="SMOLVM_GUEST_RELAY_DIR=$DATA_DIR/guest-relay"
Environment="SMOLVM_WORKER_SLICE_NAME=smolvmdeep.slice"
ExecStartPre=/bin/sh -ec 'mkdir -p $RUN_DIR/api /run/smolvm-custom/managed $DATA_DIR/serve $DATA_DIR/guest-relay && chown root:root $RUN_DIR/api /run/smolvm-custom /run/smolvm-custom/managed && chmod 0755 $RUN_DIR/api /run/smolvm-custom && chmod 0711 /run/smolvm-custom/managed && python3 $INSTALL_DIR/lib/selfhost_helper.py complete-recovery --worker-sock $RUN_DIR/worker.sock --timeout 20 >/dev/null'
ExecStart=$bundle_dir/smolvm-bin --state-dir $DATA_DIR/serve serve start --listen unix://$RUN_DIR/api/serve.sock --worker-resource-socket $RUN_DIR/worker.sock --guest-rollout-port 37451 --shutdown-grace 20
ExecStartPost=/bin/sh -ec 'for i in \$(seq 1 60); do if [ -S "$RUN_DIR/api/serve.sock" ]; then chgrp $SERVICE_USER "$RUN_DIR/api/serve.sock"; chmod 0660 "$RUN_DIR/api/serve.sock"; exit 0; fi; sleep 0.25; done; exit 1'
UMask=0022
Slice=system.slice
OOMScoreAdjust=-900
Restart=on-failure
RestartSec=2s
TimeoutStopSec=40s

[Install]
WantedBy=multi-user.target
EOF

    systemctl daemon-reload
    systemctl enable deepfork-resourced.service deepfork-serve.service
    systemctl restart deepfork-resourced.service
    systemctl restart deepfork-serve.service

    info "Waiting for Worker resource daemon & VMM Serve handshake..." "正在等待 Worker 资源服务与 VMM Serve 就绪..."
    WORKER_HANDSHAKE_JSON="$(python3 "$HELPER" wait-worker --worker-sock "$RUN_DIR/worker.sock" --serve-sock "$RUN_DIR/api/serve.sock" --timeout 45)"
    WORKER_SERVE_ID="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["serve_id"])' "$WORKER_HANDSHAKE_JSON")"
    WORKER_BUNDLE_DIGEST="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["bundle_digest"])' "$WORKER_HANDSHAKE_JSON")"
    WORKER_READER_ID="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["state_reader_id"])' "$WORKER_HANDSHAKE_JSON")"
    ok "Worker ready (serve_id=$WORKER_SERVE_ID)" "Worker 就绪（serve_id=$WORKER_SERVE_ID）"

    # Resolve & import Debian System base image
    local img="$SYSTEM_IMAGE"
    if [[ -z "$img" ]]; then
        for cand in "$ARTIFACTS_DIR/guest/system-debian.tar.gz" "$ARTIFACTS_DIR/system-debian.tar.gz" "$ARTIFACTS_DIR/guest/system-debian.ext4"; do
            if [[ -f "$cand" ]]; then
                img="$cand"
                break
            fi
        done
    fi
    WORKER_IMAGE_DIGEST=""
    if [[ -n "$img" && -f "$img" ]]; then
        info "Importing Debian System base image into Worker catalog..." "正在导入 Debian System 基础系统盘镜像到 Worker..."
        local imp_json
        imp_json="$(python3 "$HELPER" import-template \
            --worker-sock "$RUN_DIR/worker.sock" \
            --serve-sock "$RUN_DIR/api/serve.sock" \
            --images-dir "$DATA_DIR/images" \
            --system-image "$img" \
            --templates-out "$ETC_DIR/templates.json")"
        WORKER_IMAGE_DIGEST="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["image_digest"])' "$imp_json")"
        ok "Base system template imported ($WORKER_IMAGE_DIGEST)" "基础系统模板已导入（$WORKER_IMAGE_DIGEST）"
    else
        warn "No system-debian.tar.gz found; creating empty templates.json (you can register templates later)." \
             "未找到 system-debian.tar.gz，先写入空 templates.json（稍后可在控制台注册模板）。"
        printf '[]\n' > "$ETC_DIR/templates.json"
    fi
}

install_platformd_stack() {
    local mode="$1" # all-in-one | control-plane
    local default_ip
    default_ip="$(primary_ip)"
    prompt_val LISTEN_ADDR "Control plane listen address (HOST:PORT)" "控制面监听地址（HOST:PORT）" "0.0.0.0:8443"
    local listen_port="${LISTEN_ADDR##*:}"
    local default_origin="https://${default_ip}:${listen_port}"
    [[ "$LISTEN_ADDR" == 127.0.0.1:* ]] && default_origin="http://${LISTEN_ADDR}"
    prompt_val PUBLIC_ORIGIN "Public console URL (Web UI & API origin)" "控制台访问地址（Web 界面与 API 入口）" "$default_origin"
    prompt_val APPS_DOMAIN "Optional preview wildcard domain (leave blank to skip, e.g. apps.example.com)" "可选：服务预览泛域名（留空跳过，如 apps.example.com）" ""

    if [[ -z "$TLS_CERT" && -z "$TLS_KEY" && "$PUBLIC_ORIGIN" == https://* ]]; then
        if ! "$NON_INTERACTIVE" && [[ -t 0 ]]; then
            if prompt_yn "Do you have an existing TLS cert/key? (N = auto-generate self-signed HTTPS)" \
                         "已有现成 TLS 证书和私钥吗？（选 N 自动生成自签 HTTPS 证书）" "n"; then
                prompt_val TLS_CERT "TLS certificate PEM path" "TLS 证书 PEM 路径" ""
                prompt_val TLS_KEY "TLS private key PEM path" "TLS 私钥 PEM 路径" ""
            fi
        fi
    fi

    if [[ -z "$OWNER_PASSWORD" ]]; then
        if [[ -f "$ETC_DIR/owner-password" ]]; then
            OWNER_PASSWORD="$(tr -d '\r\n' < "$ETC_DIR/owner-password")"
        else
            OWNER_PASSWORD="$(openssl rand -hex 16)"
        fi
    fi

    if "$DRY_RUN"; then
        info "[DRY-RUN] Would install platformd binary to $INSTALL_DIR/bin/platformd" \
             "[演练] 将安装 platformd 到 $INSTALL_DIR/bin/platformd"
        info "[DRY-RUN] Would configure platformd ($mode): listen=$LISTEN_ADDR, public_origin=$PUBLIC_ORIGIN, apps_domain=${APPS_DOMAIN:-<none>}" \
             "[演练] 将配置 platformd（$mode）：监听=$LISTEN_ADDR，入口=$PUBLIC_ORIGIN，预览域名=${APPS_DOMAIN:-<无>}"
        [[ "$mode" == "all-in-one" ]] && info "[DRY-RUN] Warm pool: ${ENABLE_WARM_POOL:-yes}" "[演练] 模板预热池：${ENABLE_WARM_POOL:-yes}"
        info "[DRY-RUN] Would validate config via 'platformd -check-config' and start deepfork-platformd.service" \
             "[演练] 将通过 'platformd -check-config' 校验配置并启动 deepfork-platformd.service"
        return 0
    fi

    local platformd_src=""
    for cand in "$ARTIFACTS_DIR/platformd" "$ARTIFACTS_DIR/bin/platformd"; do
        [[ -f "$cand" ]] && { platformd_src="$cand"; break; }
    done
    [[ -n "$platformd_src" ]] || die "platformd binary not found in $ARTIFACTS_DIR" "在 $ARTIFACTS_DIR 中找不到 platformd 二进制"
    install -m 0755 -o root -g root "$platformd_src" "$INSTALL_DIR/bin/platformd"

    # Generate self-signed server TLS if needed (platformd requires TLS on non-loopback)
    local origin_host
    origin_host="$(python3 -c 'from urllib.parse import urlparse; import sys; print(urlparse(sys.argv[1]).hostname or "")' "$PUBLIC_ORIGIN")"
    if [[ "$PUBLIC_ORIGIN" == https://* && ( -z "$TLS_CERT" || -z "$TLS_KEY" ) ]]; then
        info "Generating self-signed HTTPS certificate for $origin_host ($default_ip)..." \
             "正在为 $origin_host（$default_ip）自动生成自签 HTTPS 证书..."
        local tls_json
        tls_json="$(python3 "$HELPER" gen-server-tls \
            --tls-dir "$ETC_DIR/tls" \
            --host "$default_ip" \
            --host "$origin_host" \
            --apps-domain "$APPS_DOMAIN")"
        TLS_CERT="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["cert_file"])' "$tls_json")"
        TLS_KEY="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["key_file"])' "$tls_json")"
        chown root:"$SERVICE_USER" "$ETC_DIR/tls/"*
        chmod 0640 "$ETC_DIR/tls/"*.key
    fi

    # Write owner-password 0600
    (umask 077 && printf '%s\n' "$OWNER_PASSWORD" > "$ETC_DIR/owner-password")
    chown "$SERVICE_USER:$SERVICE_USER" "$ETC_DIR/owner-password"
    chmod 0600 "$ETC_DIR/owner-password"

    # Ensure templates.json exists
    if [[ ! -f "$ETC_DIR/templates.json" ]]; then
        printf '[]\n' > "$ETC_DIR/templates.json"
    fi
    chown root:"$SERVICE_USER" "$ETC_DIR/templates.json"
    chmod 0644 "$ETC_DIR/templates.json"

    local pc_args=(
        --out "$ETC_DIR/platform.yaml"
        --state-dir "$DATA_DIR/platform"
        --templates-file "$ETC_DIR/templates.json"
        --listen "$LISTEN_ADDR"
        --public-origin "$PUBLIC_ORIGIN"
        --tls-cert "$TLS_CERT"
        --tls-key "$TLS_KEY"
        --apps-domain "$APPS_DOMAIN"
        --official-sock "$RUN_DIR/official.sock"
        --official-data-dir "$DATA_DIR/official"
    )
    if [[ "$mode" == "all-in-one" ]]; then
        pc_args+=(
            --serve-id "$WORKER_SERVE_ID"
            --bundle-digest "$WORKER_BUNDLE_DIGEST"
            --state-reader-id "$WORKER_READER_ID"
            --serve-sock "$RUN_DIR/api/serve.sock"
            --worker-sock "$RUN_DIR/worker.sock"
            --guest-relay-dir "$DATA_DIR/guest-relay"
            --manifest "$INSTALL_DIR/runtime/runtime-bundle.json"
        )
        if [[ "$ENABLE_WARM_POOL" == "yes" && -n "${WORKER_IMAGE_DIGEST:-}" ]]; then
            pc_args+=(--enable-warm-pool --warm-pool-cpu "$WARM_POOL_CPU" --warm-pool-mem "$WARM_POOL_MEM")
        fi
    fi

    python3 "$HELPER" write-platform-config "${pc_args[@]}" >/dev/null
    chown root:"$SERVICE_USER" "$ETC_DIR/platform.yaml"
    chmod 0640 "$ETC_DIR/platform.yaml"

    info "Validating platformd configuration..." "正在校验 platformd 配置..."
    "$INSTALL_DIR/bin/platformd" -config "$ETC_DIR/platform.yaml" -check-config \
        || die "platformd -check-config failed! Check $ETC_DIR/platform.yaml" \
               "platformd 配置校验失败！请检查 $ETC_DIR/platform.yaml"

    local after_units="network-online.target"
    local supp_groups=""
    if [[ "$mode" == "all-in-one" ]]; then
        after_units="network-online.target deepfork-serve.service"
        supp_groups="SupplementaryGroups=kvm"
    fi

    cat > /etc/systemd/system/deepfork-platformd.service <<EOF
[Unit]
Description=Deepfork-smolvm Control Plane & Web Console
After=$after_units
Wants=network-online.target

[Service]
Type=exec
User=$SERVICE_USER
Group=$SERVICE_USER
$supp_groups
Environment="SANDBOX_OWNER_PASSWORD_FILE=$ETC_DIR/owner-password"
ExecStart=$INSTALL_DIR/bin/platformd -config $ETC_DIR/platform.yaml
UMask=0077
NoNewPrivileges=yes
OOMScoreAdjust=-900
Restart=on-failure
RestartSec=2s

[Install]
WantedBy=multi-user.target
EOF

    systemctl daemon-reload
    systemctl enable deepfork-platformd.service
    systemctl restart deepfork-platformd.service

    info "Waiting for Control Plane API to become ready..." "正在等待控制面 API 就绪..."
    local ctrl_json
    local -a policy_args=()
    if [[ "$mode" == all-in-one ]]; then policy_args+=(--init-local-ratios); fi
    ctrl_json="$(python3 "$HELPER" query-control \
        --config "$ETC_DIR/platform.yaml" \
        --password-file "$ETC_DIR/owner-password" \
        --ca-file "$ETC_DIR/tls/ca.pem" \
        --timeout 45 "${policy_args[@]}")"
    CTRL_INSTALLATION_ID="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["installation_id"])' "$ctrl_json")"
    CTRL_EPOCH="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["control_epoch"])' "$ctrl_json")"
    ok "Control Plane is UP! installation_id=$CTRL_INSTALLATION_ID" "控制面已上线！installation_id=$CTRL_INSTALLATION_ID"
}

# ---- Subcommand Flows ----
cmd_all_in_one() {
    banner "All-in-One Deployment (Control Plane + Local KVM Worker)" "一体机部署（控制面 + 本机 KVM 计算节点）"
    check_tools
    require_root_unless_dry

    prompt_val DATA_DIR "Persistent data directory (VM disks, DB, statepoints)" "持久化数据目录（虚拟机盘、数据库、快照，可填大容量挂载盘）" "$DATA_DIR"
    if [[ -z "$ENABLE_WARM_POOL" ]]; then
        if prompt_yn "Enable Debian template Warm Pool for instant sub-second machine start?" \
                     "是否开启 Debian 模板预热池（实现亚秒级秒开机器）？" "y"; then
            ENABLE_WARM_POOL="yes"
        else
            ENABLE_WARM_POOL="no"
        fi
    fi
    if ! "$NON_INTERACTIVE" && [[ -t 0 ]]; then
        if prompt_yn "Customize broker ceilings? (default 16; local admission starts at 4)" \
                     "是否自定义工作节点超分上限？（默认 16，本地准入默认 4）" "n"; then
            VCPU_OVERSUB=""; MEM_OVERSUB=""; STORAGE_OVERSUB=""
            prompt_val VCPU_OVERSUB "vCPU broker ceiling" "vCPU 超分上限" "16"
            prompt_val MEM_OVERSUB "Memory broker ceiling" "内存超分上限" "16"
            prompt_val STORAGE_OVERSUB "Storage broker ceiling" "存储超分上限" "16"
        fi
    fi

    choose_artifact_source "all-in-one"
    prepare_artifacts
    ensure_service_account_and_dirs "all-in-one"
    install_worker_stack
    install_platformd_stack "all-in-one"

    if "$DRY_RUN"; then
        ok "[DRY-RUN] All-in-One plan complete. Re-run without --dry-run to apply." \
           "[演练] 一体机部署计划预览完成。去掉 --dry-run 即可正式执行。"
        return 0
    fi

    banner "All-in-One Deployment Complete!" "一体机部署完成！"
    say "  Web Console URL : $PUBLIC_ORIGIN" "  Web 控制台地址 : $PUBLIC_ORIGIN"
    say "  Username        : owner" "  初始用户名     : owner"
    say "  Password        : $OWNER_PASSWORD" "  初始密码       : $OWNER_PASSWORD"
    say "  Password file   : $ETC_DIR/owner-password (chmod 0600)" "  密码保存路径   : $ETC_DIR/owner-password（权限 0600）"
    say "  Config file     : $ETC_DIR/platform.yaml" "  配置文件       : $ETC_DIR/platform.yaml"
    say "  Data directory  : $DATA_DIR" "  数据目录       : $DATA_DIR"
    if [[ -f "$ETC_DIR/tls/ca.pem" ]]; then
        say "  Self-signed CA  : $ETC_DIR/tls/ca.pem" "  自签 CA 证书   : $ETC_DIR/tls/ca.pem"
    fi
    printf '\n'
    say "Next steps:" "下一步建议："
    say "  1. Open $PUBLIC_ORIGIN in your browser and sign in as 'owner'." \
        "  1. 浏览器打开 $PUBLIC_ORIGIN，使用 owner 登录 Web 控制台。"
    say "  2. Run 'sudo ./setup.sh status' anytime to inspect service health." \
        "  2. 随时运行 'sudo ./setup.sh status' 查看运行状态。"
    say "  3. Want to add more remote KVM Worker nodes later? Run 'sudo ./setup.sh pair'." \
        "  3. 后续想扩展更多远端 Worker 节点？随时运行 'sudo ./setup.sh pair'。"
}

cmd_control_plane() {
    banner "Control Plane Only Deployment (platformd + Web Console)" "仅控制面部署（platformd + 内嵌 Web 控制台）"
    check_tools
    require_root_unless_dry

    prompt_val DATA_DIR "Persistent data directory (SQLite DB & state)" "持久化数据目录（SQLite 数据库与状态）" "$DATA_DIR"
    choose_artifact_source "control-plane"
    prepare_artifacts
    ensure_service_account_and_dirs "control-plane"
    install_platformd_stack "control-plane"

    if "$DRY_RUN"; then
        ok "[DRY-RUN] Control Plane plan complete." "[演练] 控制面部署计划预览完成。"
        return 0
    fi

    banner "Control Plane Deployment Complete!" "控制面部署完成！"
    say "  Web Console URL : $PUBLIC_ORIGIN" "  Web 控制台地址 : $PUBLIC_ORIGIN"
    say "  Username        : owner" "  初始用户名     : owner"
    say "  Password        : $OWNER_PASSWORD" "  初始密码       : $OWNER_PASSWORD"
    say "  Installation ID : $CTRL_INSTALLATION_ID" "  控制面 ID      : $CTRL_INSTALLATION_ID"
    printf '\n'
    say "Now pair at least one KVM Worker Node so this Control Plane can run machines." \
        "接下来请配对至少一台 KVM Worker 计算节点，控制面即可开始创建和管理沙箱。"
    if ! "$NON_INTERACTIVE" && [[ -t 0 ]]; then
        if prompt_yn "Launch Worker Node pairing wizard right now?" "现在就进入 Worker 节点配对引导吗？" "y"; then
            cmd_pair_wizard
        fi
    fi
}

cmd_worker_node() {
    banner "Worker Node Only Deployment (resourced + smolvm serve + sandbox-node)" "仅计算节点部署（resourced + smolvm serve + sandbox-node）"
    check_tools
    require_root_unless_dry

    prompt_val DATA_DIR "Persistent data directory (VM disks, snapshots, catalog)" "持久化数据目录（虚拟机盘、快照、目录，推荐大容量盘）" "$DATA_DIR"
    if ! "$NON_INTERACTIVE" && [[ -t 0 ]]; then
        if prompt_yn "Customize broker ceilings? (default 16)" \
                     "是否自定义工作节点超分上限？（默认 16）" "n"; then
            VCPU_OVERSUB=""; MEM_OVERSUB=""; STORAGE_OVERSUB=""
            prompt_val VCPU_OVERSUB "vCPU broker ceiling" "vCPU 超分上限" "16"
            prompt_val MEM_OVERSUB "Memory broker ceiling" "内存超分上限" "16"
            prompt_val STORAGE_OVERSUB "Storage broker ceiling" "存储超分上限" "16"
        fi
    fi

    choose_artifact_source "worker-node"
    prepare_artifacts
    ensure_service_account_and_dirs "worker-node"
    install_worker_stack

    if ! "$DRY_RUN"; then
        local node_src=""
        for cand in "$ARTIFACTS_DIR/sandbox-node" "$ARTIFACTS_DIR/bin/sandbox-node"; do
            [[ -f "$cand" ]] && { node_src="$cand"; break; }
        done
        [[ -n "$node_src" ]] || die "sandbox-node binary not found in $ARTIFACTS_DIR" "在 $ARTIFACTS_DIR 中找不到 sandbox-node 二进制"
        install -m 0755 -o root -g root "$node_src" "$INSTALL_DIR/bin/sandbox-node"
        ok "Installed sandbox-node to $INSTALL_DIR/bin/sandbox-node" "已安装 sandbox-node 到 $INSTALL_DIR/bin/sandbox-node"
        # Save worker metadata for later pair-import
        cat > "$ETC_DIR/worker-local.env" <<EOF
WORKER_IMAGE_DIGEST=${WORKER_IMAGE_DIGEST:-}
WORKER_ROOT_GENERATION=selfhost-system-root
EOF
        chmod 0644 "$ETC_DIR/worker-local.env"
    else
        info "[DRY-RUN] Would install sandbox-node binary to $INSTALL_DIR/bin/sandbox-node" \
             "[演练] 将安装 sandbox-node 到 $INSTALL_DIR/bin/sandbox-node"
    fi

    if [[ -n "$PAIR_BUNDLE" ]]; then
        cmd_pair_import
        return 0
    fi

    if "$DRY_RUN"; then
        ok "[DRY-RUN] Worker Node plan complete." "[演练] 计算节点部署计划预览完成。"
        return 0
    fi

    banner "Worker Runtime Ready — Awaiting Control Plane Pairing" "计算节点底层已就绪 — 等待与控制面配对"
    say "  Worker IP      : $(primary_ip)" "  本机 IP        : $(primary_ip)"
    say "  Serve ID       : $WORKER_SERVE_ID" "  Serve 实例 ID  : $WORKER_SERVE_ID"
    say "  Bundle Digest  : $WORKER_BUNDLE_DIGEST" "  Bundle 摘要    : $WORKER_BUNDLE_DIGEST"
    printf '\n'
    say "How to pair this Worker with your Control Plane:" "如何将本节点配对接入控制面："
    say "  Option 1 (Guided): On the Control Plane run 'sudo ./setup.sh pair' and enter this host's IP ($(primary_ip):9443)." \
        "  方式 1（推荐引导）：在控制面运行 'sudo ./setup.sh pair'，填入本机地址（$(primary_ip):9443）。"
    say "  Option 2 (Manual bundle): Copy pair-<worker>.tar.gz here, then run:" \
        "  方式 2（手动导包）：把控制面生成的 pair-<worker>.tar.gz 拷到本机后运行："
    say "    sudo ./setup.sh pair-import --pair-bundle /path/to/pair-<worker>.tar.gz" \
        "    sudo ./setup.sh pair-import --pair-bundle /path/to/pair-<worker>.tar.gz"

    if ! "$NON_INTERACTIVE" && [[ -t 0 ]]; then
        if prompt_yn "Do you already have a pair-<worker>.tar.gz file on this machine to import now?" \
                     "本机现在已经有控制面生成的 pair-<worker>.tar.gz 配对包要直接导入吗？" "n"; then
            cmd_pair_import
        fi
    fi
}

cmd_pair_export() {
    banner "Control Plane: Generate Worker Pairing Bundle" "控制面：生成 Worker 配对包"
    check_tools
    require_root_unless_dry

    prompt_val WORKER_ID "New Worker ID (e.g. worker-a, worker-b)" "新 Worker 节点 ID（如 worker-a、worker-b）" "worker-b"
    prompt_val WORKER_NAME "Display name for Worker" "Worker 节点显示名称" "$WORKER_ID"
    prompt_val WORKER_ENDPOINT "Worker reachable IP:port for sandbox-node (e.g. 10.10.0.113:9443)" "Worker 节点 sandbox-node 监听地址 IP:端口（如 10.10.0.113:9443）" ""
    [[ -n "$WORKER_ENDPOINT" ]] || die "--worker-endpoint is required (e.g. 10.10.0.113:9443)" "必须填写 --worker-endpoint（如 10.10.0.113:9443）"
    prompt_val RUNTIME_ID "Global runtime_instance_id" "全局 runtime_instance_id" "runtime-${WORKER_ID}"
    local default_out="/tmp/pair-${WORKER_ID}.tar.gz"
    prompt_val PAIR_BUNDLE "Output path for pairing bundle" "配对包输出路径" "$default_out"

    if "$DRY_RUN"; then
        info "[DRY-RUN] Would issue mTLS cert for $WORKER_ID ($WORKER_ENDPOINT) and write $PAIR_BUNDLE" \
             "[演练] 将为 $WORKER_ID（$WORKER_ENDPOINT）签发 mTLS 证书并输出配对包 $PAIR_BUNDLE"
        return 0
    fi

    [[ -f "$ETC_DIR/platform.yaml" ]] || die "Control plane config not found at $ETC_DIR/platform.yaml" "未找到控制面配置：$ETC_DIR/platform.yaml"
    [[ -f "$ETC_DIR/owner-password" ]] || die "Owner password file not found at $ETC_DIR/owner-password" "未找到管理员密码文件：$ETC_DIR/owner-password"

    python3 "$HELPER" pair-export \
        --config "$ETC_DIR/platform.yaml" \
        --password-file "$ETC_DIR/owner-password" \
        --tls-dir "$ETC_DIR/tls" \
        --worker-id "$WORKER_ID" \
        --worker-name "$WORKER_NAME" \
        --worker-endpoint "$WORKER_ENDPOINT" \
        --runtime-id "$RUNTIME_ID" \
        --out "$PAIR_BUNDLE" >/dev/null

    chown root:"$SERVICE_USER" "$ETC_DIR/tls/"*
    chmod 0640 "$ETC_DIR/tls/"*.key
    ok "Pairing bundle created: $PAIR_BUNDLE (chmod 0600)" "配对包已生成：$PAIR_BUNDLE（权限 0600）"

    # Offer Option B (automated SSH) or Option A (manual copy)
    local use_ssh=false
    if [[ -n "$SSH_TARGET" ]]; then
        use_ssh=true
    elif ! "$NON_INTERACTIVE" && [[ -t 0 ]]; then
        printf '\n'
        say "How would you like to complete pairing with $WORKER_ID?" "接下来你希望用哪种方式完成 $WORKER_ID 的配对？"
        say "  [1] Automated over SSH (push bundle, run pair-import remotely, pull receipt & bind automatically)" \
            "  [1] 通过 SSH 一键全自动配对（自动发包 → 远端导入启动 → 拉回回执 → 自动绑定上线）"
        say "  [2] Manual copy (show exact commands to run on the Worker host)" \
            "  [2] 手动拷贝文件（打印清晰的 3 步命令，适合无 SSH 直连/跳板机环境）"
        local pmode=""
        read -r -p "$(msg 'Select pairing method [1]: ' '请选择配对方式 [1]：')" pmode || true
        if [[ -z "$pmode" || "$pmode" == "1" ]]; then
            local ep_host="${WORKER_ENDPOINT%:*}"
            prompt_val SSH_TARGET "SSH target on Worker host (e.g. root@${ep_host})" "Worker 节点 SSH 地址（如 root@${ep_host}）" "root@${ep_host}"
            use_ssh=true
        fi
    fi

    if "$use_ssh"; then
        pair_via_ssh
    else
        printf '\n'
        say "Manual Pairing Steps (Option A):" "手动配对 3 步走（思路 A）："
        say "  Step 1: Copy $PAIR_BUNDLE to the Worker host:" "  第 1 步：把 $PAIR_BUNDLE 拷贝到 Worker 主机："
        say "    scp $PAIR_BUNDLE <user>@${WORKER_ENDPOINT%:*}:/tmp/pair-${WORKER_ID}.tar.gz" \
            "    scp $PAIR_BUNDLE <user>@${WORKER_ENDPOINT%:*}:/tmp/pair-${WORKER_ID}.tar.gz"
        say "  Step 2: On the Worker host (after installing worker-node), run:" "  第 2 步：在 Worker 主机上（需先装好 worker-node）运行："
        say "    sudo ./setup.sh pair-import --pair-bundle /tmp/pair-${WORKER_ID}.tar.gz" \
            "    sudo ./setup.sh pair-import --pair-bundle /tmp/pair-${WORKER_ID}.tar.gz"
        say "  Step 3: Copy /tmp/node-ready-${WORKER_ID}.json back here and run:" "  第 3 步：把 Worker 生成的 /tmp/node-ready-${WORKER_ID}.json 拷回本机并运行："
        say "    sudo ./setup.sh pair-bind --receipt /tmp/node-ready-${WORKER_ID}.json" \
            "    sudo ./setup.sh pair-bind --receipt /tmp/node-ready-${WORKER_ID}.json"
    fi
}

pair_via_ssh() {
    local remote_pair="/tmp/pair-${WORKER_ID}.tar.gz"
    local remote_receipt="/tmp/node-ready-${WORKER_ID}.json"
    local local_receipt="/tmp/node-ready-${WORKER_ID}.json"

    info "Uploading pairing bundle to $SSH_TARGET:$remote_pair..." "正在上传配对包到 $SSH_TARGET:$remote_pair..."
    scp "$PAIR_BUNDLE" "${SSH_TARGET}:${remote_pair}"

    info "Checking remote Worker setup.sh and running pair-import on $SSH_TARGET..." \
         "正在远端 $SSH_TARGET 执行 pair-import..."
    local remote_dir="/tmp/deepfork-remote-setup"
    ssh "$SSH_TARGET" "mkdir -p $remote_dir/packaging/install/selfhost"
    scp "$SCRIPT_DIR/setup.sh" "${SSH_TARGET}:${remote_dir}/setup.sh"
    scp "$HELPER" "${SSH_TARGET}:${remote_dir}/packaging/install/selfhost/selfhost_helper.py"
    ssh "$SSH_TARGET" "chmod +x ${remote_dir}/setup.sh && sudo ${remote_dir}/setup.sh pair-import --lang $LANG_CODE --yes --install-dir '$INSTALL_DIR' --etc-dir '$ETC_DIR' --data-dir '$DATA_DIR' --run-dir '$RUN_DIR' --pair-bundle '$remote_pair' --receipt '$remote_receipt' && rm -f '$remote_pair'"

    info "Fetching Worker receipt from $SSH_TARGET:$remote_receipt..." "正在从 $SSH_TARGET 拉回 Worker 回执..."
    scp "${SSH_TARGET}:${remote_receipt}" "$local_receipt"
    ssh "$SSH_TARGET" "rm -f '$remote_receipt'" || true
    rm -f "$PAIR_BUNDLE"

    RECEIPT_FILE="$local_receipt"
    cmd_pair_bind
}

cmd_pair_import() {
    banner "Worker Node: Import Pairing Bundle & Start sandbox-node" "计算节点：导入配对包并启动 sandbox-node"
    check_tools
    require_root_unless_dry

    prompt_val PAIR_BUNDLE "Path to pair-<worker>.tar.gz from Control Plane" "控制面生成的 pair-<worker>.tar.gz 路径" ""
    [[ -n "$PAIR_BUNDLE" ]] || die "--pair-bundle is required" "必须提供 --pair-bundle 参数"

    local default_receipt="/tmp/node-ready.json"
    if [[ "$PAIR_BUNDLE" =~ pair-([^/]+)\.tar\.gz$ ]]; then
        default_receipt="/tmp/node-ready-${BASH_REMATCH[1]}.json"
    fi
    prompt_val RECEIPT_FILE "Output path for Worker ready receipt JSON" "Worker 就绪回执 JSON 输出路径" "$default_receipt"

    if "$DRY_RUN"; then
        info "[DRY-RUN] Would import $PAIR_BUNDLE into $ETC_DIR/node.yaml, start deepfork-node.service, and write $RECEIPT_FILE" \
             "[演练] 将导入 $PAIR_BUNDLE 生成 $ETC_DIR/node.yaml、启动 deepfork-node.service 并输出回执 $RECEIPT_FILE"
        return 0
    fi

    [[ -f "$PAIR_BUNDLE" ]] || die "Pairing bundle not found: $PAIR_BUNDLE" "找不到配对包：$PAIR_BUNDLE"
    [[ -S "$RUN_DIR/api/serve.sock" ]] || die "Worker serve socket not found ($RUN_DIR/api/serve.sock). Run 'sudo ./setup.sh worker-node' first." \
                                         "未找到 Worker socket（$RUN_DIR/api/serve.sock），请先运行 'sudo ./setup.sh worker-node'。"

    local img_digest="" root_gen="selfhost-system-root"
    if [[ -f "$ETC_DIR/worker-local.env" ]]; then
        # shellcheck disable=SC1090
        source "$ETC_DIR/worker-local.env"
        img_digest="${WORKER_IMAGE_DIGEST:-}"
        root_gen="${WORKER_ROOT_GENERATION:-selfhost-system-root}"
    fi

    local imp_json
    imp_json="$(python3 "$HELPER" pair-import \
        --pair-bundle "$PAIR_BUNDLE" \
        --tls-dir "$ETC_DIR/tls/node" \
        --serve-sock "$RUN_DIR/api/serve.sock" \
        --worker-sock "$RUN_DIR/worker.sock" \
        --guest-relay-dir "$DATA_DIR/guest-relay" \
        --manifest "$INSTALL_DIR/runtime/runtime-bundle.json" \
        --node-state-dir "$DATA_DIR/node" \
        --node-config "$ETC_DIR/node.yaml" \
        --root-generation-id "$root_gen" \
        --image-digest "$img_digest" \
        --receipt-out "$RECEIPT_FILE")"

    chown -R root:"$SERVICE_USER" "$ETC_DIR/tls/node"
    chmod 0640 "$ETC_DIR/tls/node/node.key" "$ETC_DIR/node.yaml"
    chown root:"$SERVICE_USER" "$ETC_DIR/node.yaml"

    cat > /etc/systemd/system/deepfork-node.service <<EOF
[Unit]
Description=Deepfork-smolvm Worker Node Gateway (mTLS)
After=deepfork-serve.service
Requires=deepfork-serve.service

[Service]
Type=exec
User=$SERVICE_USER
Group=$SERVICE_USER
SupplementaryGroups=kvm
ExecStart=$INSTALL_DIR/bin/sandbox-node -config $ETC_DIR/node.yaml
UMask=0077
NoNewPrivileges=yes
OOMScoreAdjust=-900
Restart=on-failure
RestartSec=2s

[Install]
WantedBy=multi-user.target
EOF

    systemctl daemon-reload
    systemctl enable deepfork-node.service
    systemctl restart deepfork-node.service

    local wid
    wid="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["worker_id"])' "$imp_json")"
    ok "sandbox-node is running for worker '$wid'!" "节点 '$wid' 的 sandbox-node 已启动！"
    say "  Receipt file: $RECEIPT_FILE" "  就绪回执文件：$RECEIPT_FILE"
    say "  Copy this receipt back to the Control Plane and run:" "  请将该回执文件拷回控制面并运行："
    say "    sudo ./setup.sh pair-bind --receipt $RECEIPT_FILE" \
        "    sudo ./setup.sh pair-bind --receipt $RECEIPT_FILE"
}

cmd_pair_bind() {
    banner "Control Plane: Bind Paired Worker Node" "控制面：绑定已配对的 Worker 节点"
    check_tools
    require_root_unless_dry

    prompt_val RECEIPT_FILE "Path to node-ready-<worker>.json from Worker host" "Worker 生成的 node-ready-<worker>.json 回执路径" ""
    [[ -n "$RECEIPT_FILE" ]] || die "--receipt is required" "必须提供 --receipt 参数"

    if "$DRY_RUN"; then
        info "[DRY-RUN] Would merge $RECEIPT_FILE into $ETC_DIR/platform.yaml, validate config, restart platformd, and wait for Worker ready" \
             "[演练] 将把 $RECEIPT_FILE 合入 $ETC_DIR/platform.yaml、校验配置、重启 platformd 并等待 Worker 变为 ready"
        return 0
    fi

    [[ -f "$RECEIPT_FILE" ]] || die "Receipt file not found: $RECEIPT_FILE" "找不到回执文件：$RECEIPT_FILE"
    [[ -f "$ETC_DIR/platform.yaml" ]] || die "Control plane config not found: $ETC_DIR/platform.yaml" "未找到控制面配置：$ETC_DIR/platform.yaml"

    cp -a "$ETC_DIR/platform.yaml" "$ETC_DIR/platform.yaml.bak"
    local bind_json
    bind_json="$(python3 "$HELPER" pair-bind \
        --config "$ETC_DIR/platform.yaml" \
        --receipt "$RECEIPT_FILE" \
        --tls-dir "$ETC_DIR/tls" \
        --manifests-dir "$ETC_DIR/worker-manifests")"
    chown root:"$SERVICE_USER" "$ETC_DIR/platform.yaml" "$ETC_DIR/worker-manifests/"* "$ETC_DIR/templates.json"
    chmod 0640 "$ETC_DIR/platform.yaml"

    if ! "$INSTALL_DIR/bin/platformd" -config "$ETC_DIR/platform.yaml" -check-config; then
        mv -f "$ETC_DIR/platform.yaml.bak" "$ETC_DIR/platform.yaml"
        die "Config validation failed after binding worker; restored previous platform.yaml." \
            "绑定节点后配置校验失败，已自动回滚原 platform.yaml。"
    fi
    rm -f "$ETC_DIR/platform.yaml.bak"

    info "Restarting deepfork-platformd.service..." "正在重启 deepfork-platformd.service..."
    systemctl restart deepfork-platformd.service

    local wid
    wid="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["bound_worker"])' "$bind_json")"
    info "Waiting for Worker '$wid' to handshake and report ready..." "正在等待 Worker '$wid' 完成 mTLS 握手并进入 ready 状态..."
    python3 "$HELPER" query-control \
        --config "$ETC_DIR/platform.yaml" \
        --password-file "$ETC_DIR/owner-password" \
        --ca-file "$ETC_DIR/tls/ca.pem" \
        --wait-worker "$wid" \
        --timeout 45 >/dev/null
    ok "Worker '$wid' is ONLINE and READY in Control Plane!" "Worker '$wid' 已成功上线并就绪！"
}

cmd_pair_wizard() {
    banner "Multi-Node Pairing Wizard (Control Plane <-> Worker Node)" "多机配对引导（控制面 ↔ Worker 计算节点）"
    say "  [1] Control Plane: Add a new Worker Node (generate bundle + optional SSH auto-pair)" \
        "  [1] 我在控制面：接入一台新 Worker 节点（生成配对包，支持 SSH 一键全自动或手动 3 步）"
    say "  [2] Worker Node:   Import a pairing bundle from Control Plane" \
        "  [2] 我在 Worker 节点：导入控制面生成的配对包并启动 sandbox-node"
    say "  [3] Control Plane: Finish binding a Worker receipt (node-ready-<id>.json)" \
        "  [3] 我在控制面：导入 Worker 回执完成最后一步绑定上线"
    local c=""
    read -r -p "$(msg 'Select action [1]: ' '请选择操作 [1]：')" c || true
    case "${c:-1}" in
        1) cmd_pair_export ;;
        2) cmd_pair_import ;;
        3) cmd_pair_bind ;;
        *) die "Invalid selection: $c" "无效选择：$c" ;;
    esac
}

cmd_status() {
    banner "Deepfork-smolvm Deployment Status" "Deepfork-smolvm 运行状态"
    local units=(smolvmdeep.slice deepfork-resourced.service deepfork-serve.service deepfork-node.service deepfork-platformd.service)
    for u in "${units[@]}"; do
        local st="not-installed"
        if command -v systemctl >/dev/null 2>&1 && systemctl list-unit-files "$u" --no-legend 2>/dev/null | grep -q .; then
            st="$(systemctl is-active "$u" 2>/dev/null || true)"
        fi
        printf '  %-30s %s\n' "$u" "$st"
    done
    if [[ -f "$ETC_DIR/platform.yaml" ]]; then
        local origin
        origin="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["api"]["public_origin"])' "$ETC_DIR/platform.yaml" 2>/dev/null || true)"
        [[ -n "$origin" ]] && say "  Console URL: $origin" "  控制台地址：$origin"
    fi
    if [[ -r /sys/kernel/smolvm_cow/abi ]]; then
        ok "Auto Fork Engine: Kernel CoW Fork (/sys/kernel/smolvm_cow/abi present)" "自动 Fork 引擎：Kernel CoW Fork（已检测到内核 ABI）"
    else
        info "Auto Fork Engine: Native Fork (stock Linux host kernel)" "自动 Fork 引擎：Native Fork（原版宿主机内核）"
    fi
}

cmd_uninstall() {
    banner "Uninstall Deepfork-smolvm Self-Hosted Services" "卸载 Deepfork-smolvm 自托管服务"
    require_root_unless_dry
    local purge=false
    if [[ "$KEEP_DATA" == "no" ]]; then
        purge=true
    elif [[ "$KEEP_DATA" != "yes" ]]; then
        if prompt_yn "Also DELETE persistent data & configs ($DATA_DIR and $ETC_DIR)? (WARNING: removes all VMs & DB)" \
                     "是否同时彻底删除数据与配置目录（$DATA_DIR 和 $ETC_DIR）？（警告：会删除所有虚拟机和数据库）" "n"; then
            purge=true
        fi
    fi

    if "$DRY_RUN"; then
        info "[DRY-RUN] Would stop & remove deepfork-*.service, smolvmdeep.slice, $INSTALL_DIR" \
             "[演练] 将停止并删除 deepfork-*.service、smolvmdeep.slice 和 $INSTALL_DIR"
        "$purge" && info "[DRY-RUN] Would purge $DATA_DIR and $ETC_DIR" "[演练] 将同时清空 $DATA_DIR 和 $ETC_DIR"
        return 0
    fi

    for u in deepfork-platformd.service deepfork-node.service deepfork-serve.service deepfork-resourced.service; do
        systemctl disable --now "$u" 2>/dev/null || true
        rm -f "/etc/systemd/system/$u"
    done
    systemctl stop smolvmdeep.slice 2>/dev/null || true
    rm -f /etc/systemd/system/smolvmdeep.slice /etc/tmpfiles.d/deepfork-smolvm.conf
    systemctl daemon-reload
    rm -rf "$INSTALL_DIR" "$RUN_DIR"
    if "$purge"; then
        rm -rf "$DATA_DIR" "$ETC_DIR"
        ok "Services, binaries, configs, and persistent data removed." "服务、二进制、配置与数据目录已全部清理完成。"
    else
        ok "Services and binaries removed. Preserved $DATA_DIR and $ETC_DIR." "服务与二进制已卸载，已保留数据目录 $DATA_DIR 与配置 $ETC_DIR。"
    fi
}

interactive_main_menu() {
    banner "Deepfork-smolvm Server Deployment Menu" "Deepfork-smolvm 服务端一键部署菜单"
    say "  [1] All-in-One           (Control Plane + local KVM Worker on this host)" \
        "  [1] 一体机部署           （本机同时安装控制面 + KVM 计算节点，推荐单机体验）"
    say "  [2] Control Plane Only   (platformd + embedded Web UI, pair remote Workers)" \
        "  [2] 仅安装控制面         （只装 platformd + Web 控制台，用于管理多台远端 Worker）"
    say "  [3] Worker Node Only     (KVM Worker runtime + sandbox-node, pair to Control Plane)" \
        "  [3] 仅安装计算节点       （只装 KVM Worker 引擎 + sandbox-node，供控制面接入）"
    say "  [4] Multi-Node Pairing   (Pair Control Plane <-> Worker Node via SSH or bundle)" \
        "  [4] 多机配对引导         （控制面 ↔ Worker 节点 mTLS 配对，支持 SSH 自动或手动包）"
    say "  [5] Host Doctor          (Read-only KVM, cgroup v2 & Kernel CoW preflight)" \
        "  [5] 宿主机环境体检       （只读检测 KVM、cgroup v2、内存与自动 Fork 引擎）"
    say "  [6] Kernel CoW Wizard    (Optional host kernel install / safe rollback)" \
        "  [6] Kernel CoW 内核向导  （可选安装/安全回滚 6.18.65-smolvm-cow-canary 宿主内核）"
    say "  [7] Service Status       (Inspect installed services & console URL)" \
        "  [7] 查看服务状态         （检查各 systemd 服务、引擎与访问地址）"
    say "  [8] Uninstall            (Stop & remove services cleanly)" \
        "  [8] 卸载清理             （停止并卸载服务，可选保留或清理数据盘）"
    say "  [0] Exit" "  [0] 退出"
    printf '\n'
    local choice=""
    read -r -p "$(msg 'Select an option [1]: ' '请选择 [1]：')" choice || true
    case "${choice:-1}" in
        1) cmd_all_in_one ;;
        2) cmd_control_plane ;;
        3) cmd_worker_node ;;
        4) cmd_pair_wizard ;;
        5) bash "$DOCTOR" ;;
        6) bash "$KCOW_WIZARD" ;;
        7) cmd_status ;;
        8) cmd_uninstall ;;
        0|q|Q) exit 0 ;;
        *) die "Invalid selection: $choice" "无效选择：$choice" ;;
    esac
}

# ---- Entrypoint ----
[[ -f "$HELPER" ]] || die "Missing helper script: $HELPER" "缺少辅助脚本：$HELPER"

if [[ -z "$SUBCMD" ]]; then
    select_language_interactive
    interactive_main_menu
else
    case "$SUBCMD" in
        all-in-one) cmd_all_in_one ;;
        control-plane) cmd_control_plane ;;
        worker-node) cmd_worker_node ;;
        pair) cmd_pair_wizard ;;
        pair-export) cmd_pair_export ;;
        pair-import) cmd_pair_import ;;
        pair-bind) cmd_pair_bind ;;
        doctor) bash "$DOCTOR" ;;
        kernel-cow) bash "$KCOW_WIZARD" ;;
        status) cmd_status ;;
        uninstall) cmd_uninstall ;;
    esac
fi

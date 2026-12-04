package deployops

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	All         = "all-in-one"
	Control     = "control-plane"
	Worker      = "worker-node"
	DefaultTag  = "v2026.12.05-boxd-tui-r18"
	DefaultRepo = "Zhenyu-Sun-86587/platform-smolvm"
)

type Options struct {
	TagExplicit                                                                 bool
	Command, Lang, Install, Etc, Data, Run, Artifacts, Tag, Repo                string
	Listen, Origin, AppsDomain, Cert, Key, User, Password, SystemImage          string
	Warm, Huge, KSM, Dry, Yes, Purge, Apply, Rollback, Promote, Verify          bool
	WarmCPU, WarmMem, CPU, Mem, Storage                                         int
	WorkerID, WorkerName, Endpoint, RuntimeID, Bundle, Receipt, SSH, Deb, Stock string
}

func Defaults() Options {
	lang := "en"
	for _, k := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if v := os.Getenv(k); v != "" {
			if strings.HasPrefix(strings.ToLower(v), "zh") {
				lang = "zh"
			}
			break
		}
	}
	return Options{Lang: lang, Install: "/opt/deepfork-smolvm", Etc: "/etc/deepfork-smolvm", Data: "/var/lib/deepfork-smolvm", Run: "/run/deepfork-smolvm", Tag: DefaultTag, Repo: DefaultRepo,
		Listen: "0.0.0.0:8443", User: "owner", Warm: true, Purge: true, WarmCPU: 2, WarmMem: 2048, CPU: 16, Mem: 16, Storage: 16, WorkerID: "worker-b"}
}

func T(lang, en, zh string) string {
	if lang == "zh" {
		return zh
	}
	return en
}
func IsRole(cmd string) bool      { return cmd == All || cmd == Control || cmd == Worker }
func HasWorker(role string) bool  { return role == All || role == Worker }
func HasConsole(role string) bool { return role == All || role == Control }
func RoleName(role, lang string) string {
	switch role {
	case All:
		return T(lang, "All-in-One", "一体机部署")
	case Control:
		return T(lang, "Control Plane Only", "仅控制面部署")
	case Worker:
		return T(lang, "Worker Node Only", "仅算力节点部署")
	}
	return T(lang, "Fresh host", "尚未部署")
}

func CheckPassword(s string) error {
	if s != "" && (utf8.RuneCountInString(s) < 8 || len(s) > 1024 || strings.IndexFunc(s, unicode.IsControl) >= 0) {
		return errors.New("use 8 or more characters (maximum 1024 bytes), or leave the password empty")
	}
	return nil
}

func NewPassword() (string, error) {
	var b [24]byte
	_, err := rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:]), err
}

func Address(input, listen string) (string, error) {
	_, port, e := net.SplitHostPort(listen)
	if e != nil || !validPort(port) {
		return "", fmt.Errorf("invalid listen address %q", listen)
	}
	input = strings.TrimSpace(input)
	explicit := strings.Contains(input, "://")
	if !explicit {
		if ip := net.ParseIP(strings.Trim(input, "[]")); ip != nil {
			input = net.JoinHostPort(ip.String(), port)
		}
		input = "https://" + input
	}
	u, e := url.Parse(input)
	if e != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("enter a host, IP address or HTTP(S) origin")
	}
	host := u.Hostname()
	if net.ParseIP(host) == nil && !hostName.MatchString(host) {
		return "", fmt.Errorf("invalid host %q", host)
	}
	if u.Port() != "" && !validPort(u.Port()) {
		return "", errors.New("port must be in 1..65535")
	}
	if !explicit && u.Port() == "" {
		u.Host = net.JoinHostPort(host, port)
	}
	u.Path = ""
	return u.String(), nil
}
func validPort(s string) bool { n, e := strconv.Atoi(s); return e == nil && n >= 1 && n <= 65535 }

var hostName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)
var repoName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]*/[A-Za-z0-9_-][A-Za-z0-9_.-]*$`)
var identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
var unitPath = regexp.MustCompile(`^(/[A-Za-z0-9._+-]+)+$`)
var sshName = regexp.MustCompile(`^([a-zA-Z0-9_.-]+@)?([a-zA-Z0-9][a-zA-Z0-9.-]*|\[[0-9a-fA-F:]+\])$`)

func (o *Options) Validate() error {
	if o.Lang != "en" && o.Lang != "zh" {
		return errors.New("--lang expects zh or en")
	}
	if !identifier.MatchString(o.Tag) || !repoName.MatchString(o.Repo) {
		return errors.New("invalid release tag or repository")
	}
	dirs := []string{o.Install, o.Etc, o.Data, o.Run}
	for i, p := range dirs {
		// These trees are owned by setup and removed as trees during uninstall.
		if !unitPath.MatchString(p) || p != filepath.Clean(p) || strings.Count(p, "/") < 2 {
			return fmt.Errorf("expected a dedicated absolute directory, got %q", p)
		}
		for _, q := range dirs[:i] {
			if p == q || strings.HasPrefix(p, q+"/") || strings.HasPrefix(q, p+"/") {
				return errors.New("installation directories must be separate")
			}
		}
	}
	if o.WarmCPU < 1 || o.WarmCPU > 255 || o.WarmMem < 128 || o.CPU < 1 || o.Mem < 1 || o.Storage < 1 {
		return errors.New("invalid warm pool size or broker ceiling")
	}
	if (o.Cert == "") != (o.Key == "") {
		return errors.New("set both --tls-cert and --tls-key")
	}
	if o.User == "" || strings.TrimSpace(o.User) != o.User || len(o.User) > 128 || strings.IndexFunc(o.User, unicode.IsControl) >= 0 {
		return errors.New("enter a valid owner username (up to 128 bytes)")
	}
	if err := CheckPassword(o.Password); err != nil {
		return err
	}
	if o.Origin != "" {
		u, err := Address(o.Origin, o.Listen)
		if err != nil {
			return err
		}
		o.Origin = u
	}
	if !identifier.MatchString(o.WorkerID) {
		return errors.New("invalid worker ID")
	}
	if o.SSH != "" && !sshName.MatchString(o.SSH) {
		return errors.New("expected --ssh-target [user@]host")
	}
	if o.Command == "pair-export" {
		h, p, e := net.SplitHostPort(o.Endpoint)
		if e != nil || !validPort(p) || (net.ParseIP(h) == nil && !hostName.MatchString(h)) {
			return errors.New("set --worker-endpoint HOST:PORT")
		}
		if o.WorkerName == "" {
			o.WorkerName = o.WorkerID
		}
		if o.RuntimeID == "" {
			o.RuntimeID = "runtime-" + o.WorkerID
		}
		if o.Bundle == "" {
			o.Bundle = filepath.Join(os.TempDir(), "pair-"+o.WorkerID+".tar.gz")
		}
	}
	if o.Command == "pair-import" {
		if o.Bundle == "" {
			return errors.New("set --pair-bundle FILE")
		}
		if o.Receipt == "" {
			name := "node-ready"
			base := filepath.Base(o.Bundle)
			if strings.HasPrefix(base, "pair-") && strings.HasSuffix(base, ".tar.gz") {
				name += "-" + strings.TrimSuffix(strings.TrimPrefix(base, "pair-"), ".tar.gz")
			}
			o.Receipt = filepath.Join(os.TempDir(), name+".json")
		}
	}
	if o.Command == "pair-bind" && o.Receipt == "" {
		return errors.New("set --receipt FILE")
	}
	if o.Promote && o.Rollback || o.Verify && (o.Promote || o.Rollback || o.Apply) || o.Apply && o.Dry {
		return errors.New("conflicting kernel modes")
	}
	return nil
}

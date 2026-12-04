package config

import (
	"errors"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

type DomainIngress struct {
	Mode         string `yaml:"mode"`
	DNSResolver  string `yaml:"dns_verify_resolver"`
	CertFile     string `yaml:"intermediate_cert_file"`
	KeyFile      string `yaml:"intermediate_key_file" json:"-"`
	RootFile     string `yaml:"root_cert_file"`
	DirectoryURL string `yaml:"acme_directory_url"`
	Email        string `yaml:"acme_email"`
}

type BotIngress struct {
	SiteKey    string `yaml:"site_key"`
	SecretFile string `yaml:"secret_file" json:"-"`
	Hostname   string `yaml:"hostname"`
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func DNSHostname(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") || net.ParseIP(host) != nil {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func (c Config) validateIngress() error {
	if c.Gateway.RawPublicHost != "" {
		if !DNSHostname(c.Gateway.RawPublicHost) && net.ParseIP(c.Gateway.RawPublicHost) == nil || c.Gateway.RawLimit < 1 {
			return errors.New("invalid raw ingress host or limit")
		}
		r := c.Gateway.RawPortRange
		for _, other := range [][]int{c.Gateway.BackendRange, c.Gateway.TCPRange} {
			if r[0] <= other[1] && other[0] <= r[1] {
				return errors.New("raw ingress port range must be separate from reserved ranges")
			}
		}
	}
	d := c.Gateway.Domains
	if d.Mode != "" && (c.Gateway.AppsDomain == "" || c.API.TLSCert == "") {
		return errors.New("custom domains require the applications domain and platform TLS")
	}
	if d.DNSResolver != "" {
		host, port, err := net.SplitHostPort(d.DNSResolver)
		if err != nil || net.ParseIP(host) == nil || port == "" {
			return errors.New("custom domain DNS resolver requires an IP and port")
		}
	}
	switch d.Mode {
	case "":
	case "local_ca":
		for _, path := range []string{d.CertFile, d.KeyFile, d.RootFile} {
			if !filepath.IsAbs(path) {
				return errors.New("local domain CA requires absolute certificate, key, and root paths")
			}
		}
	case "acme":
		if d.DirectoryURL != "" {
			u, err := url.Parse(d.DirectoryURL)
			if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
				return errors.New("ACME directory must be an HTTPS URL")
			}
		}
	default:
		return errors.New("invalid custom domain mode")
	}
	if named := c.Gateway.NamedServiceTLS; named.Mode != "" {
		if named.Mode != "local_ca" || c.Gateway.AppsDomain == "" || c.API.TLSCert == "" ||
			!filepath.IsAbs(named.CertFile) || !filepath.IsAbs(named.KeyFile) || !filepath.IsAbs(named.RootFile) {
			return errors.New("named service TLS requires the applications domain, platform TLS, and an absolute local CA chain")
		}
	}
	b := c.Gateway.Bot
	if b.SiteKey != "" || b.SecretFile != "" || b.Hostname != "" {
		if !DNSHostname(b.Hostname) || b.SiteKey == "" || !filepath.IsAbs(b.SecretFile) || c.Gateway.AppsDomain == "" || c.API.TLSCert == "" ||
			b.Hostname != c.Gateway.AppsDomain {
			return errors.New("bot protection requires a site key, secret file, and the applications domain as hostname on the widget")
		}
	}
	return nil
}

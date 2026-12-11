//go:build linux && cgo

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

type deployProxyConfig struct {
	Listen         string `yaml:"listen"`
	Upstream       string `yaml:"upstream"`
	TLSCertificate string `yaml:"tls_cert_file"`
	TLSKey         string `yaml:"tls_key_file"`
	UpstreamCA     string `yaml:"upstream_ca_file"`
	upstream       *url.URL
	transport      *http.Transport
}

func loadDeployProxy(path string) (deployProxyConfig, error) {
	var cfg deployProxyConfig
	f, err := os.Open(path)
	if err != nil {
		return cfg, err
	}
	defer f.Close()
	const bound = 1 << 20
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > bound {
		return cfg, errors.New("proxy config must be a regular file of at most 1 MiB")
	}
	decoder := yaml.NewDecoder(io.LimitReader(f, bound))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, errors.New("invalid proxy configuration")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return cfg, errors.New("expected one proxy configuration document")
	}
	host, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil || host == "" || port == "" || port == "0" {
		return cfg, errors.New("proxy requires an explicit TCP host and port")
	}
	u, err := url.Parse(cfg.Upstream)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "http" && u.Scheme != "https") {
		return cfg, errors.New("proxy upstream must be a fixed HTTP or HTTPS origin")
	}
	cfg.upstream = u
	cfg.transport = http.DefaultTransport.(*http.Transport).Clone()
	cfg.transport.Proxy = nil
	cfg.transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.UpstreamCA != "" {
		data, err := os.ReadFile(cfg.UpstreamCA)
		if err != nil {
			return cfg, err
		}
		pool := x509.NewCertPool()
		if u.Scheme != "https" || !pool.AppendCertsFromPEM(data) {
			return cfg, errors.New("proxy upstream CA requires valid PEM and an HTTPS upstream")
		}
		cfg.transport.TLSClientConfig.RootCAs = pool
	}
	if cfg.TLSCertificate != "" || cfg.TLSKey != "" {
		if _, err := tls.LoadX509KeyPair(cfg.TLSCertificate, cfg.TLSKey); err != nil {
			return cfg, errors.New("proxy TLS certificate and key are invalid")
		}
	}
	return cfg, nil
}

func deployProxyCommand() *cobra.Command {
	var path string
	cmd := &cobra.Command{
		Use: "serve-proxy", Hidden: true, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadDeployProxy(path)
			if err != nil {
				return err
			}
			proxy := &httputil.ReverseProxy{
				Transport: cfg.transport,
				Rewrite: func(r *httputil.ProxyRequest) {
					r.SetURL(cfg.upstream)
					r.Out.Host = r.In.Host
					r.SetXForwarded()
				},
			}
			srv := &http.Server{Addr: cfg.Listen, Handler: proxy, ReadHeaderTimeout: 5 * time.Second,
				IdleTimeout: 2 * time.Minute, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
			stop := context.AfterFunc(cmd.Context(), func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_ = srv.Shutdown(ctx)
			})
			defer stop()
			if cfg.TLSCertificate != "" {
				err = srv.ListenAndServeTLS(cfg.TLSCertificate, cfg.TLSKey)
			} else {
				err = srv.ListenAndServe()
			}
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		},
	}
	cmd.Flags().StringVar(&path, "config", "", "Managed proxy configuration")
	return cmd
}

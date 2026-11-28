package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type S3Config struct {
	Endpoint           string `yaml:"endpoint" json:"-"`
	Region             string `yaml:"region" json:"-"`
	Bucket             string `yaml:"bucket" json:"-"`
	Prefix             string `yaml:"prefix" json:"-"`
	AddressStyle       string `yaml:"address_style" json:"-"`
	CAFile             string `yaml:"ca_file" json:"-"`
	Version            string `yaml:"version" json:"-"`
	AccessKeyIDEnv     string `yaml:"access_key_id_env" json:"-"`
	SecretAccessKeyEnv string `yaml:"secret_access_key_env" json:"-"`
	SessionTokenEnv    string `yaml:"session_token_env" json:"-"`
	StageDir           string `yaml:"stage_dir" json:"-"`
}

type s3Backend struct {
	endpoint                url.URL
	region, bucket, prefix  string
	access, secret, session string
	pathStyle               bool
	stageDir                string
	client                  *http.Client
	now                     func() time.Time
}

var (
	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	envName    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

func (c S3Config) Validate() error {
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.RawPath != "" || u.Opaque != "" {
		return errors.New("Silo requires a valid endpoint without credentials, query or fragment")
	}
	ip := net.ParseIP(u.Hostname())
	loopback := ip != nil && ip.IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return errors.New("Silo requires HTTPS or loopback HTTP")
	}
	if base := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/"); base != "" && !validMemberName(base) {
		return errors.New("Silo endpoint path must be canonical")
	}
	if !validID(c.Region) || !bucketName.MatchString(c.Bucket) || strings.Contains(c.Bucket, "..") ||
		net.ParseIP(c.Bucket) != nil || !validMemberName(c.Prefix) || len(c.Prefix)+1+len(manifestKey(digest(nil))) > 1024 ||
		strings.TrimSpace(c.Version) == "" {
		return errors.New("Silo requires a region, bucket, scoped prefix and installed version")
	}
	if c.AddressStyle != "path" && c.AddressStyle != "virtual" {
		return errors.New("Silo address style must be path or virtual")
	}
	if c.AddressStyle == "virtual" && ip != nil {
		return errors.New("Silo virtual addressing requires a DNS endpoint")
	}
	if !envName.MatchString(c.AccessKeyIDEnv) || !envName.MatchString(c.SecretAccessKeyEnv) ||
		(c.SessionTokenEnv != "" && !envName.MatchString(c.SessionTokenEnv)) {
		return errors.New("Silo requires valid management credential environment references")
	}
	for _, dir := range []string{c.CAFile, c.StageDir} {
		if dir != "" && (!filepath.IsAbs(dir) || filepath.Clean(dir) != dir) {
			return errors.New("Silo CA and staging paths must be absolute and canonical")
		}
	}
	return nil
}

func NewS3(c S3Config) (*Provider, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	u, _ := url.Parse(c.Endpoint)
	access := os.Getenv(c.AccessKeyIDEnv)
	secret := os.Getenv(c.SecretAccessKeyEnv)
	session := os.Getenv(c.SessionTokenEnv)
	if !validAccessKey(access) || secret == "" || (c.SessionTokenEnv != "" && session == "") ||
		strings.ContainsAny(session, "\r\n") {
		return nil, errors.New("Silo management credential environment is incomplete or invalid")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.CAFile != "" {
		roots, err := x509.SystemCertPool()
		if err != nil {
			roots = x509.NewCertPool()
		}
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read Silo CA: %w", err)
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("invalid Silo CA certificate")
		}
		tlsConfig.RootCAs = roots
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tlsConfig
	transport.DisableCompression = true
	transport.ResponseHeaderTimeout = 45 * time.Second
	backend := &s3Backend{
		endpoint: *u, region: c.Region, bucket: c.Bucket, prefix: c.Prefix, pathStyle: c.AddressStyle == "path", stageDir: c.StageDir,
		access: access, secret: secret, session: session, now: time.Now,
		client: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	return &Provider{backend: backend, stageDir: c.StageDir}, nil
}

func validAccessKey(key string) bool {
	return key != "" && !strings.ContainsAny(key, " /,=\t\r\n")
}

func (s *s3Backend) Open(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	response, err := s.request(ctx, http.MethodGet, key, nil, nil, 0, digest(nil), false)
	if err != nil {
		return nil, 0, err
	}
	if response.StatusCode != http.StatusOK || response.ContentLength < 0 || response.Header.Get("Content-Encoding") != "" {
		response.Body.Close()
		if response.StatusCode == http.StatusNotFound {
			return nil, 0, ErrMissing
		}
		if response.StatusCode == http.StatusOK {
			return nil, 0, ErrDigest
		}
		return nil, 0, s3Status("get", response.StatusCode)
	}
	return response.Body, response.ContentLength, nil
}

const singlePutLimit = 5 << 30

func (s *s3Backend) PutIfAbsent(ctx context.Context, key string, data io.Reader, size int64, expected string) error {
	if size < 0 || size > maxObjectBytes || !validDigest(expected) {
		return ErrInvalid
	}
	if size > singlePutLimit {
		return s.putMultipart(ctx, key, data, size)
	}
	res, err := s.request(ctx, http.MethodPut, key, nil, data, size, expected, true)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return s3Status("put", res.StatusCode)
	}
	return nil
}

func s3Status(operation string, status int) error {
	if status == http.StatusConflict || status == http.StatusPreconditionFailed {
		return fmt.Errorf("%w: Silo %s HTTP %d", ErrConflict, operation, status)
	}
	return fmt.Errorf("%w: Silo %s HTTP %d", ErrUnavailable, operation, status)
}

func (s *s3Backend) request(ctx context.Context, method, key string, query url.Values, body io.Reader, size int64, expected string, conditional bool) (*http.Response, error) {
	return s.requestWithRange(ctx, method, key, query, body, size, expected, conditional, "")
}

func (s *s3Backend) requestWithRange(ctx context.Context, method, key string, query url.Values, body io.Reader, size int64, expected string, conditional bool, rangeHeader string) (*http.Response, error) {
	if !validMemberName(key) {
		return nil, ErrInvalid
	}
	u := s.endpoint
	base := strings.TrimRight(u.Path, "/")
	if s.pathStyle {
		base += "/" + s.bucket
	} else {
		u.Host = s.bucket + "." + u.Host
	}
	u.Path = base + "/" + s.prefix + "/" + key
	u.RawQuery = strings.ReplaceAll(query.Encode(), "+", "%20")
	if size == 0 {
		body = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, ErrInvalid
	}
	req.ContentLength = size
	req.Header.Set("Accept-Encoding", "identity")
	if conditional {
		req.Header.Set("If-None-Match", "*")
	}
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	s.sign(req, strings.TrimPrefix(expected, "sha256:"))
	response, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrUnavailable
	}
	return response, nil
}

func (s *s3Backend) sign(req *http.Request, payloadDigest string) {
	now := s.now().UTC()
	stamp := now.Format("20060102T150405Z")
	day := now.Format("20060102")
	req.Header.Set("X-Amz-Date", stamp)
	req.Header.Set("X-Amz-Content-Sha256", payloadDigest)
	if s.session != "" {
		req.Header.Set("X-Amz-Security-Token", s.session)
	}
	headers := map[string]string{
		"host": req.URL.Host, "x-amz-content-sha256": payloadDigest, "x-amz-date": stamp,
	}
	if s.session != "" {
		headers["x-amz-security-token"] = s.session
	}
	if match := req.Header.Get("If-None-Match"); match != "" {
		headers["if-none-match"] = match
	}
	if requested := req.Header.Get("Range"); requested != "" {
		headers["range"] = requested
	}
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	slices.Sort(names)
	canonical := strings.Builder{}
	for _, name := range names {
		canonical.WriteString(name + ":" + headers[name] + "\n")
	}
	signedHeaders := strings.Join(names, ";")
	request := strings.Join([]string{
		req.Method, req.URL.EscapedPath(), req.URL.RawQuery, canonical.String(), signedHeaders, payloadDigest,
	}, "\n")
	scope := day + "/" + s.region + "/s3/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + strings.TrimPrefix(digest([]byte(request)), "sha256:")
	key := signingHMAC([]byte("AWS4"+s.secret), day)
	for _, value := range []string{s.region, "s3", "aws4_request"} {
		key = signingHMAC(key, value)
	}
	signature := hex.EncodeToString(signingHMAC(key, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.access+"/"+scope+
		", SignedHeaders="+signedHeaders+", Signature="+signature)
}

func signingHMAC(key []byte, value string) []byte {
	hash := hmac.New(sha256.New, key)
	hash.Write([]byte(value))
	return hash.Sum(nil)
}

// multipartQuery keeps the upload ID opaque while signing its canonical
// query-string encoding.
func multipartQuery(upload string, part int) url.Values {
	query := url.Values{"uploadId": {upload}}
	if part > 0 {
		query.Set("partNumber", strconv.Itoa(part))
	}
	return query
}

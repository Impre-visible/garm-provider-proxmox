// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package setup

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Impre-visible/garm-provider-proxmox/internal/config"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
	"github.com/Impre-visible/garm-provider-proxmox/internal/version"
)

// Environment variables that carry admin secrets, so that they never
// appear on a command line.
const (
	EnvAdminTokenSecret = "GPP_ADMIN_TOKEN_SECRET"
	EnvAdminPassword    = "GPP_ADMIN_PASSWORD"
)

const apiTimeout = 60 * time.Second

// onNode reports whether init runs as root on a Proxmox VE node.
func (s *session) onNode() bool {
	_, err := os.Stat(filepath.Join(s.env.PVEDir, "local", "pve-ssl.pem"))
	return err == nil && s.env.IsRoot()
}

// connect opens the admin connection. The returned cleanup function must
// always be called: in local mode it deletes the temporary API token.
func (s *session) connect(ctx context.Context) (func(), error) {
	noop := func() {}
	if s.o.APIURL == "" && s.o.AdminTokenID == "" && s.o.AdminUser == "" && s.onNode() {
		return s.connectLocal(ctx)
	}
	if s.o.APIURL == "" {
		if !s.ui.Interactive() {
			return noop, errors.New("init is not running as root on a Proxmox VE node: pass --api-url and --admin-token-id or --admin-user")
		}
		answer, err := s.ui.AskValid("Proxmox VE API URL (for example https://pve1.lan:8006)", "", func(a string) error {
			_, err := config.NormalizeAPIURL(a)
			return err
		})
		if err != nil {
			return noop, err
		}
		s.o.APIURL = answer
	}
	return noop, s.connectRemote(ctx)
}

// connectLocal creates a temporary root API token with pveum and connects
// to the local node, pinning its certificate.
func (s *session) connectLocal(ctx context.Context) (func(), error) {
	noop := func() {}
	name := "garm-init-" + randomHex(4)
	expire := s.env.Now().Add(time.Hour).Unix()
	s.ui.Step("Creating a temporary root API token (root@pam!%s, deleted when init ends)", name)
	out, err := s.env.Command(ctx, "pveum", "user", "token", "add", "root@pam", name,
		"--privsep", "0", "--expire", strconv.FormatInt(expire, 10),
		"--comment", "Temporary token of garm-provider-proxmox init",
		"--output-format", "json")
	if err != nil {
		return noop, fmt.Errorf("creating a temporary root API token: %w", err)
	}
	cleanup := func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := s.env.Command(cctx, "pveum", "user", "token", "remove", "root@pam", name); err != nil {
			s.ui.Warn("could not delete the temporary API token root@pam!%s (it expires within an hour): %v", name, err)
			s.ui.Info("Delete it with: pveum user token remove root@pam %s", name)
		}
	}
	var tok struct {
		FullTokenID string `json:"full-tokenid"`
		Value       string `json:"value"`
	}
	if err := json.Unmarshal(out, &tok); err != nil || tok.Value == "" {
		return cleanup, errors.New("creating a temporary root API token: unexpected pveum output")
	}
	if tok.FullTokenID == "" {
		tok.FullTokenID = "root@pam!" + name
	}

	cert, err := localCertificate(s.env.PVEDir)
	if err != nil {
		return cleanup, err
	}
	apiURL, err := config.NormalizeAPIURL(s.env.LocalAPIURL)
	if err != nil {
		return cleanup, err
	}
	s.api, err = pve.New(pve.Options{
		URL: apiURL, TokenID: tok.FullTokenID, TokenSecret: tok.Value,
		TLSFingerprint: pve.Fingerprint(cert), Timeout: apiTimeout, UserAgent: version.UserAgent(),
	})
	if err != nil {
		return cleanup, err
	}
	s.local = true
	s.adminURL = apiURL
	s.adminConn = pve.Options{URL: apiURL, TLSFingerprint: pve.Fingerprint(cert), Timeout: apiTimeout, UserAgent: version.UserAgent()}
	return cleanup, nil
}

// localCertificate returns the certificate that pveproxy serves on this
// node: the custom one (for example from ACME) if it exists, else the one
// signed by the cluster CA.
func localCertificate(pveDir string) (*x509.Certificate, error) {
	for _, name := range []string{"pveproxy-ssl.pem", "pve-ssl.pem"} {
		data, err := os.ReadFile(filepath.Join(pveDir, "local", name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return parseFirstCert(data, name)
	}
	return nil, fmt.Errorf("no node certificate found in %s/local", pveDir)
}

// trustedHostName returns the host name of the custom node certificate
// when the system trusts it, else "".
func trustedHostName(pveDir string) string {
	data, err := os.ReadFile(filepath.Join(pveDir, "local", "pveproxy-ssl.pem"))
	if err != nil {
		return ""
	}
	var certs []*x509.Certificate
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return ""
		}
		certs = append(certs, c)
	}
	if len(certs) == 0 || len(certs[0].DNSNames) == 0 {
		return ""
	}
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	name := certs[0].DNSNames[0]
	if strings.Contains(name, "*") {
		return ""
	}
	if _, err := certs[0].Verify(x509.VerifyOptions{DNSName: name, Intermediates: inter}); err != nil {
		return ""
	}
	return name
}

func parseFirstCert(data []byte, name string) (*x509.Certificate, error) {
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return nil, fmt.Errorf("%s contains no PEM certificate", name)
		}
		if block.Type == "CERTIFICATE" {
			return x509.ParseCertificate(block.Bytes)
		}
	}
}

// connectRemote connects to the API URL given by the user, with an admin
// API token or a user name and password.
func (s *session) connectRemote(ctx context.Context) error {
	apiURL, err := config.NormalizeAPIURL(s.o.APIURL)
	if err != nil {
		return fmt.Errorf("--api-url: %w", err)
	}
	opts := pve.Options{
		URL: apiURL, Timeout: apiTimeout, UserAgent: version.UserAgent(),
		CACertFile: s.o.CACertFile, TLSFingerprint: s.o.TLSFingerprint, InsecureSkipVerify: s.o.InsecureSkipVerify,
	}
	if opts.CACertFile == "" && opts.TLSFingerprint == "" && !opts.InsecureSkipVerify {
		if err := verifyTLS(ctx, apiURL, nil); err != nil {
			fp, ferr := s.trustCertificate(ctx, apiURL, err)
			if ferr != nil {
				return ferr
			}
			opts.TLSFingerprint = fp
		}
	}

	switch {
	case s.o.AdminTokenID != "":
		opts.TokenID = s.o.AdminTokenID
		opts.TokenSecret, err = s.adminTokenSecret()
	case s.o.AdminUser != "":
		opts.Username = s.o.AdminUser
		opts.Password, err = s.adminPassword(s.o.AdminUser)
	default:
		if !s.ui.Interactive() {
			return errors.New("pass --admin-token-id or --admin-user to log in to Proxmox VE")
		}
		var who string
		who, err = s.ui.Ask("Administrator account, or admin API token ID (user@realm!name)", "root@pam")
		if err != nil {
			return err
		}
		if strings.Contains(who, "!") {
			opts.TokenID = who
			s.o.AdminTokenID = who
			opts.TokenSecret, err = s.adminTokenSecret()
		} else {
			opts.Username = who
			opts.Password, err = s.adminPassword(who)
		}
	}
	if err != nil {
		return err
	}

	s.api, err = pve.New(opts)
	if err != nil {
		return err
	}
	if opts.Username != "" {
		if err := s.api.Login(ctx); err != nil {
			return err
		}
	}
	s.adminURL = apiURL
	s.adminConn = pve.Options{
		URL: apiURL, Timeout: apiTimeout, UserAgent: version.UserAgent(),
		CACertFile: opts.CACertFile, TLSFingerprint: opts.TLSFingerprint, InsecureSkipVerify: opts.InsecureSkipVerify,
	}
	s.ui.Step("Connected to %s", hostOf(apiURL))
	return nil
}

// trustCertificate asks whether to trust a certificate that the system does
// not trust, and returns its fingerprint.
func (s *session) trustCertificate(ctx context.Context, apiURL string, verifyErr error) (string, error) {
	cert, err := pve.ServerCertificate(ctx, apiURL)
	if err != nil {
		return "", err
	}
	fp := pve.Fingerprint(cert)
	s.ui.Warn("this system does not trust the certificate of %s (%v)", hostOf(apiURL), verifyErr)
	s.ui.Info("Its SHA-256 fingerprint is %s", fp)
	s.ui.Info("Compare it with the one shown in the web interface: node > System > Certificates.")
	if !s.ui.Interactive() {
		return "", fmt.Errorf("untrusted certificate: pass --tls-fingerprint %s if it is your server, or --ca-cert-file", fp)
	}
	ok, err := s.ui.AskBool("Trust this certificate?", false)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("certificate not trusted: pass --ca-cert-file or --tls-fingerprint")
	}
	return fp, nil
}

func (s *session) adminTokenSecret() (string, error) {
	if v := strings.TrimSpace(s.env.Getenv(EnvAdminTokenSecret)); v != "" {
		return v, nil
	}
	if s.o.AdminTokenSecretFile != "" {
		data, err := os.ReadFile(s.o.AdminTokenSecretFile)
		if err != nil {
			return "", fmt.Errorf("reading --admin-token-secret-file: %w", err)
		}
		if v := strings.TrimSpace(string(data)); v != "" {
			return v, nil
		}
		return "", errors.New("--admin-token-secret-file is empty")
	}
	return s.ui.Password("Secret of API token " + s.o.AdminTokenID)
}

func (s *session) adminPassword(user string) (string, error) {
	if v := s.env.Getenv(EnvAdminPassword); v != "" {
		return v, nil
	}
	return s.ui.Password("Password of " + user)
}

// verifyTLS checks that the server of rawURL presents a certificate that
// roots (the system roots when nil) trust for its host name.
func verifyTLS(ctx context.Context, rawURL string, roots *x509.CertPool) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	d := tls.Dialer{Config: &tls.Config{RootCAs: roots, ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}}
	conn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return err
	}
	return conn.Close()
}

func certPool(pemData []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, errors.New("no PEM certificate found")
	}
	return pool, nil
}

// providerTLS is how the provider will verify the API certificate.
type providerTLS struct {
	caPEM       []byte // copied to the CA file named in the config
	fingerprint string
}

// chooseProviderTLS picks the most durable way for the provider to trust
// the API: a CA file, the system roots, or as a last resort the pinned
// certificate fingerprint.
func (s *session) chooseProviderTLS(ctx context.Context) error {
	s.ui.Step("Choosing how the provider checks the certificate of %s", hostOf(s.providerURL))
	var candidates []string
	if s.o.CACertFile != "" {
		candidates = append(candidates, s.o.CACertFile)
	}
	if s.local {
		candidates = append(candidates, filepath.Join(s.env.PVEDir, "pve-root-ca.pem"))
	}
	for _, file := range candidates {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		pool, err := certPool(data)
		if err != nil {
			continue
		}
		if verifyTLS(ctx, s.providerURL, pool) == nil {
			s.tls = providerTLS{caPEM: data}
			s.ui.Info("using the CA certificate %s", file)
			return nil
		}
	}
	if verifyTLS(ctx, s.providerURL, nil) == nil {
		s.ui.Info("the certificate is trusted by the system")
		return nil
	}
	cert, err := pve.ServerCertificate(ctx, s.providerURL)
	if err != nil {
		return fmt.Errorf("the provider API URL does not answer: %w", err)
	}
	s.tls = providerTLS{fingerprint: pve.Fingerprint(cert)}
	s.ui.Warn("the provider will pin the certificate fingerprint of %s: run init again when this certificate changes", hostOf(s.providerURL))
	return nil
}

func hostOf(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		return u.Host
	}
	return rawURL
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

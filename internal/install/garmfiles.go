// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package install

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"text/template"
)

// DefaultGARMVersion is the GARM release that install sets up. It is the
// release this version of the provider was tested with.
const DefaultGARMVersion = "v0.2.2"

// GARMPort is the port of the GARM API, web UI and webhooks.
const GARMPort = 9997

// GARMReleaseURL is where GARM releases are downloaded from: the release
// version and the file name are appended.
var GARMReleaseURL = "https://github.com/cloudbase/garm/releases/download"

// goarch is the architecture of the host, and so of the container.
var goarch = runtime.GOARCH

func archSuffix() string { return "_" + goarch }

// downloadGARM downloads garm and garm-cli for version into dir, checks
// their checksums and returns the paths of the two programs.
func (i *installer) downloadGARM(ctx context.Context, version, dir string) (garmPath, cliPath string, err error) {
	paths := map[string]string{}
	for _, name := range []string{"garm", "garm-cli"} {
		archive := fmt.Sprintf("%s-linux-%s.tgz", name, goarch)
		base := GARMReleaseURL + "/" + version + "/"
		sumFile, err := i.fetch(ctx, base+archive+".sha256", 4096)
		if err != nil {
			return "", "", err
		}
		want, _, _ := strings.Cut(strings.TrimSpace(string(sumFile)), " ")
		data, err := i.fetch(ctx, base+archive, 512<<20)
		if err != nil {
			return "", "", err
		}
		got := sha256.Sum256(data)
		if !strings.EqualFold(hex.EncodeToString(got[:]), want) {
			return "", "", fmt.Errorf("%s: checksum mismatch (expected %s)", archive, want)
		}
		bin, err := extract(data, name)
		if err != nil {
			return "", "", fmt.Errorf("%s: %w", archive, err)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, bin, 0o755); err != nil { //nolint:gosec // an executable
			return "", "", err
		}
		paths[name] = p
	}
	return paths["garm"], paths["garm-cli"], nil
}

// fetch downloads url, up to limit bytes.
func (i *installer) fetch(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := i.env.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("downloading %s: %s", url, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", url, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("downloading %s: the file is larger than expected", url)
	}
	return data, nil
}

// extract returns the file called name from a .tgz archive.
func extract(tgz []byte, name string) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("no %s in the archive", name)
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag == tar.TypeReg && filepath.Base(h.Name) == name {
			return io.ReadAll(io.LimitReader(tr, 512<<20))
		}
	}
}

// garmConfigTmpl is the GARM configuration. Its secrets are generated once:
// the database passphrase encrypts the secrets stored in the database, so
// an existing configuration is never rewritten.
var garmConfigTmpl = template.Must(template.New("garm").Parse(`# GARM configuration, written by garm-provider-proxmox install.
# See https://github.com/cloudbase/garm/blob/main/doc/configuration.md

[default]
# Lets GARM install the webhook itself ("garm-cli repo webhook install"),
# when its GitHub credentials are allowed to.
enable_webhook_management = true

[logging]
log_format = "text"
log_level = "info"

[jwt_auth]
secret = "{{.JWTSecret}}"
time_to_live = "8760h"

[apiserver]
bind = "0.0.0.0"
port = {{.Port}}
use_tls = false
  [apiserver.webui]
  enable = true

[database]
backend = "sqlite3"
passphrase = "{{.Passphrase}}"
  [database.sqlite3]
  db_file = "{{.StateDir}}/garm.db"

[[provider]]
name = "proxmox"
provider_type = "external"
description = "Proxmox VE virtual machines"
  [provider.external]
  config_file = "{{.ProviderConfig}}"
  provider_executable = "{{.Provider}}"
  interface_version = "v0.1.1"
`))

func renderGARMConfig() ([]byte, error) {
	jwt, err := randomString(64)
	if err != nil {
		return nil, err
	}
	pass, err := randomString(32)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	err = garmConfigTmpl.Execute(&b, map[string]any{
		"JWTSecret": jwt, "Passphrase": pass, "Port": GARMPort, "StateDir": ctStateDir,
		"ProviderConfig": ctProviderConfig, "Provider": ctProvider,
	})
	return []byte(b.String()), err
}

// garmUnit is the systemd unit of GARM, after contrib/garm.service of GARM.
const garmUnit = `[Unit]
Description=GitHub Actions Runner Manager (GARM)
Documentation=https://github.com/cloudbase/garm
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=` + ctBinDir + `/garm --config ` + ctGARMConfig + `
ExecReload=/bin/kill -HUP $MAINPID
Restart=always
RestartSec=5s
User=garm
Group=garm
StateDirectory=garm
StateDirectoryMode=0750

[Install]
WantedBy=multi-user.target
`

const alphanum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// randomString returns n random letters and digits.
func randomString(n int) (string, error) {
	b := make([]byte, n)
	max := big.NewInt(int64(len(alphanum)))
	for i := range b {
		k, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b[i] = alphanum[k.Int64()]
	}
	return string(b), nil
}

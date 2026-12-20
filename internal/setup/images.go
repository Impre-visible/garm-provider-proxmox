// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package setup

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/Impre-visible/garm-provider-proxmox/internal/version"
)

// Image is a cloud image that init can turn into a runner template. Every
// image must run on x86-64-v2 CPUs: some Proxmox hosts have no AVX.
type Image struct {
	ID       string // value of --image, for example "debian-13"
	Name     string // human name
	URL      string // qcow2 cloud image
	SumsURL  string // checksum list that contains the image file name
	SumAlgo  string // "sha256" or "sha512"
	Template string // name of the template VM
}

// DefaultImage is the image used when none is chosen.
const DefaultImage = "debian-13"

// Catalog lists the supported images.
var Catalog = []Image{
	{
		ID: "debian-13", Name: "Debian 13 (trixie)",
		URL:     "https://cloud.debian.org/images/cloud/trixie/latest/debian-13-genericcloud-amd64.qcow2",
		SumsURL: "https://cloud.debian.org/images/cloud/trixie/latest/SHA512SUMS",
		SumAlgo: "sha512", Template: "garm-debian-13",
	},
	{
		ID: "debian-12", Name: "Debian 12 (bookworm)",
		URL:     "https://cloud.debian.org/images/cloud/bookworm/latest/debian-12-genericcloud-amd64.qcow2",
		SumsURL: "https://cloud.debian.org/images/cloud/bookworm/latest/SHA512SUMS",
		SumAlgo: "sha512", Template: "garm-debian-12",
	},
	{
		ID: "ubuntu-24.04", Name: "Ubuntu 24.04 LTS (noble)",
		URL:     "https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img",
		SumsURL: "https://cloud-images.ubuntu.com/noble/current/SHA256SUMS",
		SumAlgo: "sha256", Template: "garm-ubuntu-2404",
	},
	{
		ID: "ubuntu-22.04", Name: "Ubuntu 22.04 LTS (jammy)",
		URL:     "https://cloud-images.ubuntu.com/jammy/current/jammy-server-cloudimg-amd64.img",
		SumsURL: "https://cloud-images.ubuntu.com/jammy/current/SHA256SUMS",
		SumAlgo: "sha256", Template: "garm-ubuntu-2204",
	},
}

func findImage(catalog []Image, id string) (Image, bool) {
	for _, img := range catalog {
		if img.ID == id {
			return img, true
		}
	}
	return Image{}, false
}

func imageIDs(catalog []Image) []string {
	ids := make([]string, 0, len(catalog))
	for _, img := range catalog {
		ids = append(ids, img.ID)
	}
	return ids
}

// imageByTemplate finds the image whose template is named name.
func imageByTemplate(catalog []Image, name string) (Image, bool) {
	for _, img := range catalog {
		if img.Template == name {
			return img, true
		}
	}
	return Image{}, false
}

// fetchChecksum downloads the checksum list of img and returns the checksum
// of the image file.
func fetchChecksum(ctx context.Context, client *http.Client, img Image) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, img.SumsURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", version.UserAgent())
	res, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("downloading %s: %w", img.SumsURL, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("downloading %s: HTTP %s", img.SumsURL, res.Status)
	}
	return findChecksum(io.LimitReader(res.Body, 1<<20), path.Base(img.URL))
}

// findChecksum reads a "<sum>  <file>" list (sha256sum or sha512sum
// format) and returns the sum of file.
func findChecksum(r io.Reader, file string) (string, error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 2 {
			continue
		}
		if strings.TrimPrefix(fields[1], "*") == file {
			sum := strings.ToLower(fields[0])
			if strings.Trim(sum, "0123456789abcdef") != "" {
				return "", fmt.Errorf("invalid checksum for %s", file)
			}
			return sum, nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("no checksum for %s in the checksum list", file)
}

// Files written in the template by the setup script. init reads them with
// the guest agent to report progress and errors.
const (
	setupStatusFile = "/var/lib/garm-template/status"
	setupLogFile    = "/var/log/garm-template-setup.log"
)

// setupScript prepares a fresh cloud image for GitHub Actions runners. It
// runs once, from cloud-init, while init waits. On success it leaves a
// "done" marker and cloud-init powers the VM off; on failure the VM keeps
// running so that the log can be read.
const setupScript = `#!/bin/bash
# Written by garm-provider-proxmox init: prepares a GitHub Actions runner
# template. Progress goes to ` + setupStatusFile + `, details to
# ` + setupLogFile + `.
set -uo pipefail
STATE=/var/lib/garm-template
mkdir -p "$STATE"
exec >>` + setupLogFile + ` 2>&1
step() { echo "running: $1" >"$STATE/status"; echo "==> $1"; }
fail() { echo "failed: $1" >"$STATE/status"; echo "ERROR: $1"; exit 1; }
export DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a NEEDRESTART_SUSPEND=1
apt_get() {
	local i
	for i in 1 2 3 4 5; do
		apt-get -o DPkg::Lock::Timeout=300 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold "$@" && return 0
		sleep 10
	done
	return 1
}
pick() {
	local p
	for p in "$@"; do
		if apt-cache show "$p" >/dev/null 2>&1; then echo "$p"; return; fi
	done
}

step "installing the QEMU guest agent"
apt_get update || fail "apt-get update"
apt_get install -y --no-install-recommends qemu-guest-agent || fail "installing qemu-guest-agent"
systemctl start qemu-guest-agent || true

step "upgrading packages"
apt_get -y full-upgrade || fail "upgrading packages"

step "installing tools and runner dependencies"
icu=$(apt-cache pkgnames libicu | grep -E '^libicu[0-9]+$' | sort -V | tail -n 1)
# build-essential, pkg-config, xz-utils and zstd: GitHub-hosted runners have
# them, and toolchains that workflows install (Rust, Go with cgo, node-gyp,
# Python wheels) need a C compiler.
apt_get install -y --no-install-recommends ca-certificates curl git jq tar unzip zip gnupg sudo \
	build-essential pkg-config xz-utils zstd \
	libkrb5-3 zlib1g $icu $(pick liblttng-ust1t64 liblttng-ust1 liblttng-ust0) $(pick libssl3t64 libssl3) ||
	fail "installing tools and runner dependencies"

if [ "${GARM_DOCKER:-1}" = 1 ]; then
	step "installing Docker"
	. /etc/os-release
	install -m 0755 -d /etc/apt/keyrings
	curl -fsSL --retry 5 "https://download.docker.com/linux/$ID/gpg" -o /etc/apt/keyrings/docker.asc ||
		fail "downloading the Docker repository key"
	chmod a+r /etc/apt/keyrings/docker.asc
	echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/$ID $VERSION_CODENAME stable" \
		>/etc/apt/sources.list.d/docker.list
	apt_get update || fail "apt-get update (Docker repository)"
	apt_get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin ||
		fail "installing Docker"
	systemctl enable docker containerd || fail "enabling Docker"
fi

step "cleaning up"
apt-get clean
rm -rf /var/lib/apt/lists/*
rm -f /var/lib/dhcp/*.leases
# Every clone must get its own machine ID (also used for DHCP).
truncate -s 0 /etc/machine-id
rm -f /var/lib/dbus/machine-id
echo ok >"$STATE/status"
touch "$STATE/done"
sync
echo "==> done"
`

// setupUserData returns the cloud-init user data of the template setup.
func setupUserData(docker bool) string {
	env := "1"
	if !docker {
		env = "0"
	}
	script := base64.StdEncoding.EncodeToString([]byte(setupScript))
	return `#cloud-config
# Written by garm-provider-proxmox init to prepare a runner template.
package_update: false
package_upgrade: false
write_files:
  - path: /usr/local/sbin/garm-template-setup
    permissions: "0755"
    encoding: b64
    content: ` + script + `
runcmd:
  - [env, GARM_DOCKER=` + env + `, /usr/local/sbin/garm-template-setup]
power_state:
  mode: poweroff
  message: GARM template setup finished
  timeout: 60
  condition: [test, -f, /var/lib/garm-template/done]
`
}

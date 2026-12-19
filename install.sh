#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright 2026 The garm-provider-proxmox Authors
#
# One-command install of GARM and the GARM Proxmox Provider. Run it in the
# shell of a Proxmox VE node, as root:
#
#   bash -c "$(curl -fsSL https://raw.githubusercontent.com/Impre-visible/garm-provider-proxmox/HEAD/install.sh)"
#
# It downloads garm-provider-proxmox from the GitHub releases, checks its
# checksum and runs "garm-provider-proxmox install", which asks its
# questions. Everything else happens in that program.
#
# Flags for install go after the word "install":
#
#   bash -c "$(curl -fsSL .../install.sh)" install --vmid-range 16000-16999
#
# GPP_VERSION selects a release, for example 2026.12.0 (default: the latest).

set -euo pipefail

repo=Impre-visible/garm-provider-proxmox
version=${GPP_VERSION:-latest}

die() {
	echo "install.sh: $*" >&2
	exit 1
}

[ "$(id -u)" -eq 0 ] || die "run this as root, in the shell of a Proxmox VE node"
command -v pveversion >/dev/null || die "this is not a Proxmox VE node (pveversion is missing)"

case "$(uname -m)" in
x86_64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) die "unsupported architecture: $(uname -m)" ;;
esac

if [ "$version" = latest ]; then
	base="https://github.com/$repo/releases/latest/download"
else
	base="https://github.com/$repo/releases/download/$version"
fi
archive="garm-provider-proxmox_linux_$arch.tar.gz"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

echo "Downloading garm-provider-proxmox ($version, $arch)" >&2
curl -fsSL -o "$tmp/$archive" "$base/$archive" || die "cannot download $base/$archive"
curl -fsSL -o "$tmp/checksums.txt" "$base/checksums.txt" || die "cannot download $base/checksums.txt"
(cd "$tmp" && grep "  $archive\$" checksums.txt | sha256sum --check --quiet --strict) ||
	die "the checksum of $archive does not match"
tar -xzf "$tmp/$archive" -C "$tmp" garm-provider-proxmox

"$tmp/garm-provider-proxmox" install "$@"

// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

// Package version holds the build version, set at link time with
// -ldflags "-X github.com/Impre-visible/garm-provider-proxmox/internal/version.Version=2026.12.0".
// Releases use CalVer: YEAR.MONTH.N, without a "v".
package version

// Version is the version of garm-provider-proxmox.
var Version = "0.0.0-dev"

// UserAgent is sent with every Proxmox API request.
func UserAgent() string {
	return "garm-provider-proxmox/" + Version
}

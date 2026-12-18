// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

// Package cloudinit builds the files that carry cloud-init data to a runner
// VM: NoCloud ISO images and snippet files.
package cloudinit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/filesystem/iso9660"
)

// VolumeLabel is the label cloud-init looks for to find a NoCloud data
// source.
const VolumeLabel = "cidata"

const isoBlockSize = 2048

var fileNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ValidFileName reports whether name is safe to use as a file name on the
// nodes and in Proxmox volume IDs.
func ValidFileName(name string) bool {
	return len(name) <= 200 && fileNameRe.MatchString(name)
}

// MetaData returns a NoCloud meta-data document. The instance ID makes
// cloud-init treat every runner as a new instance.
func MetaData(instanceID, hostname string) string {
	return fmt.Sprintf("instance-id: %s\nlocal-hostname: %s\n", instanceID, hostname)
}

// NoCloudISO returns an ISO 9660 image labelled "cidata" that holds the
// user-data and meta-data files (and network-config if it is not empty).
//
// The image is built in a private temporary directory that is removed
// before returning, because user data contains a secret token.
func NoCloudISO(userData, metaData, networkConfig string) (iso []byte, err error) {
	dir, err := os.MkdirTemp("", "garm-provider-proxmox-")
	if err != nil {
		return nil, fmt.Errorf("creating temporary directory: %w", err)
	}
	defer func() {
		if rmErr := os.RemoveAll(dir); rmErr != nil && err == nil {
			err = fmt.Errorf("removing temporary directory: %w", rmErr)
		}
	}()

	workspace := filepath.Join(dir, "workspace")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		return nil, fmt.Errorf("creating ISO workspace: %w", err)
	}
	isoPath := filepath.Join(dir, "cidata.iso")
	f, err := os.OpenFile(isoPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("creating ISO file: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, err
	}

	backend, err := file.OpenFromPath(isoPath, false)
	if err != nil {
		return nil, fmt.Errorf("opening ISO file: %w", err)
	}
	defer backend.Close()

	fs, err := iso9660.Create(backend, 0, 0, isoBlockSize, workspace)
	if err != nil {
		return nil, fmt.Errorf("creating ISO filesystem: %w", err)
	}

	files := []struct{ name, content string }{
		{"user-data", userData},
		{"meta-data", metaData},
	}
	if networkConfig != "" {
		files = append(files, struct{ name, content string }{"network-config", networkConfig})
	}
	for _, f := range files {
		rw, err := fs.OpenFile("/"+f.name, os.O_CREATE|os.O_RDWR)
		if err != nil {
			return nil, fmt.Errorf("adding %s to ISO: %w", f.name, err)
		}
		if _, err := rw.Write([]byte(f.content)); err != nil {
			_ = rw.Close()
			return nil, fmt.Errorf("writing %s to ISO: %w", f.name, err)
		}
		if err := rw.Close(); err != nil {
			return nil, fmt.Errorf("closing %s in ISO: %w", f.name, err)
		}
	}

	// Rock Ridge keeps the "user-data" and "meta-data" names readable by
	// Linux. Joliet is not needed: the guests are Linux.
	if err := fs.Finalize(iso9660.FinalizeOptions{
		RockRidge:        true,
		VolumeIdentifier: VolumeLabel,
	}); err != nil {
		return nil, fmt.Errorf("finalizing ISO: %w", err)
	}

	iso, err = os.ReadFile(isoPath)
	if err != nil {
		return nil, fmt.Errorf("reading ISO: %w", err)
	}
	if len(iso) == 0 {
		return nil, errors.New("generated ISO is empty")
	}
	padVolumeIdentifiers(iso)
	return iso, nil
}

// padVolumeIdentifiers pads the volume identifier of the primary volume
// descriptor with spaces, as ISO 9660 requires. go-diskfs pads it with NUL
// bytes.
func padVolumeIdentifiers(iso []byte) {
	const (
		firstDescriptor = 16 * isoBlockSize
		volumeIDOffset  = 40
		volumeIDLength  = 32
	)
	for off := firstDescriptor; off+isoBlockSize <= len(iso); off += isoBlockSize {
		switch iso[off] {
		case 1: // primary volume descriptor
			field := iso[off+volumeIDOffset : off+volumeIDOffset+volumeIDLength]
			for i, b := range field {
				if b == 0 {
					field[i] = ' '
				}
			}
		case 255: // volume descriptor set terminator
			return
		}
	}
}

// ReadISOFile returns the content of a file stored in an ISO image built by
// NoCloudISO. It is used by tests and diagnostics.
func ReadISOFile(iso []byte, name string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "garm-provider-proxmox-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "read.iso")
	if err := os.WriteFile(p, iso, 0o600); err != nil {
		return nil, err
	}
	backend, err := file.OpenFromPath(p, true)
	if err != nil {
		return nil, err
	}
	defer backend.Close()
	fs, err := iso9660.Read(backend, 0, 0, isoBlockSize)
	if err != nil {
		return nil, err
	}
	if got := strings.TrimSpace(fs.Label()); !strings.EqualFold(got, VolumeLabel) {
		return nil, fmt.Errorf("unexpected volume label %q", got)
	}
	f, err := fs.OpenFile("/"+name, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var buf strings.Builder
	b := make([]byte, 4096)
	for {
		n, err := f.Read(b)
		buf.Write(b[:n])
		if err != nil {
			break
		}
	}
	return []byte(buf.String()), nil
}

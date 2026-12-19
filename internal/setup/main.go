// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package setup

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

const usage = `Usage: garm-provider-proxmox init [flags]

Prepares Proxmox VE for the GARM Proxmox Provider and writes its
configuration file. It creates, or updates when they exist:

  - a resource pool for the runner VMs,
  - roles with the minimal privileges, a user and its API token,
  - a small directory storage for the runner cloud-init ISOs,
  - a runner template (Debian or Ubuntu cloud image with the runner
    dependencies, and Docker unless --no-docker),
  - the provider configuration file.

Run it as root on a Proxmox VE node: it then uses a temporary root API
token that it deletes at the end. From another machine, pass --api-url and
an admin API token (--admin-token-id, secret in $` + EnvAdminTokenSecret + ` or
--admin-token-secret-file) or an admin user (--admin-user, password in
$` + EnvAdminPassword + ` or asked).

init asks for every setting it needs, with defaults taken from an existing
configuration file. With --yes, or without a terminal, it uses the flags and
defaults without asking. Running it again is safe.

Flags:
`

// Main runs "garm-provider-proxmox init" and returns the exit code.
func Main(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	o, err := ParseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "garm-provider-proxmox init: %v\n", err)
		return 2
	}
	env := Env{Stdin: stdin, Stdout: stdout, Stderr: stderr}
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		env.Interactive = !o.Yes
		env.ReadPassword = func() (string, error) {
			b, err := term.ReadPassword(int(f.Fd()))
			return string(b), err
		}
	}
	if err := Run(ctx, o, env); err != nil {
		fmt.Fprintf(stderr, "\ngarm-provider-proxmox init: %v\n", err)
		return 1
	}
	return 0
}

// ParseFlags parses the init flags.
func ParseFlags(args []string, stderr io.Writer) (Options, error) {
	var o Options
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	fs.StringVar(&o.APIURL, "api-url", "", "Proxmox VE API URL to connect to (default: the local node, when run as root on it)")
	fs.StringVar(&o.AdminTokenID, "admin-token-id", "", "admin API token ID, for example root@pam!admin")
	fs.StringVar(&o.AdminTokenSecretFile, "admin-token-secret-file", "", "file that holds the admin API token secret")
	fs.StringVar(&o.AdminUser, "admin-user", "", "admin user, for example root@pam")
	fs.StringVar(&o.CACertFile, "ca-cert-file", "", "PEM file of the CA that signed the API certificate")
	fs.StringVar(&o.TLSFingerprint, "tls-fingerprint", "", "SHA-256 fingerprint of the API certificate to trust")
	fs.BoolVar(&o.InsecureSkipVerify, "insecure-skip-verify", false, "do not check the API certificate of the admin connection")

	finish := AddRunnerFlags(fs, &o)
	fs.StringVar(&o.ProviderAPIURL, "provider-api-url", "", "API URL written in the configuration (default: this node's address)")
	fs.StringVar(&o.ProviderExecPath, "provider-executable", "", "path of garm-provider-proxmox on the GARM host (default: this program)")

	fs.StringVar(&o.ConfigFile, "config", DefaultConfigFile, "provider configuration file to write")
	fs.StringVar(&o.TokenSecretFile, "token-secret-file", DefaultTokenSecretFile, "file that receives the API token secret")
	fs.StringVar(&o.CACertOut, "ca-cert-out", DefaultCACertOut, "where to copy the CA certificate, when one is used")
	fs.BoolVar(&o.Yes, "yes", false, "use the flags and defaults without asking")
	fs.BoolVar(&o.Yes, "y", false, "short for --yes")

	if err := fs.Parse(args); err != nil {
		return Options{}, err
	}
	if fs.NArg() > 0 {
		return Options{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if err := finish(); err != nil {
		return Options{}, err
	}
	modes := 0
	for _, set := range []bool{o.CACertFile != "", o.TLSFingerprint != "", o.InsecureSkipVerify} {
		if set {
			modes++
		}
	}
	if modes > 1 {
		return Options{}, errors.New("--ca-cert-file, --tls-fingerprint and --insecure-skip-verify are mutually exclusive")
	}
	if o.AdminTokenID != "" && o.AdminUser != "" {
		return Options{}, errors.New("--admin-token-id and --admin-user are mutually exclusive")
	}
	return o, nil
}

// AddRunnerFlags adds the flags that set up the runners (nodes, VMIDs,
// template, network, pool...) to fs. The install command shares them. Call
// the returned function after fs.Parse.
func AddRunnerFlags(fs *flag.FlagSet, o *Options) func() error {
	var nodes string
	fs.StringVar(&nodes, "nodes", "", "comma-separated nodes that run runners (default: all online nodes)")
	fs.StringVar(&o.VMIDRange, "vmid-range", "", "VMIDs reserved for GARM, for example "+DefaultVMIDRange+" (required without a terminal)")
	fs.IntVar(&o.TemplateVMID, "template-vmid", 0, "VMID of the template, inside the range (default: the highest free one)")
	fs.StringVar(&o.Image, "image", "", "runner image: debian-13 (default), debian-12, ubuntu-24.04 or ubuntu-22.04")
	fs.BoolVar(&o.NoDocker, "no-docker", false, "do not install Docker in the template")
	fs.StringVar(&o.DiskStorage, "disk-storage", "", "storage of the template and runner disks (default: local-lvm or local-zfs)")
	fs.StringVar(&o.Bridge, "bridge", "", "network bridge of the runners (default vmbr0)")
	fs.IntVar(&o.VLAN, "vlan", 0, "VLAN tag of the runners (default: none)")
	fs.StringVar(&o.Pool, "pool", "", "resource pool of the runner VMs (default "+DefaultPool+")")
	fs.StringVar(&o.User, "user", "", "Proxmox user of the provider (default "+DefaultUser+")")
	fs.StringVar(&o.ISOStorage, "iso-storage", "", "storage for the runner ISOs and the image download (default "+DefaultISOStorage+", created by init)")
	fs.StringVar(&o.ISOStoragePath, "iso-storage-path", "", "directory of the storage that init creates (default "+DefaultISOStoragePath+")")
	fs.BoolVar(&o.RebuildTemplate, "rebuild-template", false, "build the template again, for example to get newer packages")
	fs.BoolVar(&o.RotateToken, "rotate-token", false, "replace the API token secret")
	return func() error {
		for _, n := range strings.Split(nodes, ",") {
			if n = strings.TrimSpace(n); n != "" {
				o.Nodes = append(o.Nodes, n)
			}
		}
		if o.VLAN < 0 || o.VLAN > 4094 {
			return errors.New("--vlan must be between 0 and 4094")
		}
		return nil
	}
}

// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package install

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/term"

	"github.com/Impre-visible/garm-provider-proxmox/internal/setup"
)

const usage = `Usage: garm-provider-proxmox install [flags]

Installs GARM (GitHub Actions Runner Manager) and the GARM Proxmox Provider
on this Proxmox VE node, in a Debian container:

  1. prepares Proxmox VE for the runners, like "init" (pool, user and API
     token, runner template...),
  2. creates the container (tagged ` + ServerTag + `) and installs GARM, garm-cli
     and the provider in it,
  3. connects GARM to GitHub: credentials, the repository or organization,
     and a pool of runners,
  4. prints what to configure in GitHub.

Run it as root on a Proxmox VE node. It asks for every setting it needs;
with --yes, it uses the flags and defaults without asking. Secrets are never
taken as flags: the GitHub token comes from --github-token-file, from
$` + EnvGitHubToken + ` or from a hidden prompt. Install checks it with GitHub.

A fine-grained GitHub token works for one account or organization only:
a run for another owner asks for a new token (saved as github-<owner>), or
reuses existing credentials with --github-credentials.

Running it again is safe: it keeps what exists and updates the programs.

Flags:
`

// Main runs "garm-provider-proxmox install" and returns the exit code.
func Main(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	o, err := ParseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "garm-provider-proxmox install: %v\n", err)
		return 2
	}
	env := Env{Env: setup.Env{Stdin: stdin, Stdout: stdout, Stderr: stderr}}
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		env.Interactive = !o.Yes
		env.ReadPassword = func() (string, error) {
			b, err := term.ReadPassword(int(f.Fd()))
			return string(b), err
		}
	}
	if err := Run(ctx, o, env); err != nil {
		fmt.Fprintf(stderr, "\ngarm-provider-proxmox install: %v\n", err)
		return 1
	}
	return 0
}

// ParseFlags parses the install flags.
func ParseFlags(args []string, stderr io.Writer) (Options, error) {
	o := Options{CTVLAN: -1}
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}

	// Runners, as in init.
	finish := setup.AddRunnerFlags(fs, &o.Init)
	fs.StringVar(&o.Init.ProviderAPIURL, "provider-api-url", "", "Proxmox VE API URL that the provider uses (default: this node's address)")

	// Container.
	fs.IntVar(&o.CTVMID, "ct-vmid", 0, "VMID of the GARM container (default: the first free one after the runner range)")
	fs.StringVar(&o.CTHostname, "ct-hostname", DefaultHostname, "host name of the GARM container")
	fs.StringVar(&o.CTStorage, "ct-storage", "", "storage of the container disk (default: the runner disk storage)")
	fs.StringVar(&o.CTTemplateStorage, "ct-template-storage", "", "storage for the Debian container template (default "+defaultTmplStorage+")")
	fs.StringVar(&o.CTBridge, "ct-bridge", "", "network bridge of the container (default: the runner bridge)")
	fs.Func("ct-vlan", "VLAN tag of the container, 0 for none (default: the runner VLAN)", func(a string) error {
		v, err := strconv.Atoi(a)
		if err != nil || v < 0 || v > 4094 {
			return errors.New("must be between 0 and 4094")
		}
		o.CTVLAN = v
		return nil
	})
	fs.StringVar(&o.CTIP, "ct-ip", "", "address of the container: dhcp (default) or a fixed one like 192.168.1.50/24")
	fs.StringVar(&o.CTGateway, "ct-gateway", "", "gateway of the container, with a fixed address")
	fs.IntVar(&o.CTMemoryMB, "ct-memory", DefaultCTMemoryMB, "memory of the container, in MB")
	fs.IntVar(&o.CTCores, "ct-cores", DefaultCTCores, "CPU cores of the container")
	fs.IntVar(&o.CTDiskGB, "ct-disk", DefaultCTDiskGB, "disk size of the container, in GB")

	// GARM and GitHub.
	fs.StringVar(&o.GARMVersion, "garm-version", DefaultGARMVersion, "GARM release to install")
	fs.StringVar(&o.PublicURL, "public-url", "", "public URL of GARM, where GitHub sends webhooks, for example https://garm.example.com")
	fs.StringVar(&o.GitHubAuth, "github-auth", "", "how GARM signs in to GitHub: pat (personal access token, default) or app")
	fs.StringVar(&o.GitHubTokenFile, "github-token-file", "", "file that holds the GitHub personal access token")
	fs.StringVar(&o.GitHubCredentials, "github-credentials", "", "use these GitHub credentials, already in GARM, instead of a new token")
	fs.Int64Var(&o.GitHubAppID, "github-app-id", 0, "GitHub App ID")
	fs.Int64Var(&o.GitHubAppInstallID, "github-app-installation-id", 0, "GitHub App installation ID")
	fs.StringVar(&o.GitHubAppKeyFile, "github-app-key-file", "", "private key (.pem) of the GitHub App")
	fs.StringVar(&o.Repo, "repo", "", "GitHub repository that the runners serve, as owner/name")
	fs.StringVar(&o.Org, "org", "", "GitHub organization that the runners serve")
	fs.StringVar(&o.RunnerLabels, "runner-labels", DefaultLabels, "comma-separated runner labels, for runs-on")
	fs.UintVar(&o.MaxRunners, "max-runners", DefaultMaxRunners, "maximum number of runners at the same time")
	fs.UintVar(&o.MinIdleRunners, "min-idle-runners", 0, "runners kept ready before jobs arrive")
	fs.StringVar(&o.Flavor, "flavor", DefaultFlavor, "runner size (a flavor of the provider configuration: small, medium or large)")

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
	if o.GitHubCredentials != "" && (o.GitHubTokenFile != "" || o.GitHubAppID != 0 || o.GitHubAuth != "") {
		return Options{}, errors.New("--github-credentials reuses credentials: it does not go with --github-auth, --github-token-file or --github-app-id")
	}
	if o.Repo != "" && o.Org != "" {
		return Options{}, errors.New("--repo and --org are mutually exclusive")
	}
	for _, c := range []struct {
		set  bool
		name string
		err  func(string) error
		val  string
	}{
		{o.Repo != "", "--repo", checkTarget, o.Repo},
		{o.Org != "", "--org", checkTarget, o.Org},
		{o.PublicURL != "", "--public-url", checkPublicURL, o.PublicURL},
		{o.CTIP != "", "--ct-ip", checkIP, o.CTIP},
		{o.CTGateway != "", "--ct-gateway", checkGateway, o.CTGateway},
		{true, "--runner-labels", checkLabels, o.RunnerLabels},
	} {
		if c.set {
			if err := c.err(c.val); err != nil {
				return Options{}, fmt.Errorf("%s: %w", c.name, err)
			}
		}
	}
	if o.Repo != "" && !isRepo(o.Repo) {
		return Options{}, errors.New("--repo must be owner/name")
	}
	if o.Org != "" && isRepo(o.Org) {
		return Options{}, errors.New("--org takes an organization name, not owner/name")
	}
	if o.GitHubAuth != "" && o.GitHubAuth != "pat" && o.GitHubAuth != "app" {
		return Options{}, errors.New("--github-auth must be pat or app")
	}
	if o.MaxRunners == 0 {
		return Options{}, errors.New("--max-runners must be at least 1")
	}
	if o.CTMemoryMB < 512 || o.CTCores < 1 || o.CTDiskGB < 4 {
		return Options{}, errors.New("the container needs at least 512 MB of memory, 1 core and 4 GB of disk")
	}
	return o, nil
}

func isRepo(s string) bool { return strings.Contains(s, "/") }

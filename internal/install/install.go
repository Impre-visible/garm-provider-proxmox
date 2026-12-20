// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

// Package install implements "garm-provider-proxmox install": on a Proxmox
// VE node, it prepares the runners with init, creates a Debian container,
// installs GARM and the provider in it and connects GARM to GitHub. Every
// step checks what exists first, so running it again is safe.
package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Impre-visible/garm-provider-proxmox/internal/garm"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
	"github.com/Impre-visible/garm-provider-proxmox/internal/setup"
	"github.com/Impre-visible/garm-provider-proxmox/internal/tui"
)

// Defaults.
const (
	DefaultHostname     = "garm"
	DefaultCTMemoryMB   = 1024
	DefaultCTCores      = 2
	DefaultCTDiskGB     = 8
	DefaultLabels       = "proxmox"
	ProviderName        = "proxmox" // the provider name in the GARM configuration
	DefaultMaxRunners   = 4
	DefaultFlavor       = "small"
	DefaultAdmin        = "admin"
	CredentialsName     = "github"
	ProfileName         = "local"
	EnvGitHubToken      = "GPP_GITHUB_TOKEN"
	defaultTmplStorage  = "local"
	runnerBootstrapMins = 20
)

// Options are the settings of an install run. Zero values mean "ask, or
// use what exists, or the default".
type Options struct {
	// Init holds the runner settings, passed to init.
	Init setup.Options

	// The GARM container.
	CTVMID            int
	CTHostname        string
	CTStorage         string
	CTTemplateStorage string
	CTBridge          string
	CTVLAN            int // -1: same as the runners
	CTIP              string
	CTGateway         string
	CTMemoryMB        int
	CTCores           int
	CTDiskGB          int

	GARMVersion string
	PublicURL   string

	// GitHub.
	GitHubAuth         string // "pat" or "app"
	GitHubTokenFile    string
	GitHubAppID        int64
	GitHubAppInstallID int64
	GitHubAppKeyFile   string
	GitHubCredentials  string // existing GARM credentials to use
	Repo               string // owner/name
	Org                string
	RunnerLabels       string
	MaxRunners         uint
	MinIdleRunners     uint
	Flavor             string

	Yes bool
}

// Env is the outside world of an install run. Tests replace parts of it.
type Env struct {
	setup.Env
	// Exec runs a program with stdin (which may be nil) and returns its
	// standard output.
	Exec func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)
	// Executable is the path of this program, copied into the container.
	Executable string
	// TempDir is where install prepares files (default: the system one).
	TempDir string
}

func (e *Env) setDefaults() {
	if e.Exec == nil {
		e.Exec = execCommand
	}
	if e.Command == nil {
		e.Command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return e.Exec(ctx, nil, name, args...)
		}
	}
	if e.Executable == "" {
		e.Executable, _ = os.Executable()
	}
	if e.HTTPClient == nil {
		e.HTTPClient = &http.Client{Timeout: 10 * time.Minute}
	}
	if e.Now == nil {
		e.Now = time.Now
	}
	if e.Getenv == nil {
		e.Getenv = os.Getenv
	}
	if e.IsRoot == nil {
		e.IsRoot = func() bool { return os.Geteuid() == 0 }
	}
	if e.Stdout == nil {
		e.Stdout = os.Stdout
	}
	if e.Stderr == nil {
		e.Stderr = os.Stderr
	}
	if e.Stdin == nil {
		e.Stdin = os.Stdin
	}
}

func execCommand(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		cmd.Stdin = strings.NewReader(string(stdin))
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return out, fmt.Errorf("%s: %w: %s", name, err, msg)
		}
		return out, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

// newContainer holds the settings of a container to create.
type newContainer struct {
	vmid            int
	hostname        string
	storage         string
	templateStorage string
	bridge          string
	vlan            int
	ip              string // "dhcp" or CIDR
	gateway         string
}

// installer holds the state of one install run.
type installer struct {
	o         Options
	env       Env
	ui        *tui.UI
	sess      *setup.Session
	api       *pve.Client
	runners   setup.Settings
	localNode string
	staging   string

	ct    *container    // the container, once it exists
	newCT *newContainer // settings of the container to create

	// GARM state found in the container (status is nil when GARM is not
	// running there yet).
	status *SetupResult

	publicURL string
	creds     *Credentials
	entity    *EntityRequest
	pool      *garm.NewPool
	poolKept  bool // the entity already has a Proxmox pool: pool is not used

	result SetupResult
}

// Run runs install.
func Run(ctx context.Context, o Options, env Env) error {
	env.setDefaults()
	u := env.UI
	if u == nil {
		u = tui.New(env.Stdin, env.Stderr, env.Interactive, env.ReadPassword)
		env.UI = u
	}
	setDefaults(&o)
	if !env.IsRoot() {
		return errors.New("install must run as root on a Proxmox VE node")
	}
	if _, err := env.Exec(ctx, nil, "pct", "list"); err != nil {
		return fmt.Errorf("install must run on a Proxmox VE node (pct list failed: %w)", err)
	}
	if !u.Interactive() && !o.Yes {
		return errors.New("install needs a terminal to ask its questions; without one, pass --yes and the settings as flags")
	}

	staging, err := os.MkdirTemp(env.TempDir, "garm-install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)

	so := o.Init
	so.FileRoot = staging
	so.ConfigFile, so.TokenSecretFile, so.CACertOut = ctProviderConfig, ctTokenSecret, ctCACert
	so.ProviderExecPath = ctProvider
	so.Yes = o.Yes
	so.APIURL, so.AdminTokenID, so.AdminUser = "", "", ""

	sess, err := setup.Connect(ctx, so, env.Env)
	if err != nil {
		return err
	}
	defer sess.Close()
	if !sess.Local() {
		return errors.New("install must run as root on a Proxmox VE node")
	}
	i := &installer{o: o, env: env, ui: u, sess: sess, api: sess.API(), staging: staging}
	nodes, err := i.api.ClusterNodes(ctx)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if n.Local {
			i.localNode = n.Name
		}
	}
	if i.localNode == "" {
		return errors.New("cannot tell which node install runs on")
	}
	return i.run(ctx)
}

func setDefaults(o *Options) {
	if o.CTHostname == "" {
		o.CTHostname = DefaultHostname
	}
	if o.CTMemoryMB == 0 {
		o.CTMemoryMB = DefaultCTMemoryMB
	}
	if o.CTCores == 0 {
		o.CTCores = DefaultCTCores
	}
	if o.CTDiskGB == 0 {
		o.CTDiskGB = DefaultCTDiskGB
	}
	if o.GARMVersion == "" {
		o.GARMVersion = DefaultGARMVersion
	}
	if o.Flavor == "" {
		o.Flavor = DefaultFlavor
	}
}

func (i *installer) run(ctx context.Context) error {
	if err := i.findContainer(ctx); err != nil {
		return err
	}
	if i.ct != nil {
		if err := i.readContainerState(ctx); err != nil {
			return err
		}
	}
	if err := i.sess.Resolve(ctx); err != nil {
		return err
	}
	i.runners = i.sess.Settings()
	if err := i.resolveContainer(ctx); err != nil {
		return err
	}
	if err := i.resolveGitHub(ctx); err != nil {
		return err
	}
	if err := i.confirm(); err != nil {
		return err
	}

	if err := i.sess.Apply(ctx); err != nil {
		return err
	}
	if err := i.ensureContainer(ctx); err != nil {
		return err
	}
	if err := i.provision(ctx); err != nil {
		return err
	}
	if err := i.configureGARM(ctx); err != nil {
		return err
	}
	i.printSummary()
	return nil
}

// readContainerState copies the provider files of an earlier run out of the
// container, so that init keeps its settings and token, and asks GARM what
// it already knows.
func (i *installer) readContainerState(ctx context.Context) error {
	for _, f := range []string{ctProviderConfig, ctTokenSecret, ctCACert} {
		if _, err := i.pull(ctx, f, i.staging+f); err != nil {
			return err
		}
	}
	for _, f := range []string{ctAdminPassword, ctUnit, ctProvider} {
		if ok, err := i.exists(ctx, f); err != nil || !ok {
			return err
		}
	}
	if _, err := i.sh(ctx, "systemctl start garm"); err != nil {
		i.ui.Warn("could not start GARM: %v", err)
		return nil
	}
	// The program in the container may be an older version, which does
	// not report everything that this one needs.
	if err := i.push(ctx, i.env.Executable, ctStatusProgram, "0700", "root"); err != nil {
		return err
	}
	res, err := i.garmSetup(ctx, ctStatusProgram, SetupRequest{StatusOnly: true})
	if _, rmErr := i.sh(ctx, "rm -f "+ctStatusProgram); rmErr != nil {
		i.ui.Warn("could not remove %s from the container: %v", ctStatusProgram, rmErr)
	}
	if err != nil {
		i.ui.Warn("could not read the GARM settings: %v", err)
		return nil
	}
	if res.Initialized {
		i.status = &res
		i.ui.Info("GARM is running; it knows %d credentials, %d repositories and %d organizations",
			len(res.Credentials), len(res.Repositories), len(res.Organizations))
	}
	return nil
}

// resolveContainer settles the settings of a new container.
func (i *installer) resolveContainer(ctx context.Context) error {
	if i.ct != nil {
		return nil
	}
	n := &newContainer{hostname: i.o.CTHostname}
	guests, err := i.api.Guests(ctx)
	if err != nil {
		return err
	}
	used := map[int]bool{}
	for _, g := range guests {
		used[g.VMID] = true
	}

	// VMID: by default the one after the runner range.
	def := i.o.CTVMID
	if def == 0 {
		def = i.runners.VMIDMax + 1
		for used[def] || (def >= i.runners.VMIDMin && def <= i.runners.VMIDMax) {
			def++
		}
	}
	answer, err := i.ui.AskValid("VMID of the GARM container", strconv.Itoa(def), func(a string) error {
		id, err := strconv.Atoi(a)
		switch {
		case err != nil || id < 100 || id > 999999999:
			return fmt.Errorf("%q is not a valid VMID (100-999999999)", a)
		case id >= i.runners.VMIDMin && id <= i.runners.VMIDMax:
			return fmt.Errorf("VMID %d is in the runner range %d-%d", id, i.runners.VMIDMin, i.runners.VMIDMax)
		case used[id]:
			return fmt.Errorf("VMID %d is already used", id)
		}
		return nil
	})
	if err != nil {
		return err
	}
	n.vmid, _ = strconv.Atoi(answer)

	// Storages of this node.
	storages, err := i.api.NodeStorages(ctx, i.localNode)
	if err != nil {
		return err
	}
	var rootdir, vztmpl []string
	for _, s := range storages {
		if !s.Enabled || !s.Active {
			continue
		}
		if slices.Contains(s.Content, "rootdir") {
			rootdir = append(rootdir, s.ID)
		}
		if slices.Contains(s.Content, "vztmpl") {
			vztmpl = append(vztmpl, s.ID)
		}
	}
	if len(rootdir) == 0 {
		return fmt.Errorf("no storage of %s can hold container disks (content \"Container\")", i.localNode)
	}
	if len(vztmpl) == 0 {
		return fmt.Errorf("no storage of %s can hold container templates (content \"Container template\")", i.localNode)
	}
	// An explicit setting is kept as the default even when it is invalid,
	// so that it is refused rather than replaced.
	def2 := i.o.CTStorage
	if def2 == "" {
		def2 = firstOf(rootdir, i.runners.DiskStorage, "local-lvm", "local-zfs")
	}
	if n.storage, err = i.ui.AskValid("Storage for the container disk ("+strings.Join(rootdir, ", ")+")", def2, oneOf(rootdir, "this storage cannot hold container disks")); err != nil {
		return err
	}
	n.templateStorage = firstOf(vztmpl, i.o.CTTemplateStorage, defaultTmplStorage)
	if i.o.CTTemplateStorage != "" && n.templateStorage != i.o.CTTemplateStorage {
		return fmt.Errorf("storage %q cannot hold container templates (choices: %s)", i.o.CTTemplateStorage, strings.Join(vztmpl, ", "))
	}

	// Network.
	bridges, err := i.api.Bridges(ctx, i.localNode)
	if err != nil {
		return err
	}
	var names []string
	for _, b := range bridges {
		names = append(names, b.Name)
	}
	slices.Sort(names)
	defBridge := i.o.CTBridge
	if defBridge == "" {
		defBridge = firstOf(names, i.runners.Bridge)
	}
	if n.bridge, err = i.ui.AskValid("Network bridge of the container ("+strings.Join(names, ", ")+")",
		defBridge, oneOf(names, "no such bridge")); err != nil {
		return err
	}
	vlan := i.runners.VLAN
	if i.o.CTVLAN >= 0 {
		vlan = i.o.CTVLAN
	}
	answer, err = i.ui.AskValid("VLAN tag of the container (0 for none)", strconv.Itoa(vlan), func(a string) error {
		v, err := strconv.Atoi(a)
		if err != nil || v < 0 || v > 4094 {
			return errors.New("enter a number between 0 and 4094")
		}
		return nil
	})
	if err != nil {
		return err
	}
	n.vlan, _ = strconv.Atoi(answer)
	ip := i.o.CTIP
	if ip == "" {
		ip = "dhcp"
	}
	if n.ip, err = i.ui.AskValid("Address of the container: dhcp, or a fixed one like 192.168.1.50/24", ip, checkIP); err != nil {
		return err
	}
	if n.ip != "dhcp" {
		if n.gateway, err = i.ui.AskValid("Gateway of the container", i.o.CTGateway, checkGateway); err != nil {
			return err
		}
	}
	i.newCT = n
	return nil
}

// resolveGitHub settles the public URL, the GitHub credentials, the
// repository or organization and the pool.
func (i *installer) resolveGitHub(ctx context.Context) error {
	var err error
	def := i.o.PublicURL
	if def == "" && i.status != nil {
		def = strings.TrimSuffix(strings.TrimSuffix(i.status.Controller.WebhookURL, "/"), "/webhooks")
	}
	if def == "" && !i.ui.Interactive() {
		return errors.New("--public-url is required without a terminal")
	}
	i.publicURL, err = i.ui.AskValid("Public URL of GARM, where GitHub sends its webhooks (for example https://garm.example.com)", def, checkPublicURL)
	if err != nil {
		return err
	}
	i.publicURL = strings.TrimSuffix(i.publicURL, "/")

	// Repository or organization. On a new run, the default is the first
	// one GARM already serves with Proxmox runners.
	target := i.o.Repo
	if target == "" {
		target = i.o.Org
	}
	if target == "" && i.status != nil && len(i.status.Entities) > 0 {
		target = i.status.Entities[0].Name
		if k := slices.IndexFunc(i.status.Entities, func(s EntityStatus) bool { return s.ProxmoxPool }); k >= 0 {
			target = i.status.Entities[k].Name
		}
	}
	if target == "" && !i.ui.Interactive() {
		return errors.New("--repo or --org is required without a terminal")
	}
	target, err = i.ui.AskValid("GitHub repository (owner/name) or organization that the runners serve", target, checkTarget)
	if err != nil {
		return err
	}
	e := &EntityRequest{Kind: garm.KindOrg, Name: target}
	if owner, name, ok := strings.Cut(target, "/"); ok {
		e.Kind, e.Owner, e.Name = garm.KindRepo, owner, name
	}
	e.WebhookSecretFile = webhookSecretFile(*e)
	if e.Credentials, err = i.resolveCredentials(ctx, *e); err != nil {
		return err
	}
	i.entity = e

	// Pool. It is only created when the entity has no Proxmox pool yet.
	labels := i.o.RunnerLabels
	if labels == "" {
		labels = DefaultLabels
	}
	known := i.status != nil && slices.ContainsFunc(i.status.Entities, func(s EntityStatus) bool {
		return s.Kind == e.Kind && strings.EqualFold(s.Name, e.String()) && s.ProxmoxPool
	})
	if !known {
		if labels, err = i.ui.AskValid("Runner labels, for runs-on in workflows (comma-separated)", labels, checkLabels); err != nil {
			return err
		}
	}
	maxRunners := i.o.MaxRunners
	if maxRunners == 0 {
		maxRunners = DefaultMaxRunners
	}
	if !known {
		answer, err := i.ui.AskValid("Maximum number of runners at the same time", strconv.Itoa(int(maxRunners)), func(a string) error {
			n, err := strconv.Atoi(a)
			if err != nil || n < 1 || n > 1000 {
				return errors.New("enter a number between 1 and 1000")
			}
			return nil
		})
		if err != nil {
			return err
		}
		n, _ := strconv.Atoi(answer)
		maxRunners = uint(n)
	}
	i.poolKept = known
	if i.o.MinIdleRunners > maxRunners {
		return fmt.Errorf("--min-idle-runners (%d) is larger than the maximum number of runners (%d)", i.o.MinIdleRunners, maxRunners)
	}
	i.pool = &garm.NewPool{
		ProviderName: ProviderName, MaxRunners: maxRunners, MinIdleRunners: i.o.MinIdleRunners,
		Image: i.runners.Template, Flavor: i.o.Flavor, OSType: "linux", OSArch: osArch(),
		Tags: splitLabels(labels), Enabled: true, RunnerBootstrapTimeout: runnerBootstrapMins,
	}
	return nil
}

// resolveCredentials picks the GitHub credentials of e. A fine-grained token
// works for one account or organization only, so a new owner gets
// credentials of its own (github-<owner>), unless --github-credentials
// names existing ones. New tokens are checked with GitHub.
func (i *installer) resolveCredentials(ctx context.Context, e EntityRequest) (string, error) {
	var (
		existing []string
		entities []EntityStatus
	)
	if i.status != nil {
		existing, entities = i.status.Credentials, i.status.Entities
	}
	if name := i.o.GitHubCredentials; name != "" {
		if !slices.Contains(existing, name) {
			return "", fmt.Errorf("--github-credentials: GARM has no credentials named %q (it has: %s)", name, strings.Join(existing, ", "))
		}
		return name, nil
	}
	owner := e.Owner
	if e.Kind == garm.KindOrg {
		owner = e.Name
	}
	// Credentials that already run runners for this owner work.
	for _, s := range entities {
		if strings.EqualFold(s.Owner, owner) && s.ProxmoxPool && s.Credentials != "" {
			return s.Credentials, nil
		}
	}
	name := CredentialsName
	if len(entities) > 0 {
		name = CredentialsName + "-" + strings.ToLower(owner)
	}
	if slices.Contains(existing, name) {
		// Added by an earlier run that stopped before the pool.
		return name, nil
	}

	if len(existing) > 0 {
		tokenGiven := i.o.GitHubTokenFile != "" || i.o.GitHubAppID != 0 || strings.TrimSpace(i.env.Getenv(EnvGitHubToken)) != ""
		switch {
		case tokenGiven:
		case i.ui.Interactive():
			i.ui.Info("A fine-grained GitHub token works for one account or organization only.")
			choices := append([]string{"new"}, existing...)
			answer, err := i.ui.AskValid(fmt.Sprintf("GitHub credentials for %s: new, or existing ones (%s)", owner, strings.Join(existing, ", ")),
				"new", oneOf(choices, "answer "+strings.Join(choices, ", ")))
			if err != nil {
				return "", err
			}
			if answer != "new" {
				return answer, nil
			}
		default:
			return "", fmt.Errorf("%s needs GitHub credentials of its own: pass a token for it in %s or with --github-token-file,\n"+
				"or reuse existing credentials with --github-credentials (GARM has: %s)", owner, EnvGitHubToken, strings.Join(existing, ", "))
		}
	}

	// A typed token that GitHub refuses is asked again.
	typed := i.ui.Interactive() && i.o.GitHubTokenFile == "" && strings.TrimSpace(i.env.Getenv(EnvGitHubToken)) == ""
	for attempt := 1; ; attempt++ {
		c, err := i.askCredentials(name)
		if err != nil {
			return "", err
		}
		if c.AuthType == "pat" {
			err := i.checkGitHubToken(ctx, c.Token, e)
			var unchecked errUnchecked
			switch {
			case errors.As(err, &unchecked):
				i.ui.Warn("could not check the token with GitHub: %v", err)
			case err != nil && typed && attempt < 3:
				i.ui.Warn("%v", err)
				continue
			case err != nil:
				return "", err
			default:
				i.ui.Info("the token can manage the runners of %s", e)
			}
		}
		i.creds = c
		return name, nil
	}
}

func (i *installer) askCredentials(name string) (*Credentials, error) {
	auth := i.o.GitHubAuth
	if auth == "" {
		auth = "pat"
		if i.o.GitHubAppID != 0 {
			auth = "app"
		}
		var err error
		auth, err = i.ui.AskValid("GitHub access: a personal access token or a GitHub App (pat/app)", auth, oneOf([]string{"pat", "app"}, "answer pat or app"))
		if err != nil {
			return nil, err
		}
	}
	c := &Credentials{Name: name, AuthType: auth}
	switch auth {
	case "pat":
		tok, err := i.secret(i.o.GitHubTokenFile, EnvGitHubToken, "GitHub personal access token (hidden)")
		if err != nil {
			return nil, err
		}
		c.Token = tok
	case "app":
		var err error
		if c.AppID, err = i.askInt("GitHub App ID", i.o.GitHubAppID); err != nil {
			return nil, err
		}
		if c.InstallationID, err = i.askInt("GitHub App installation ID", i.o.GitHubAppInstallID); err != nil {
			return nil, err
		}
		path, err := i.ui.AskValid("Path of the GitHub App private key (.pem)", i.o.GitHubAppKeyFile, func(a string) error {
			_, err := os.Stat(a)
			return err
		})
		if err != nil {
			return nil, err
		}
		key, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		c.PrivateKey = string(key)
	default:
		return nil, fmt.Errorf("--github-auth must be pat or app, not %q", auth)
	}
	return c, nil
}

// secret reads a secret from a file, else from an environment variable,
// else from the terminal.
func (i *installer) secret(file, envVar, prompt string) (string, error) {
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		if s := strings.TrimSpace(string(data)); s != "" {
			return s, nil
		}
		return "", fmt.Errorf("%s is empty", file)
	}
	if s := strings.TrimSpace(i.env.Getenv(envVar)); s != "" {
		return s, nil
	}
	for {
		s, err := i.ui.Password(prompt)
		if err != nil {
			return "", fmt.Errorf("%w (or set %s)", err, envVar)
		}
		if s = strings.TrimSpace(s); s != "" {
			return s, nil
		}
	}
}

func (i *installer) askInt(question string, def int64) (int64, error) {
	d := ""
	if def != 0 {
		d = strconv.FormatInt(def, 10)
	}
	answer, err := i.ui.AskValid(question, d, func(a string) error {
		if n, err := strconv.ParseInt(a, 10, 64); err != nil || n <= 0 {
			return errors.New("enter a positive number")
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(answer, 10, 64)
}

// confirm shows the plan of init and of install, and asks for a go-ahead.
func (i *installer) confirm() error {
	i.sess.PrintPlan()
	i.ui.Step("Plan for GARM")
	if i.ct != nil {
		i.ui.Info("Container:        %d (%s) on %s, kept", i.ct.vmid, i.ct.hostname, i.ct.node)
	} else {
		n := i.newCT
		addr := "DHCP"
		if n.ip != "dhcp" {
			addr = n.ip + " via " + n.gateway
		}
		vlan := ""
		if n.vlan != 0 {
			vlan = fmt.Sprintf(" (VLAN %d)", n.vlan)
		}
		i.ui.Info("Container:        %d (%s) on %s, Debian, %d cores, %d MB, %d GB on %s", n.vmid, n.hostname, i.localNode, i.o.CTCores, i.o.CTMemoryMB, i.o.CTDiskGB, n.storage)
		i.ui.Info("Network:          %s%s, %s", n.bridge, vlan, addr)
	}
	i.ui.Info("GARM:             %s, port %d", i.o.GARMVersion, GARMPort)
	i.ui.Info("Public URL:       %s (webhooks under %s/webhooks)", i.publicURL, i.publicURL)
	if i.creds != nil {
		kind := "personal access token"
		if i.creds.AuthType == "app" {
			kind = fmt.Sprintf("GitHub App %d", i.creds.AppID)
		}
		i.ui.Info("GitHub access:    %s", kind)
	}
	if i.entity != nil {
		what := "repository"
		if i.entity.Kind == garm.KindOrg {
			what = "organization"
		}
		i.ui.Info("Serves:           %s %s", what, i.entity)
		if i.poolKept {
			i.ui.Info("Runner pool:      the existing one, unchanged (see garm-cli pool list)")
		} else {
			i.ui.Info("Runner pool:      labels %s, up to %d runners, flavor %s, image %s",
				strings.Join(i.pool.Tags, ","), i.pool.MaxRunners, i.pool.Flavor, i.pool.Image)
		}
	}
	if i.o.Yes {
		return nil
	}
	ok, err := i.ui.AskBool("Proceed?", true)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("canceled")
	}
	return nil
}

// provision installs GARM, the provider and their files in the container,
// and (re)starts GARM when something changed.
func (i *installer) provision(ctx context.Context) error {
	i.ui.Step("Installing GARM %s and the provider in container %d", i.o.GARMVersion, i.ct.vmid)
	script := `set -e
if [ ! -e /etc/ssl/certs/ca-certificates.crt ]; then
	export DEBIAN_FRONTEND=noninteractive
	apt-get update -q >/dev/null
	apt-get install -y -q ca-certificates >/dev/null
fi
id garm >/dev/null 2>&1 || useradd --system --home-dir ` + ctStateDir + ` --no-create-home --shell /usr/sbin/nologin garm
install -d -m 0750 -o root -g garm ` + ctConfigDir + `
# "pct exec" runs commands with PATH=/sbin:/bin:/usr/sbin:/usr/bin, so
# that "pct exec ID -- garm-cli ..." works from the host.
ln -sfn ` + ctGARMCLI + ` /usr/bin/garm-cli
ln -sfn ` + ctProvider + ` /usr/bin/garm-provider-proxmox
`
	if _, err := i.sh(ctx, script); err != nil {
		return fmt.Errorf("preparing container %d: %w", i.ct.vmid, err)
	}

	before, err := i.checksums(ctx)
	if err != nil {
		return err
	}

	// Programs.
	bin := i.staging + "/bin"
	if err := os.MkdirAll(bin, 0o700); err != nil {
		return err
	}
	i.ui.Info("downloading GARM %s", i.o.GARMVersion)
	garmPath, cliPath, err := i.downloadGARM(ctx, i.o.GARMVersion, bin)
	if err != nil {
		return err
	}
	for local, remote := range map[string]string{garmPath: ctBinDir + "/garm", cliPath: ctGARMCLI, i.env.Executable: ctProvider} {
		if err := i.push(ctx, local, remote, "0755", "root"); err != nil {
			return err
		}
	}

	// Provider files written by init.
	files := []struct {
		path, perms string
	}{
		{ctProviderConfig, "0640"},
		{ctTokenSecret, "0640"},
		{ctCACert, "0644"},
	}
	for _, f := range files {
		local := i.staging + f.path
		if _, err := os.Stat(local); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := i.push(ctx, local, f.path, f.perms, "garm"); err != nil {
			return err
		}
	}

	// GARM files, written once.
	if ok, err := i.exists(ctx, ctGARMConfig); err != nil {
		return err
	} else if !ok {
		cfg, err := renderGARMConfig()
		if err != nil {
			return err
		}
		if err := i.pushData(ctx, cfg, ctGARMConfig, "0640", "garm"); err != nil {
			return err
		}
	}
	if ok, err := i.exists(ctx, ctAdminPassword); err != nil {
		return err
	} else if !ok {
		pw, err := randomString(24)
		if err != nil {
			return err
		}
		if err := i.pushData(ctx, []byte(pw+"\n"), ctAdminPassword, "0600", "root"); err != nil {
			return err
		}
	}
	if err := i.pushData(ctx, []byte(garmUnit), ctUnit, "0644", "root"); err != nil {
		return err
	}

	after, err := i.checksums(ctx)
	if err != nil {
		return err
	}
	action := "start"
	if before != after {
		action = "restart"
	}
	if _, err := i.sh(ctx, "systemctl daemon-reload && systemctl enable --quiet garm && systemctl "+action+" garm"); err != nil {
		return fmt.Errorf("starting GARM in container %d: %w (see: pct exec %d -- journalctl -u garm)", i.ct.vmid, err, i.ct.vmid)
	}
	if action == "restart" {
		i.ui.Info("GARM (re)started")
	} else {
		i.ui.Info("GARM is running, nothing changed")
	}
	return nil
}

// checksums returns the checksums of the files that GARM uses, so that
// install restarts GARM only when one of them changed.
func (i *installer) checksums(ctx context.Context) (string, error) {
	files := []string{ctBinDir + "/garm", ctProvider, ctProviderConfig, ctTokenSecret, ctCACert, ctGARMConfig, ctUnit}
	var q []string
	for _, f := range files {
		q = append(q, shellQuote(f))
	}
	out, err := i.sh(ctx, "sha256sum "+strings.Join(q, " ")+" 2>/dev/null || true")
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// garmSetup runs "garm-provider-proxmox garm-setup" in the container.
func (i *installer) garmSetup(ctx context.Context, program string, req SetupRequest) (SetupResult, error) {
	req.GARMURL = fmt.Sprintf("http://127.0.0.1:%d", GARMPort)
	req.Admin = Admin{Username: DefaultAdmin, Email: "admin@" + i.ct.hostname + ".local", PasswordFile: ctAdminPassword}
	in, err := json.Marshal(req)
	if err != nil {
		return SetupResult{}, err
	}
	out, err := i.pct(ctx, in, "exec", strconv.Itoa(i.ct.vmid), "--", program, "garm-setup")
	if err != nil {
		return SetupResult{}, err
	}
	var res SetupResult
	if err := json.Unmarshal(out, &res); err != nil {
		return SetupResult{}, fmt.Errorf("reading the answer of garm-setup: %w", err)
	}
	return res, nil
}

// configureGARM connects GARM to GitHub and adds the pool.
func (i *installer) configureGARM(ctx context.Context) error {
	i.ui.Step("Configuring GARM")
	local := fmt.Sprintf("http://%s:%d", i.ct.ip, GARMPort)
	req := SetupRequest{
		Controller: garm.ControllerURLs{
			MetadataURL: local + "/api/v1/metadata",
			CallbackURL: local + "/api/v1/callbacks",
			WebhookURL:  i.publicURL + "/webhooks",
			AgentURL:    local + "/agent",
		},
		Credentials: i.creds,
		Entity:      i.entity,
		Pool:        i.pool,
		Profile:     &Profile{Name: ProfileName, Home: "/root", GARMCLI: ctGARMCLI},
	}
	res, err := i.garmSetup(ctx, ctProvider, req)
	if err != nil {
		return err
	}
	i.result = res
	report := func(created bool, what string) {
		if created {
			i.ui.Info("%s added", what)
		} else {
			i.ui.Info("%s already in place", what)
		}
	}
	report(res.AdminCreated, "admin user")
	if i.creds != nil {
		report(res.CredsCreated, "GitHub credentials "+i.creds.Name)
	}
	if i.entity != nil {
		report(res.EntityCreated, i.entity.String())
		if res.CredsChanged {
			i.ui.Info("%s now uses the GitHub credentials %s", i.entity, i.entity.Credentials)
		}
		if res.SecretReset {
			i.ui.Info("%s has a new webhook secret: install did not know the old one", i.entity)
		}
		report(res.PoolCreated, "runner pool")
	}
	report(res.ProfileCreated, "garm-cli profile of root")
	return nil
}

func (i *installer) printSummary() {
	out := i.env.Stdout
	r := i.result
	ct := i.ct
	webhook := r.Controller.ControllerWebhookURL
	if webhook == "" {
		webhook = i.publicURL + "/webhooks/" + r.Controller.ControllerID
	}
	fmt.Fprintf(out, `
GARM and the GARM Proxmox Provider are installed.

  Container:  %d (%s) on %s, address %s
  GARM:       %s, web interface http://%s:%d/ui/ (user %s)
              password: pct exec %d -- cat %s
  Runners:    template %s, VMIDs %d-%d, pool %s

1. Make GARM reachable from GitHub. In your tunnel or reverse proxy, send
   %s to http://%s:%d
   (only the /webhooks path has to be public).
`, ct.vmid, ct.hostname, ct.node, ct.ip, i.o.GARMVersion, ct.ip, GARMPort, DefaultAdmin,
		ct.vmid, ctAdminPassword, i.runners.Template, i.runners.VMIDMin, i.runners.VMIDMax, i.runners.Pool,
		i.publicURL, ct.ip, GARMPort)

	if i.entity == nil {
		fmt.Fprintf(out, `
2. Add a repository or organization and a pool with garm-cli, in the
   container (pct enter %d): see "garm-cli repo add --help".
`, ct.vmid)
	} else {
		where := "the repository " + i.entity.String()
		if i.entity.Kind == garm.KindOrg {
			where = "the organization " + i.entity.String()
		}
		secret := r.WebhookSecret
		action := "Add webhook"
		if r.SecretReset {
			action = "Add webhook (or edit the existing one: the secret changed)"
		}
		labels := r.PoolTags
		if len(labels) == 0 {
			labels = i.pool.Tags
		}
		runsOn := labels[0]
		if len(labels) > 1 {
			runsOn = "[" + strings.Join(labels, ", ") + "]"
		}
		fmt.Fprintf(out, `
2. On GitHub, in %s, open Settings > Webhooks > %s:
     Payload URL:   %s
     Content type:  application/json
     Secret:        %s
     Events:        "Let me select individual events", then only "Workflow jobs"

3. Use the runners in a workflow:
     runs-on: %s
`, where, action, webhook, secret, runsOn)
	}
	fmt.Fprintf(out, `
Manage GARM with garm-cli, from this node:
  pct exec %d -- garm-cli runner list
or inside the container (pct enter %d).
Run install again at any time: it keeps what is already in place.
`, ct.vmid, ct.vmid)
}

// webhookSecretFile is where the webhook secret of an entity is kept in the
// container: one file per repository or organization. GitHub owner names
// hold no "_", so "repo-owner_name" cannot clash.
func webhookSecretFile(e EntityRequest) string {
	if e.Kind == garm.KindRepo {
		return ctWebhookSecrets + "/repo-" + e.Owner + "_" + e.Name
	}
	return ctWebhookSecrets + "/org-" + e.Name
}

// Validation helpers.

func checkPublicURL(s string) error {
	if s == "" {
		return errors.New("enter the public URL, like https://garm.example.com")
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%q is not an http(s) URL like https://garm.example.com", s)
	}
	return nil
}

var (
	ghName = `[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})`
	ghRepo = `[A-Za-z0-9._-]{1,100}`
)

func checkTarget(s string) error {
	if s == "" {
		return errors.New("enter owner/name for a repository, or the name of an organization")
	}
	owner, name, isRepo := strings.Cut(s, "/")
	if isRepo {
		if !matches(ghName, owner) || !matches(ghRepo, name) {
			return fmt.Errorf("%q is not a GitHub repository like owner/name", s)
		}
		return nil
	}
	if !matches(ghName, s) {
		return fmt.Errorf("%q is not a GitHub organization name (or owner/name for a repository)", s)
	}
	return nil
}

func checkLabels(s string) error {
	labels := splitLabels(s)
	if len(labels) == 0 {
		return errors.New("enter at least one label")
	}
	for _, l := range labels {
		if strings.EqualFold(l, "self-hosted") {
			return errors.New("do not use self-hosted: GARM routes jobs by their exact labels")
		}
		if !matches(`[A-Za-z0-9._-]{1,100}`, l) {
			return fmt.Errorf("label %q may only hold letters, digits, dots, dashes and underscores", l)
		}
	}
	return nil
}

func splitLabels(s string) []string {
	var out []string
	for _, l := range strings.Split(s, ",") {
		if l = strings.TrimSpace(l); l != "" && !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	return out
}

// osArch is the runner architecture in GARM terms.
func osArch() string {
	if goarch == "arm64" {
		return "arm64"
	}
	return "amd64"
}

// oneOf accepts the values of list.
func oneOf(list []string, msg string) func(string) error {
	return func(a string) error {
		if slices.Contains(list, a) {
			return nil
		}
		return fmt.Errorf("%s (choices: %s)", msg, strings.Join(list, ", "))
	}
}

// firstOf returns the first preference found in list, else the first item.
func firstOf(list []string, prefs ...string) string {
	for _, p := range prefs {
		if p != "" && slices.Contains(list, p) {
			return p
		}
	}
	if len(list) > 0 {
		return list[0]
	}
	return ""
}

func matches(pattern, s string) bool {
	ok, _ := regexp.MatchString("^(?:"+pattern+")$", s)
	return ok
}

// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

// Package setup implements "garm-provider-proxmox init": it prepares a
// Proxmox VE cluster for the GARM Proxmox Provider (role, user, API token,
// pool, storage, runner template) and writes the provider configuration.
// Every step checks what exists first, so running init again is safe.
package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Impre-visible/garm-provider-proxmox/internal/config"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
	"github.com/Impre-visible/garm-provider-proxmox/internal/tui"
)

// Defaults.
const (
	DefaultConfigFile      = "/etc/garm/garm-provider-proxmox.toml"
	DefaultTokenSecretFile = "/etc/garm/proxmox-token-secret"
	DefaultCACertOut       = "/etc/garm/pve-root-ca.pem"
	DefaultUser            = "garm@pve"
	DefaultTokenName       = "provider"
	DefaultPool            = "garm-runners"
	DefaultISOStorage      = "garm-cloudinit"
	DefaultISOStoragePath  = "/var/lib/vz/garm-cloudinit"
	DefaultVMIDRange       = "7000-7099"
	DefaultExecutable      = "/usr/local/bin/garm-provider-proxmox"

	templateTag = pve.TemplateTag
	// minVersion is the oldest supported Proxmox VE release.
	minMajor, minMinor = 8, 4
)

// Template build settings. Tests shorten them.
var (
	TemplateSetupTimeout = 30 * time.Minute
	TemplatePollInterval = 5 * time.Second
	TemplateDiskSize     = "8G"
)

// Options are the settings of an init run. Zero values mean "ask, or use
// the existing configuration, or the default".
type Options struct {
	// Admin connection. With an empty APIURL, init runs in local mode: on a
	// Proxmox VE node, as root, with a temporary root API token.
	APIURL               string
	AdminTokenID         string
	AdminTokenSecretFile string
	AdminUser            string
	CACertFile           string
	TLSFingerprint       string
	InsecureSkipVerify   bool

	// What to set up.
	Nodes            []string
	VMIDRange        string // "7000-7099"
	TemplateVMID     int
	Image            string
	NoDocker         bool
	DiskStorage      string
	Bridge           string
	VLAN             int
	Pool             string
	User             string
	ISOStorage       string
	ISOStoragePath   string
	RebuildTemplate  bool
	RotateToken      bool
	ProviderAPIURL   string
	ProviderExecPath string

	// Files.
	ConfigFile      string
	TokenSecretFile string
	CACertOut       string
	// FileRoot, when set, is where init reads and writes the three files
	// above: ConfigFile is read from and written to FileRoot+ConfigFile,
	// while the paths written in the configuration stay as given. The
	// install command uses it to prepare the files of the GARM container
	// on the Proxmox host.
	FileRoot string

	// Yes accepts every default without asking.
	Yes bool
}

// Env is the outside world of an init run. Tests replace parts of it.
type Env struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Interactive allows questions. It is false when stdin is not a
	// terminal.
	Interactive bool
	Getenv      func(string) string
	// Command runs a program and returns its standard output.
	Command func(ctx context.Context, name string, args ...string) ([]byte, error)
	// ReadPassword reads a secret without echo.
	ReadPassword func() (string, error)
	// UI, when set, replaces the UI built from Stdin, Stderr, Interactive
	// and ReadPassword, so that a caller and init share one input stream.
	UI *tui.UI
	// IsRoot reports whether init runs as root.
	IsRoot func() bool
	// PVEDir is the Proxmox cluster file system (/etc/pve).
	PVEDir string
	// LocalAPIURL is the API of the local node in local mode.
	LocalAPIURL string
	// HTTPClient downloads image checksums.
	HTTPClient *http.Client
	// Catalog lists the images that can be installed.
	Catalog []Image
	Now     func() time.Time
}

func (e *Env) setDefaults() {
	if e.Stdin == nil {
		e.Stdin = os.Stdin
	}
	if e.Stdout == nil {
		e.Stdout = os.Stdout
	}
	if e.Stderr == nil {
		e.Stderr = os.Stderr
	}
	if e.Getenv == nil {
		e.Getenv = os.Getenv
	}
	if e.Command == nil {
		e.Command = runCommand
	}
	if e.IsRoot == nil {
		e.IsRoot = func() bool { return os.Geteuid() == 0 }
	}
	if e.PVEDir == "" {
		e.PVEDir = "/etc/pve"
	}
	if e.LocalAPIURL == "" {
		e.LocalAPIURL = "https://127.0.0.1:8006"
	}
	if e.HTTPClient == nil {
		e.HTTPClient = &http.Client{Timeout: 2 * time.Minute}
	}
	if e.Catalog == nil {
		e.Catalog = Catalog
	}
	if e.Now == nil {
		e.Now = time.Now
	}
}

func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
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

// session holds the state of one init run.
type session struct {
	o   Options
	env Env
	ui  *tui.UI

	existing  *config.Config // configuration found on disk, if any
	api       *pve.Client
	local     bool        // local mode
	adminURL  string      // normalized admin API URL
	adminConn pve.Options // admin connection settings, without credentials
	major     int         // Proxmox VE major version

	// Discovered state.
	clusterNodes []pve.ClusterNode
	onlineNodes  []string
	storages     []pve.StorageConfig
	guests       []pve.Guest

	// Resolved settings.
	nodes       []string
	vmidMin     int
	vmidMax     int
	image       Image
	docker      bool
	diskStorage pve.StorageConfig
	bridgeZone  string // SDN zone of the bridge, for its permission
	bridge      string
	vlan        int
	pool        string
	user        string
	isoStorage  string
	isoPath     string
	providerURL string

	// Results.
	usedVMIDs   map[int]bool
	imageSum    string
	templates   map[string]int // node -> template VMID
	crossNode   bool
	tokenID     string
	tokenSecret string // only set when a new token was created
	tls         providerTLS
}

// Run runs init.
func Run(ctx context.Context, o Options, env Env) error {
	p, err := Connect(ctx, o, env)
	if err != nil {
		return err
	}
	defer p.Close()
	if err := p.Resolve(ctx); err != nil {
		return err
	}
	if err := p.s.confirm(); err != nil {
		return err
	}
	if err := p.Apply(ctx); err != nil {
		return err
	}
	p.s.printSummary()
	return nil
}

// Session is an init run split in phases, for the install command:
// Connect, then Resolve (which asks the questions), then Apply (which does
// the work without asking anything). Close must always be called.
type Session struct {
	s       *session
	cleanup func()
}

// Connect opens the admin connection and reads the state of the cluster.
// In local mode it creates a temporary root API token, which Close deletes.
// The returned Session is never nil.
func Connect(ctx context.Context, o Options, env Env) (*Session, error) {
	env.setDefaults()
	u := env.UI
	if u == nil {
		u = tui.New(env.Stdin, env.Stderr, env.Interactive, env.ReadPassword)
	}
	s := &session{o: o, env: env, ui: u}
	s.setFileDefaults()
	cleanup, err := s.connect(ctx)
	if err == nil {
		err = s.checkVersion(ctx)
	}
	if err == nil {
		err = s.discover(ctx)
	}
	if err != nil {
		cleanup()
		return nil, err
	}
	return &Session{s: s, cleanup: cleanup}, nil
}

// Close ends the session: in local mode it deletes the temporary API token.
func (p *Session) Close() {
	p.cleanup()
	p.cleanup = func() {}
}

// API is the admin connection.
func (p *Session) API() *pve.Client { return p.s.api }

// Local reports whether the session runs as root on a Proxmox VE node.
func (p *Session) Local() bool { return p.s.local }

// Resolve reads the existing configuration and settles every setting,
// asking the questions that the options leave open.
func (p *Session) Resolve(ctx context.Context) error {
	if err := p.s.loadExisting(); err != nil {
		return err
	}
	return p.s.resolve(ctx)
}

// PrintPlan shows what Apply will do.
func (p *Session) PrintPlan() { p.s.plan() }

// Settings are the resolved settings of a session.
type Settings struct {
	Nodes       []string
	VMIDMin     int
	VMIDMax     int
	Template    string // template name, also the image name of GARM pools
	DiskStorage string
	Bridge      string
	VLAN        int
	Pool        string
	ProviderURL string // Proxmox VE API URL that the provider uses
}

// Settings returns the resolved settings. Call it after Resolve.
func (p *Session) Settings() Settings {
	s := p.s
	return Settings{
		Nodes: slices.Clone(s.nodes), VMIDMin: s.vmidMin, VMIDMax: s.vmidMax,
		Template: s.image.Template, DiskStorage: s.diskStorage.ID,
		Bridge: s.bridge, VLAN: s.vlan, Pool: s.pool,
		ProviderURL: strings.TrimSuffix(s.providerURL, "/api2/json"),
	}
}

// Apply creates or updates everything and writes the files.
func (p *Session) Apply(ctx context.Context) error {
	s := p.s
	steps := []struct {
		name string
		fn   func(context.Context) error
	}{
		{"resource pool", s.ensurePool},
		{"roles", s.ensureRoles},
		{"ISO storage", s.ensureISOStorage},
		{"user and API token", s.ensureUserAndToken},
		{"runner templates", s.ensureTemplates},
		{"permissions", s.ensureACLs},
		{"provider TLS settings", s.chooseProviderTLS},
		{"configuration files", s.writeFiles},
		{"provider connection check", s.verify},
	}
	for _, st := range steps {
		if err := st.fn(ctx); err != nil {
			return err
		}
	}
	return nil
}

// file is where init reads and writes path: under FileRoot when it is set.
func (s *session) file(path string) string {
	if s.o.FileRoot == "" {
		return path
	}
	return filepath.Join(s.o.FileRoot, path)
}

func (s *session) setFileDefaults() {
	if s.o.ConfigFile == "" {
		s.o.ConfigFile = DefaultConfigFile
	}
	if s.o.TokenSecretFile == "" {
		s.o.TokenSecretFile = DefaultTokenSecretFile
	}
	if s.o.CACertOut == "" {
		s.o.CACertOut = DefaultCACertOut
	}
	if s.o.ProviderExecPath == "" {
		s.o.ProviderExecPath = DefaultExecutable
		if exe, err := os.Executable(); err == nil && !strings.Contains(exe, string(filepath.Separator)+"go-build") {
			s.o.ProviderExecPath = exe
		}
	}
}

// checkVersion refuses Proxmox VE releases older than 8.4.
func (s *session) checkVersion(ctx context.Context) error {
	v, err := s.api.Version(ctx)
	if err != nil {
		return err
	}
	major, minor, ok := parseVersion(v)
	if !ok {
		return fmt.Errorf("unexpected Proxmox VE version %q", v)
	}
	if major < minMajor || (major == minMajor && minor < minMinor) {
		return fmt.Errorf("init needs Proxmox VE %d.%d or later, this is %s", minMajor, minMinor, v)
	}
	s.major = major
	s.ui.Info("Proxmox VE %s", v)
	return nil
}

func parseVersion(v string) (major, minor int, ok bool) {
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(strings.TrimRightFunc(parts[1], func(r rune) bool { return r < '0' || r > '9' }))
	return major, minor, err1 == nil && err2 == nil
}

// discover reads the cluster state that the questions and checks need.
func (s *session) discover(ctx context.Context) error {
	var err error
	if s.clusterNodes, err = s.api.ClusterNodes(ctx); err != nil {
		return err
	}
	nodes, err := s.api.Nodes(ctx)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if n.Online {
			s.onlineNodes = append(s.onlineNodes, n.Name)
		}
	}
	slices.Sort(s.onlineNodes)
	if len(s.onlineNodes) == 0 {
		return errors.New("no online Proxmox VE node found")
	}
	if s.storages, err = s.api.StorageConfigs(ctx); err != nil {
		return err
	}
	if s.guests, err = s.api.Guests(ctx); err != nil {
		return err
	}
	return nil
}

func (s *session) storage(id string) (pve.StorageConfig, bool) {
	for _, st := range s.storages {
		if st.ID == id {
			return st, true
		}
	}
	return pve.StorageConfig{}, false
}

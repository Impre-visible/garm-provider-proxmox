// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package install

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Impre-visible/garm-provider-proxmox/internal/config"
	"github.com/Impre-visible/garm-provider-proxmox/internal/garm"
	"github.com/Impre-visible/garm-provider-proxmox/internal/garmfake"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pvefake"
	"github.com/Impre-visible/garm-provider-proxmox/internal/setup"
)

const (
	githubToken = "test-github-token-not-a-real-one"
	ctAddress   = "192.168.0.50"
	rootSecret  = "22222222-2222-2222-2222-222222222222"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// testbed is a fake Proxmox VE node with pct, a fake GARM release server
// and a fake GARM API.
type testbed struct {
	t       *testing.T
	srv     *pvefake.Server
	garm    *garmfake.Server
	release *httptest.Server
	github  *httptest.Server
	// ghTokens maps the tokens that the fake GitHub knows to the
	// repositories ("octo/hello") and organizations they can manage, or
	// only see ("octo-org:read").
	ghTokens map[string][]string
	pveDir   string
	tmp      string // TempDir of install
	exe      string // the provider program copied into the container
	pct      *fakePCT
	stdout   *syncBuffer
	stderr   *syncBuffer
	env      map[string]string
}

func newTestbed(t *testing.T) *testbed {
	t.Helper()
	pve.TaskPollInterval = time.Millisecond
	PollInterval = time.Millisecond
	ReadyTimeout = 5 * time.Second
	goarch = "amd64"

	tb := &testbed{t: t, pveDir: t.TempDir(), tmp: t.TempDir(), stdout: &syncBuffer{}, stderr: &syncBuffer{}, env: map[string]string{}}
	tb.srv = pvefake.New("garm@pve!unused", "unused", "pve1")
	t.Cleanup(tb.srv.Close)
	tb.srv.AddStorage(pvefake.Storage{ID: "local", Type: "dir", Path: "/var/lib/vz", Content: []string{"iso", "vztmpl", "backup"}})
	tb.srv.AddStorage(pvefake.Storage{ID: "local-lvm", Type: "lvmthin", Content: []string{"images", "rootdir"}})
	tb.srv.AddStorage(pvefake.Storage{ID: "VM-Thin", Type: "lvmthin", Content: []string{"images"}})
	tb.srv.AddVM(pvefake.VM{VMID: 1003, Node: "pve1", Config: map[string]string{"name": "precious"}})
	tb.srv.AddVM(pvefake.VM{VMID: 8000, Node: "pve1", Config: map[string]string{"name": "also-precious"}})
	// The runner template, built by an earlier init.
	tb.srv.AddVM(pvefake.VM{VMID: 7099, Node: "pve1", Template: true, Status: "stopped", Config: map[string]string{
		"name": "garm-debian-13", "tags": "garm-template", "scsi0": "VM-Thin:base-7099-disk-0,size=8G",
		"net0": "virtio,bridge=vmbr0", "cpu": "x86-64-v2-AES",
	}})

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tb.srv.Certificate().Raw})
	if err := os.MkdirAll(filepath.Join(tb.pveDir, "local"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"local/pve-ssl.pem", "pve-root-ca.pem"} {
		if err := os.WriteFile(filepath.Join(tb.pveDir, f), certPEM, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	tb.garm = garmfake.New()
	t.Cleanup(tb.garm.Close)

	mux := http.NewServeMux()
	for _, name := range []string{"garm", "garm-cli"} {
		archive := fmt.Sprintf("%s-linux-amd64.tgz", name)
		data := tgz(t, name, []byte("fake "+name+" program"))
		sum := sha256.Sum256(data)
		mux.HandleFunc("/v0.2.2/"+archive, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) })
		mux.HandleFunc("/v0.2.2/"+archive+".sha256", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), archive)
		})
	}
	tb.release = httptest.NewServer(mux)
	t.Cleanup(tb.release.Close)
	saved := GARMReleaseURL
	GARMReleaseURL = tb.release.URL
	t.Cleanup(func() { GARMReleaseURL = saved })

	tb.ghTokens = map[string][]string{githubToken: {"octo/hello"}}
	tb.github = httptest.NewServer(http.HandlerFunc(tb.serveGitHub))
	t.Cleanup(tb.github.Close)
	savedGitHub := GitHubAPIURL
	GitHubAPIURL = tb.github.URL
	t.Cleanup(func() { GitHubAPIURL = savedGitHub })

	tb.exe = filepath.Join(t.TempDir(), "garm-provider-proxmox")
	if err := os.WriteFile(tb.exe, []byte("fake provider program"), 0o755); err != nil {
		t.Fatal(err)
	}
	tb.pct = &fakePCT{t: t, root: t.TempDir(), srv: tb.srv, garm: tb.garm, perms: map[string]string{}}
	return tb
}

var reGitHubRunners = regexp.MustCompile(`^/(?:repos/([^/]+/[^/]+)|orgs/([^/]+))/actions/runners(/registration-token)?$`)

// ghRegistrationToken is what the fake GitHub returns as a runner
// registration token: it must never be printed.
const ghRegistrationToken = "AAAA-fake-registration-token"

// serveGitHub plays the GitHub API endpoints that list self-hosted runners
// and create a registration token.
func (tb *testbed) serveGitHub(w http.ResponseWriter, r *http.Request) {
	m := reGitHubRunners.FindStringSubmatch(r.URL.Path)
	register := m != nil && m[3] != ""
	if m == nil || (register && r.Method != http.MethodPost) || (!register && r.Method != http.MethodGet) ||
		r.Header.Get("X-GitHub-Api-Version") == "" || r.Header.Get("Accept") != "application/vnd.github+json" {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		return
	}
	target := m[1] + m[2]
	allowed, ok := tb.ghTokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	canWrite := slices.Contains(allowed, target)
	canRead := canWrite || slices.Contains(allowed, target+":read")
	switch {
	case !ok:
		http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
	case !canRead, register && !canWrite:
		http.Error(w, `{"message":"Resource not accessible by personal access token"}`, http.StatusForbidden)
	case register:
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"` + ghRegistrationToken + `","expires_at":"2026-12-20T12:00:00Z"}`))
	default:
		_, _ = w.Write([]byte(`{"total_count":0,"runners":[]}`))
	}
}

func tgz(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (tb *testbed) options(extra ...func(*Options)) Options {
	o := Options{
		Init: setup.Options{
			VMIDRange:      "7000-7099",
			DiskStorage:    "VM-Thin",
			ProviderAPIURL: tb.srv.URL,
		},
		CTVLAN:       -1,
		PublicURL:    "https://garm.example.com",
		Repo:         "octo/hello",
		RunnerLabels: "proxmox",
		MaxRunners:   4,
		Yes:          true,
	}
	for _, f := range extra {
		f(&o)
	}
	return o
}

func (tb *testbed) runEnv() Env {
	return Env{
		Env: setup.Env{
			Stdin: strings.NewReader(""), Stdout: tb.stdout, Stderr: tb.stderr,
			Getenv:      func(k string) string { return tb.env[k] },
			IsRoot:      func() bool { return true },
			PVEDir:      tb.pveDir,
			LocalAPIURL: tb.srv.URL,
			Catalog: []setup.Image{{
				ID: "debian-13", Name: "Debian 13 (trixie)", URL: tb.release.URL + "/unused.qcow2",
				SumsURL: tb.release.URL + "/unused", SumAlgo: "sha512", Template: "garm-debian-13",
			}},
		},
		Exec:       tb.pct.exec,
		Executable: tb.exe,
		TempDir:    tb.tmp,
	}
}

func (tb *testbed) run(o Options) error {
	tb.t.Helper()
	err := Run(context.Background(), o, tb.runEnv())
	if testing.Verbose() {
		tb.t.Logf("stderr:\n%s\nstdout:\n%s", tb.stderr.String(), tb.stdout.String())
	}
	return err
}

// ctFile reads a file of container vmid.
func (tb *testbed) ctFile(vmid int, path string) string {
	tb.t.Helper()
	data, err := os.ReadFile(tb.pct.path(vmid, path))
	if err != nil {
		tb.t.Fatalf("container file %s: %v", path, err)
	}
	return string(data)
}

func (tb *testbed) noLeak(secrets ...string) {
	tb.t.Helper()
	for _, s := range secrets {
		if s != "" && (strings.Contains(tb.stdout.String(), s) || strings.Contains(tb.stderr.String(), s)) {
			tb.t.Fatal("output leaks a secret")
		}
	}
}

// fakePCT plays pct: container files live in root/<vmid>.
type fakePCT struct {
	t    *testing.T
	root string
	srv  *pvefake.Server
	garm *garmfake.Server

	mu         sync.Mutex
	calls      []string
	perms      map[string]string // "vmid:path" -> "perms owner:group"
	garmActive bool
	starts     int
	restarts   int
	prepared   bool
}

func (f *fakePCT) path(vmid int, p string) string {
	return filepath.Join(f.root, strconv.Itoa(vmid), p)
}

var (
	reExists = regexp.MustCompile(`^if \[ -e '([^']*)' \]`)
	reQuoted = regexp.MustCompile(`'([^']*)'`)
)

func (f *fakePCT) exec(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	if name == "pveum" {
		return f.pveum(args)
	}
	if name != "pct" || len(args) == 0 {
		return nil, fmt.Errorf("unexpected command %s %v", name, args)
	}
	f.mu.Lock()
	f.calls = append(f.calls, strings.Join(args, " "))
	f.mu.Unlock()
	if args[0] == "list" {
		return []byte("VMID       Status     Lock         Name\n"), nil
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("pct %v: missing VMID", args)
	}
	vmid, err := strconv.Atoi(args[1])
	if err != nil {
		return nil, err
	}
	ct, ok := f.srv.GetVM(vmid)
	if !ok || ct.Type != "lxc" {
		return nil, fmt.Errorf("pct: container %d does not exist", vmid)
	}
	if ct.Status != "running" {
		return nil, fmt.Errorf("pct: container %d is not running", vmid)
	}
	switch args[0] {
	case "exec":
		if len(args) < 4 || args[2] != "--" {
			return nil, fmt.Errorf("pct exec %v: bad arguments", args)
		}
		return f.run(ctx, vmid, stdin, args[3:])
	case "push":
		if len(args) != 10 || args[4] != "--perms" || args[6] != "--user" || args[8] != "--group" {
			return nil, fmt.Errorf("pct push %v: bad arguments", args)
		}
		data, err := os.ReadFile(args[2])
		if err != nil {
			return nil, err
		}
		dst := f.path(vmid, args[3])
		if _, err := os.Stat(filepath.Dir(dst)); err != nil {
			return nil, fmt.Errorf("pct push: %s: no such directory", filepath.Dir(args[3]))
		}
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			return nil, err
		}
		f.mu.Lock()
		f.perms[fmt.Sprintf("%d:%s", vmid, args[3])] = args[5] + " " + args[7] + ":" + args[9]
		f.mu.Unlock()
		return nil, nil
	case "pull":
		data, err := os.ReadFile(f.path(vmid, args[2]))
		if err != nil {
			return nil, err
		}
		return nil, os.WriteFile(args[3], data, 0o600)
	}
	return nil, fmt.Errorf("unexpected pct %v", args)
}

// run plays a command in the container.
func (f *fakePCT) run(ctx context.Context, vmid int, stdin []byte, cmd []string) ([]byte, error) {
	switch {
	case cmd[0] == "ip":
		return []byte("2: eth0    inet " + ctAddress + "/24 brd 192.168.0.255 scope global dynamic eth0\n"), nil
	case cmd[0] == "mv" && len(cmd) == 4:
		f.mu.Lock()
		defer f.mu.Unlock()
		if p, ok := f.perms[fmt.Sprintf("%d:%s", vmid, cmd[2])]; ok {
			f.perms[fmt.Sprintf("%d:%s", vmid, cmd[3])] = p
			delete(f.perms, fmt.Sprintf("%d:%s", vmid, cmd[2]))
		}
		return nil, os.Rename(f.path(vmid, cmd[2]), f.path(vmid, cmd[3]))
	case (cmd[0] == ctProvider || cmd[0] == ctStatusProgram) && len(cmd) == 2 && cmd[1] == "garm-setup":
		// An older provider would not know everything garm-setup does now.
		if data, err := os.ReadFile(f.path(vmid, cmd[0])); err != nil || string(data) != "fake provider program" {
			return nil, fmt.Errorf("%s: unknown command garm-setup", cmd[0])
		}
		return f.garmSetup(ctx, vmid, stdin)
	case cmd[0] == "sh" && len(cmd) == 3 && cmd[1] == "-c":
		return f.shell(vmid, cmd[2])
	}
	return nil, fmt.Errorf("unexpected command in the container: %v", cmd)
}

func (f *fakePCT) shell(vmid int, script string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.Contains(script, "useradd"):
		for _, d := range []string{ctConfigDir, ctBinDir, "/etc/systemd/system", "/root"} {
			if err := os.MkdirAll(f.path(vmid, d), 0o755); err != nil {
				return nil, err
			}
		}
		f.prepared = true
		return nil, nil
	case reExists.MatchString(script):
		_, err := os.Stat(f.path(vmid, reExists.FindStringSubmatch(script)[1]))
		if err == nil {
			return []byte("yes\n"), nil
		}
		return []byte("no\n"), nil
	case strings.HasPrefix(script, "sha256sum "):
		var out strings.Builder
		for _, m := range reQuoted.FindAllStringSubmatch(script, -1) {
			data, err := os.ReadFile(f.path(vmid, m[1]))
			if err != nil {
				continue
			}
			sum := sha256.Sum256(data)
			fmt.Fprintf(&out, "%s  %s\n", hex.EncodeToString(sum[:]), m[1])
		}
		return []byte(out.String()), nil
	case script == "rm -f "+ctStatusProgram:
		delete(f.perms, fmt.Sprintf("%d:%s", vmid, ctStatusProgram))
		if err := os.Remove(f.path(vmid, ctStatusProgram)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, nil
	case script == "systemctl start garm":
		if _, err := os.Stat(f.path(vmid, ctUnit)); err != nil {
			return nil, errors.New("Unit garm.service not found.")
		}
		f.garmActive = true
		return nil, nil
	case strings.HasPrefix(script, "systemctl daemon-reload && systemctl enable --quiet garm && systemctl "):
		for _, p := range []string{ctGARMConfig, ctUnit, ctBinDir + "/garm", ctProvider, ctProviderConfig} {
			if _, err := os.Stat(f.path(vmid, p)); err != nil {
				return nil, fmt.Errorf("garm cannot start: %s is missing", p)
			}
		}
		if strings.HasSuffix(script, "restart garm") {
			f.restarts++
		} else {
			f.starts++
		}
		f.garmActive = true
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected script in the container: %q", script)
}

// garmSetup runs Configure as garm-setup would in the container, with the
// container paths mapped to the fake root.
func (f *fakePCT) garmSetup(ctx context.Context, vmid int, stdin []byte) ([]byte, error) {
	f.mu.Lock()
	active := f.garmActive
	f.mu.Unlock()
	if !active {
		return nil, errors.New("garm-setup: GARM is not running")
	}
	var req SetupRequest
	if err := json.Unmarshal(stdin, &req); err != nil {
		return nil, err
	}
	if req.GARMURL != fmt.Sprintf("http://127.0.0.1:%d", GARMPort) {
		return nil, fmt.Errorf("garm-setup: unexpected GARM URL %s", req.GARMURL)
	}
	req.GARMURL = f.garm.URL
	req.Admin.PasswordFile = f.path(vmid, req.Admin.PasswordFile)
	if req.Entity != nil {
		req.Entity.WebhookSecretFile = f.path(vmid, req.Entity.WebhookSecretFile)
	}
	if req.Profile != nil {
		req.Profile.Home = f.path(vmid, req.Profile.Home)
	}
	cli := func(_ context.Context, env []string, name string, args ...string) error {
		if name != ctGARMCLI || len(env) != 1 || !strings.HasPrefix(env[0], "HOME=") || args[0] != "profile" || args[1] != "add" {
			return fmt.Errorf("unexpected garm-cli call %v %v", env, args)
		}
		cfg := filepath.Join(strings.TrimPrefix(env[0], "HOME="), ".local", "share", "garm-cli", "config.toml")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
			return err
		}
		return os.WriteFile(cfg, []byte(fmt.Sprintf("[[manager]]\nname = %q\n", args[3])), 0o600)
	}
	res, err := Configure(ctx, req, cli)
	if err != nil {
		return nil, err
	}
	return json.Marshal(res)
}

// pveum plays the temporary root token of local mode.
func (f *fakePCT) pveum(args []string) ([]byte, error) {
	if len(args) < 5 || args[0] != "user" || args[1] != "token" || args[3] != "root@pam" {
		return nil, fmt.Errorf("unexpected pveum call %v", args)
	}
	full := "root@pam!" + args[4]
	switch args[2] {
	case "add":
		f.srv.AddToken(full, rootSecret)
		return json.Marshal(map[string]any{"full-tokenid": full, "value": rootSecret, "info": map[string]any{"privsep": 0}})
	case "remove":
		f.srv.RemoveToken(full)
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected pveum call %v", args)
}

func TestInstall(t *testing.T) {
	tb := newTestbed(t)
	tb.env[EnvGitHubToken] = githubToken
	o := tb.options()
	if err := tb.run(o); err != nil {
		t.Fatalf("install: %v\n%s", err, tb.stderr.String())
	}

	// The container: after the runner range, on a storage that holds
	// containers, DHCP on the runner bridge.
	ct, ok := tb.srv.GetVM(7100)
	if !ok || ct.Type != "lxc" || ct.Status != "running" {
		t.Fatalf("container = %+v", ct)
	}
	for k, want := range map[string]string{
		"hostname": "garm", "rootfs": "local-lvm:vm-7100-disk-0,size=8G", "net0": "name=eth0,bridge=vmbr0,ip=dhcp",
		"memory": "1024", "cores": "2", "unprivileged": "1", "onboot": "1", "tags": ServerTag, "features": "nesting=1",
	} {
		if ct.Config[k] != want {
			t.Errorf("container %s = %q, want %q", k, ct.Config[k], want)
		}
	}
	if _, ok := tb.srv.Volume("local:vztmpl/debian-13-standard_13.1-2_amd64.tar.zst"); !ok {
		t.Error("the Debian 13 container template was not downloaded")
	}
	if ids := tb.srv.VMIDs(); !slices.Equal(ids, []int{1003, 7099, 7100, 8000}) {
		t.Fatalf("VMIDs = %v", ids)
	}

	// The files of the container.
	for path, want := range map[string]string{
		ctBinDir + "/garm": "0755 root:root", ctGARMCLI: "0755 root:root", ctProvider: "0755 root:root",
		ctProviderConfig: "0640 root:garm", ctTokenSecret: "0640 root:garm", ctCACert: "0644 root:garm",
		ctGARMConfig: "0640 root:garm", ctAdminPassword: "0600 root:root", ctUnit: "0644 root:root",
	} {
		if got := tb.pct.perms["7100:"+path]; got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
	if got := tb.ctFile(7100, ctBinDir+"/garm"); got != "fake garm program" {
		t.Errorf("garm = %q", got)
	}
	if got := tb.ctFile(7100, ctProvider); got != "fake provider program" {
		t.Errorf("provider = %q", got)
	}
	garmCfg := tb.ctFile(7100, ctGARMConfig)
	for _, want := range []string{
		`config_file = "/etc/garm/garm-provider-proxmox.toml"`, `provider_executable = "/usr/local/bin/garm-provider-proxmox"`,
		`interface_version = "v0.1.1"`, `db_file = "/var/lib/garm/garm.db"`, "port = 9997",
	} {
		if !strings.Contains(garmCfg, want) {
			t.Errorf("GARM config lacks %s:\n%s", want, garmCfg)
		}
	}
	passphrase := regexp.MustCompile(`passphrase = "([A-Za-z0-9]{32})"`).FindStringSubmatch(garmCfg)
	if passphrase == nil {
		t.Fatalf("GARM config has no 32-character passphrase:\n%s", garmCfg)
	}
	// The provider configuration points to the container paths and works.
	provCfg := tb.ctFile(7100, ctProviderConfig)
	tokenSecret := strings.TrimSpace(tb.ctFile(7100, ctTokenSecret))
	if tokenSecret != tb.srv.TokenSecretOf("garm@pve!provider") {
		t.Fatal("the container holds the wrong API token secret")
	}
	cfg, err := config.ParseIn([]byte(provCfg), filepath.Join(tb.pct.root, "7100"))
	if err != nil {
		t.Fatalf("provider config: %v\n%s", err, provCfg)
	}
	if cfg.Proxmox.TokenSecretFile != ctTokenSecret || cfg.Proxmox.CACertFile != ctCACert || cfg.VM.Template != "garm-debian-13" {
		t.Fatalf("provider config = %+v", cfg)
	}

	// GARM.
	adminPassword := strings.TrimSpace(tb.ctFile(7100, ctAdminPassword))
	if !tb.garm.Initialized() || tb.garm.AdminPassword(DefaultAdmin) != adminPassword || len(adminPassword) != 24 {
		t.Fatal("the GARM admin user does not use the password of the container")
	}
	c := tb.garm.Controller()
	base := "http://" + ctAddress + ":9997"
	if c.MetadataURL != base+"/api/v1/metadata" || c.CallbackURL != base+"/api/v1/callbacks" ||
		c.AgentURL != base+"/agent" || c.WebhookURL != "https://garm.example.com/webhooks" {
		t.Fatalf("controller = %+v", c)
	}
	creds := tb.garm.Credentials()
	if len(creds) != 1 || creds[0].Name != CredentialsName || creds[0].AuthType != "pat" || creds[0].Token != githubToken {
		t.Fatalf("credentials = %+v", creds)
	}
	ents := tb.garm.Entities()
	webhookSecret := strings.TrimSpace(tb.ctFile(7100, ctWebhookSecrets+"/repo-octo_hello"))
	if len(ents) != 1 || ents[0].Kind != "repo" || ents[0].Owner != "octo" || ents[0].Name != "hello" ||
		ents[0].Credentials != CredentialsName || ents[0].WebhookSecret != webhookSecret || len(webhookSecret) != 64 {
		t.Fatalf("entities = %+v", ents)
	}
	pools := tb.garm.Pools()
	if len(pools) != 1 {
		t.Fatalf("pools = %+v", pools)
	}
	p := pools[0]
	if p.EntityID != ents[0].ID || p.ProviderName != "proxmox" || p.Image != "garm-debian-13" || p.Flavor != "small" ||
		p.OSType != "linux" || p.OSArch != "amd64" || p.MaxRunners != 4 || !slices.Equal(p.Tags, []string{"proxmox"}) || !p.Enabled {
		t.Fatalf("pool = %+v", p)
	}
	if _, err := os.Stat(tb.pct.path(7100, "/root/.local/share/garm-cli/config.toml")); err != nil {
		t.Error("no garm-cli profile for root")
	}
	if tb.pct.restarts != 1 || tb.pct.starts != 0 {
		t.Errorf("GARM restarts = %d, starts = %d", tb.pct.restarts, tb.pct.starts)
	}
	for _, prog := range []string{"garm-cli", "garm-provider-proxmox"} {
		link := "ln -sfn /usr/local/bin/" + prog + " /usr/bin/" + prog
		if !slices.ContainsFunc(tb.pct.calls, func(c string) bool { return strings.Contains(c, link) }) {
			t.Errorf("no %s link in /usr/bin, for pct exec", prog)
		}
	}

	// The summary tells what to do in GitHub.
	out := tb.stdout.String()
	for _, want := range []string{
		"https://garm.example.com/webhooks/" + c.ID, webhookSecret, "runs-on: proxmox",
		"http://" + ctAddress + ":9997", "Workflow jobs", "pct exec 7100 -- cat /etc/garm/admin-password",
		"pct exec 7100 -- garm-cli runner list",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the summary lacks %q:\n%s", want, out)
		}
	}
	tb.noLeak(githubToken, tokenSecret, adminPassword, passphrase[1], rootSecret)
	if entries, _ := os.ReadDir(tb.tmp); len(entries) != 0 {
		t.Errorf("install left files behind: %v", entries)
	}

	// A second run, without the GitHub token, changes nothing.
	tb.env = map[string]string{}
	tb.stdout.b.Reset()
	pveBefore := len(tb.srv.Requests())
	garmBefore := len(tb.garm.Requests())
	if err := tb.run(o); err != nil {
		t.Fatalf("second install: %v\n%s", err, tb.stderr.String())
	}
	if ids := tb.srv.VMIDs(); !slices.Equal(ids, []int{1003, 7099, 7100, 8000}) {
		t.Fatalf("VMIDs after the second run = %v", ids)
	}
	for _, r := range tb.srv.Requests()[pveBefore:] {
		if strings.HasPrefix(r, "POST") && !strings.HasPrefix(r, "POST /access/ticket") {
			t.Errorf("the second run changed Proxmox: %s", r)
		}
	}
	for _, r := range tb.garm.Requests()[garmBefore:] {
		if strings.HasPrefix(r, "POST") && r != "POST /api/v1/auth/login" {
			t.Errorf("the second run changed GARM: %s", r)
		}
	}
	if got := tb.ctFile(7100, ctProviderConfig); got != provCfg {
		t.Errorf("the second run changed the provider config:\n%s\n---\n%s", provCfg, got)
	}
	if tb.ctFile(7100, ctGARMConfig) != garmCfg || strings.TrimSpace(tb.ctFile(7100, ctAdminPassword)) != adminPassword {
		t.Error("the second run replaced the GARM config or the admin password")
	}
	if tb.pct.restarts != 1 || tb.pct.starts != 1 {
		t.Errorf("after the second run, GARM restarts = %d, starts = %d", tb.pct.restarts, tb.pct.starts)
	}
	if !strings.Contains(tb.stdout.String(), webhookSecret) {
		t.Error("the second summary lacks the webhook secret")
	}
	if len(tb.garm.Entities()) != 1 || len(tb.garm.Pools()) != 1 || len(tb.garm.Credentials()) != 1 {
		t.Fatal("the second run added GARM objects")
	}
}

func TestInstallStoppedContainerAndNewOrg(t *testing.T) {
	tb := newTestbed(t)
	tb.env[EnvGitHubToken] = githubToken
	if err := tb.run(tb.options()); err != nil {
		t.Fatalf("install: %v\n%s", err, tb.stderr.String())
	}
	// The node rebooted: the container is stopped, and runs an older
	// provider. A second run serves an organization too.
	tb.srv.SetVM(7100, func(vm *pvefake.VM) { vm.Status = "stopped" })
	tb.pct.garmActive = false
	if err := os.WriteFile(tb.pct.path(7100, ctProvider), []byte("older provider program"), 0o755); err != nil {
		t.Fatal(err)
	}
	tb.env = map[string]string{}
	o := tb.options(func(o *Options) { o.Repo, o.Org, o.RunnerLabels = "", "octo-org", "proxmox,big" })

	// The token of the repository owner does not work for the
	// organization: without another token, install stops before any change.
	garmBefore := len(tb.garm.Requests())
	err := tb.run(o)
	if err == nil || !strings.Contains(err.Error(), "octo-org needs GitHub credentials of its own") {
		t.Fatalf("second install without a token: %v", err)
	}
	tb.env[EnvGitHubToken] = githubToken
	err = tb.run(o)
	if err == nil || !strings.Contains(err.Error(), "cannot manage the self-hosted runners of the organization octo-org (HTTP 403)") ||
		!strings.Contains(err.Error(), "Self-hosted runners: Read and write") {
		t.Fatalf("second install with the token of octo: %v", err)
	}
	for _, r := range tb.garm.Requests()[garmBefore:] {
		if !strings.HasPrefix(r, "GET ") && !strings.HasPrefix(r, "POST /api/v1/auth/login") {
			t.Fatalf("a failed run changed GARM: %s", r)
		}
	}
	if _, err := os.Stat(tb.pct.path(7100, ctStatusProgram)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s is left in the container: %v", ctStatusProgram, err)
	}

	// A token that can only read the runners of the organization.
	const readOnlyToken = "test-read-only-token-not-a-real-one"
	tb.ghTokens[readOnlyToken] = []string{"octo-org:read"}
	tb.env[EnvGitHubToken] = readOnlyToken
	err = tb.run(o)
	if err == nil || !strings.Contains(err.Error(), "the token can see the self-hosted runners of the organization octo-org, but not add one (HTTP 403)") ||
		!strings.Contains(err.Error(), "Read and write (not Read-only)") {
		t.Fatalf("second install with a read-only token: %v", err)
	}
	if len(tb.garm.Credentials()) != 1 {
		t.Fatal("a refused token was saved")
	}

	const orgToken = "test-org-token-not-a-real-one"
	tb.ghTokens[orgToken] = []string{"octo-org"}
	tb.env[EnvGitHubToken] = orgToken
	if err := tb.run(o); err != nil {
		t.Fatalf("second install: %v\n%s", err, tb.stderr.String())
	}
	if ct, _ := tb.srv.GetVM(7100); ct.Status != "running" {
		t.Fatal("the container was not started")
	}
	if got := tb.ctFile(7100, ctProvider); got != "fake provider program" {
		t.Fatalf("provider = %q", got)
	}
	creds := tb.garm.Credentials()
	if len(creds) != 2 || creds[1].Name != "github-octo-org" || creds[1].Token != orgToken || creds[0].Token != githubToken {
		t.Fatalf("credentials = %+v", creds)
	}
	ents := tb.garm.Entities()
	if len(ents) != 2 || ents[1].Kind != "org" || ents[1].Name != "octo-org" || ents[1].Credentials != "github-octo-org" || ents[0].Credentials != CredentialsName {
		t.Fatalf("entities = %+v", ents)
	}
	tb.noLeak(githubToken, orgToken, readOnlyToken, ghRegistrationToken)
	pools := tb.garm.Pools()
	if len(pools) != 2 || !slices.Equal(pools[1].Tags, []string{"proxmox", "big"}) || pools[1].EntityID != ents[1].ID {
		t.Fatalf("pools = %+v", pools)
	}
	// Each entity keeps its own webhook secret.
	secret := strings.TrimSpace(tb.ctFile(7100, ctWebhookSecrets+"/org-octo-org"))
	if secret != ents[1].WebhookSecret || strings.TrimSpace(tb.ctFile(7100, ctWebhookSecrets+"/repo-octo_hello")) != ents[0].WebhookSecret || !strings.Contains(tb.stdout.String(), "runs-on: [proxmox, big]") ||
		!strings.Contains(tb.stdout.String(), "the organization octo-org") {
		t.Fatalf("summary:\n%s", tb.stdout.String())
	}

	// Back to the repository: its own secret is shown, and its pool is
	// kept as it is.
	tb.stdout.b.Reset()
	tb.stderr.b.Reset()
	if err := tb.run(tb.options(func(o *Options) { o.RunnerLabels = "ignored" })); err != nil {
		t.Fatalf("third install: %v\n%s", err, tb.stderr.String())
	}
	if errOut := tb.stderr.String(); !strings.Contains(errOut, "Runner pool:      the existing one, unchanged") || strings.Contains(errOut, "ignored") {
		t.Fatalf("plan:\n%s", errOut)
	}
	if out := tb.stdout.String(); !strings.Contains(out, ents[0].WebhookSecret) || strings.Contains(out, ents[1].WebhookSecret) {
		t.Fatalf("the summary shows the wrong webhook secret:\n%s", out)
	}
	if len(tb.garm.Entities()) != 2 || len(tb.garm.Pools()) != 2 || len(tb.garm.Credentials()) != 2 {
		t.Fatal("the third run added GARM objects")
	}
}

// An organization added in the GARM web interface, with the credentials of
// another owner and a webhook secret that install does not know, gets its
// own credentials, a new secret and a pool.
func TestInstallOrgAddedInWebUI(t *testing.T) {
	tb := newTestbed(t)
	tb.env[EnvGitHubToken] = githubToken
	if err := tb.run(tb.options()); err != nil {
		t.Fatalf("install: %v\n%s", err, tb.stderr.String())
	}
	ui := tb.garm.AddEntity(garmfake.Entity{Kind: "org", Name: "octo-org", Credentials: CredentialsName, WebhookSecret: "secret-typed-in-the-ui"})

	const orgToken = "test-org-token-not-a-real-one"
	tb.ghTokens[orgToken] = []string{"octo-org"}
	tb.env[EnvGitHubToken] = orgToken
	tb.stdout.b.Reset()
	o := tb.options(func(o *Options) { o.Repo, o.Org = "", "octo-org" })
	if err := tb.run(o); err != nil {
		t.Fatalf("second install: %v\n%s", err, tb.stderr.String())
	}
	ents := tb.garm.Entities()
	if len(ents) != 2 || ents[1].ID != ui.ID || ents[1].Credentials != "github-octo-org" {
		t.Fatalf("entities = %+v", ents)
	}
	secret := strings.TrimSpace(tb.ctFile(7100, ctWebhookSecrets+"/org-octo-org"))
	if secret == ui.WebhookSecret || secret != ents[1].WebhookSecret {
		t.Fatalf("webhook secret %q, GARM has %q", secret, ents[1].WebhookSecret)
	}
	pools := tb.garm.Pools()
	if len(pools) != 2 || pools[1].EntityID != ui.ID {
		t.Fatalf("pools = %+v", pools)
	}
	out, errOut := tb.stdout.String(), tb.stderr.String()
	if !strings.Contains(out, "Settings > Webhooks > Add webhook (or edit the existing one: the secret changed)") || !strings.Contains(out, secret) {
		t.Fatalf("summary:\n%s", out)
	}
	for _, want := range []string{"GitHub credentials github-octo-org added", "octo-org now uses the GitHub credentials github-octo-org",
		"octo-org has a new webhook secret", "the token can manage the runners of octo-org"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("the output lacks %q", want)
		}
	}

	// A new run changes nothing and shows the same secret.
	tb.stdout.b.Reset()
	garmBefore := len(tb.garm.Requests())
	tb.env = map[string]string{}
	if err := tb.run(o); err != nil {
		t.Fatalf("third install: %v\n%s", err, tb.stderr.String())
	}
	for _, r := range tb.garm.Requests()[garmBefore:] {
		if !strings.HasPrefix(r, "GET ") && r != "POST /api/v1/auth/login" && r != "PUT /api/v1/controller" {
			t.Errorf("the third run changed GARM: %s", r)
		}
	}
	if out := tb.stdout.String(); !strings.Contains(out, secret) || strings.Contains(out, "the secret changed") {
		t.Fatalf("summary:\n%s", out)
	}
}

// --github-credentials reuses credentials, for example a classic token
// that works for several owners.
func TestInstallReuseCredentials(t *testing.T) {
	tb := newTestbed(t)
	tb.ghTokens[githubToken] = []string{"octo/hello", "octo-org"}
	tb.env[EnvGitHubToken] = githubToken
	if err := tb.run(tb.options()); err != nil {
		t.Fatalf("install: %v\n%s", err, tb.stderr.String())
	}
	tb.env = map[string]string{}
	o := tb.options(func(o *Options) { o.Repo, o.Org, o.GitHubCredentials = "", "octo-org", "nope" })
	if err := tb.run(o); err == nil || !strings.Contains(err.Error(), `GARM has no credentials named "nope" (it has: github)`) {
		t.Fatalf("unknown credentials: %v", err)
	}
	o.GitHubCredentials = CredentialsName
	if err := tb.run(o); err != nil {
		t.Fatalf("second install: %v\n%s", err, tb.stderr.String())
	}
	if ents := tb.garm.Entities(); len(ents) != 2 || ents[1].Credentials != CredentialsName || len(tb.garm.Credentials()) != 1 {
		t.Fatalf("entities = %+v, credentials = %+v", ents, tb.garm.Credentials())
	}

	// Interactive: the existing credentials are offered.
	tb2 := newTestbed(t)
	tb2.env[EnvGitHubToken] = githubToken
	if err := tb2.run(tb2.options()); err != nil {
		t.Fatalf("install: %v\n%s", err, tb2.stderr.String())
	}
	tb2.env = map[string]string{}
	env := tb2.runEnv()
	env.Interactive = true
	// Every default, except the credentials (a wrong answer first), the
	// labels and the maximum number of runners; then proceed.
	answers := []string{"", "", "", "", "", "", "", "", "", "", "maybe", "github", "proxmox", "2", "y"}
	env.Stdin = strings.NewReader(strings.Join(answers, "\n") + "\n")
	env.ReadPassword = func() (string, error) { return "", errors.New("a token was asked") }
	o = tb2.options(func(o *Options) { o.Repo, o.Org, o.Yes = "", "octo-org", false })
	if err := Run(context.Background(), o, env); err != nil {
		t.Fatalf("interactive install: %v\n%s", err, tb2.stderr.String())
	}
	if ents := tb2.garm.Entities(); len(ents) != 2 || ents[1].Credentials != CredentialsName {
		t.Fatalf("entities = %+v", ents)
	}
	if !strings.Contains(tb2.stderr.String(), "GitHub credentials for octo-org: new, or existing ones (github)") {
		t.Fatalf("questions:\n%s", tb2.stderr.String())
	}
}

func TestInstallInteractive(t *testing.T) {
	tb := newTestbed(t)
	o := tb.options(func(o *Options) {
		o.Yes, o.PublicURL, o.Repo, o.Init.VMIDRange, o.Init.DiskStorage = false, "", "", "", ""
	})
	answers := []string{
		// init: nodes, VMID range, image, Docker, disk storage, bridge,
		// VLAN, provider API URL.
		"", "", "", "", "VM-Thin", "", "", "",
		// The container: VMID, storage, bridge, VLAN, address, gateway.
		"7150", "", "", "", "192.168.0.60/24", "192.168.0.1",
		// GitHub: public URL (a wrong one first), repository (an empty
		// answer first), access (twice: the first token is refused),
		// labels, maximum runners.
		"garm.example.com", "https://garm.example.com/", "", "octo/hello", "", "", "proxmox,fast", "2",
		// Proceed?
		"y",
	}
	env := tb.runEnv()
	env.Interactive = true
	env.Stdin = strings.NewReader(strings.Join(answers, "\n") + "\n")
	asked := 0
	env.ReadPassword = func() (string, error) {
		asked++
		if asked == 1 {
			return "a-mistyped-token", nil
		}
		return githubToken, nil
	}
	if err := Run(context.Background(), o, env); err != nil {
		t.Fatalf("install: %v\n%s", err, tb.stderr.String())
	}
	if asked != 2 {
		t.Fatalf("the token was asked %d times", asked)
	}
	if creds := tb.garm.Credentials(); len(creds) != 1 || creds[0].Token != githubToken {
		t.Fatalf("credentials = %+v", creds)
	}
	ct, ok := tb.srv.GetVM(7150)
	if !ok || ct.Config["net0"] != "name=eth0,bridge=vmbr0,ip=192.168.0.60/24,gw=192.168.0.1" {
		t.Fatalf("container = %+v", ct)
	}
	if c := tb.garm.Controller(); c.WebhookURL != "https://garm.example.com/webhooks" {
		t.Fatalf("controller = %+v", c)
	}
	pools := tb.garm.Pools()
	if len(pools) != 1 || pools[0].MaxRunners != 2 || !slices.Equal(pools[0].Tags, []string{"proxmox", "fast"}) {
		t.Fatalf("pools = %+v", pools)
	}
	errOut := tb.stderr.String()
	for _, want := range []string{"is not an http(s) URL", "enter owner/name for a repository", "GitHub refused the token (HTTP 401)",
		"the token can manage the runners of octo/hello", "Plan for GARM", "Proceed?"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("the questions lack %q:\n%s", want, errOut)
		}
	}
	tb.noLeak(githubToken)
}

func TestInstallStaticAddressAndCustomContainer(t *testing.T) {
	tb := newTestbed(t)
	tb.env[EnvGitHubToken] = githubToken
	o := tb.options(func(o *Options) {
		o.CTVMID, o.CTHostname, o.CTIP, o.CTGateway, o.CTVLAN = 7200, "runners-manager", "192.168.0.50/24", "192.168.0.1", 30
		o.CTMemoryMB, o.CTCores, o.CTDiskGB = 2048, 4, 16
	})
	if err := tb.run(o); err != nil {
		t.Fatalf("install: %v\n%s", err, tb.stderr.String())
	}
	ct, ok := tb.srv.GetVM(7200)
	if !ok {
		t.Fatal("no container 7200")
	}
	for k, want := range map[string]string{
		"hostname": "runners-manager", "net0": "name=eth0,bridge=vmbr0,tag=30,ip=192.168.0.50/24,gw=192.168.0.1",
		"memory": "2048", "cores": "4", "rootfs": "local-lvm:vm-7200-disk-0,size=16G",
	} {
		if ct.Config[k] != want {
			t.Errorf("container %s = %q, want %q", k, ct.Config[k], want)
		}
	}
}

func TestInstallErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Options)
		prep func(*testbed)
		want string
	}{
		{"no public URL", func(o *Options) { o.PublicURL = "" }, nil, "--public-url is required"},
		{"no repository", func(o *Options) { o.Repo = "" }, nil, "--repo or --org is required"},
		{"no token", nil, func(tb *testbed) { delete(tb.env, EnvGitHubToken) }, "no terminal"},
		{"VMID of a VM", func(o *Options) { o.CTVMID = 8000 }, nil, "VMID 8000 is already used"},
		{"VMID in the runner range", func(o *Options) { o.CTVMID = 7050 }, nil, "runner range"},
		{"bad storage", func(o *Options) { o.CTStorage = "VM-Thin" }, nil, "cannot hold container disks"},
		{"bad bridge", func(o *Options) { o.CTBridge = "vmbr9" }, nil, "no such bridge"},
		{"not root", nil, func(tb *testbed) {}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tb := newTestbed(t)
			tb.env[EnvGitHubToken] = githubToken
			o := tb.options()
			if tc.edit != nil {
				tc.edit(&o)
			}
			if tc.prep != nil {
				tc.prep(tb)
			}
			env := tb.runEnv()
			if tc.name == "not root" {
				env.IsRoot = func() bool { return false }
				tc.want = "must run as root"
			}
			err := Run(context.Background(), o, env)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q\n%s", err, tc.want, tb.stderr.String())
			}
			if _, ok := tb.srv.GetVM(7100); ok {
				t.Error("a container was created")
			}
			if tb.garm.Initialized() {
				t.Error("GARM was set up")
			}
			for _, r := range tb.srv.Requests() {
				if strings.HasPrefix(r, "POST") && !strings.HasPrefix(r, "POST /access/ticket") {
					t.Errorf("a refused install changed Proxmox: %s", r)
				}
			}
		})
	}
}

func TestConfigureGitHubApp(t *testing.T) {
	ReadyTimeout = 5 * time.Second
	g := garmfake.New()
	defer g.Close()
	g.SetUnavailable(2) // GARM is still starting
	dir := t.TempDir()
	pw := filepath.Join(dir, "admin-password")
	if err := os.WriteFile(pw, []byte("s3cretpassword\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	key := "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n"
	req := SetupRequest{
		GARMURL:     g.URL,
		Admin:       Admin{Username: "admin", Email: "admin@garm.local", PasswordFile: pw},
		Credentials: &Credentials{Name: "github", AuthType: "app", AppID: 12, InstallationID: 34, PrivateKey: key},
		Entity:      &EntityRequest{Kind: "org", Name: "octo-org", Credentials: "github", WebhookSecretFile: filepath.Join(dir, "webhook-secret")},
	}
	res, err := Configure(context.Background(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	creds := g.Credentials()
	if len(creds) != 1 || creds[0].AuthType != "app" || creds[0].AppID != 12 || creds[0].InstallationID != 34 || string(creds[0].PrivateKey) != key {
		t.Fatalf("credentials = %+v", creds)
	}
	if !res.AdminCreated || !res.CredsCreated || !res.EntityCreated || res.PoolID != "" || len(res.Organizations) != 1 {
		t.Fatalf("result = %+v", res)
	}

	// A wrong password is reported clearly.
	if err := os.WriteFile(pw, []byte("wrongpassword\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Configure(context.Background(), req, nil)
	if err == nil || !strings.Contains(err.Error(), "cannot log in to GARM as admin") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseFlags(t *testing.T) {
	o, err := ParseFlags([]string{"--vmid-range", "16000-16999", "--repo", "octo/hello", "--ct-vlan", "0", "--public-url", "https://garm.example.com",
		"--github-credentials", "github", "-y"}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if o.Init.VMIDRange != "16000-16999" || o.Repo != "octo/hello" || o.CTVLAN != 0 || !o.Yes || o.MaxRunners != 4 || o.RunnerLabels != "proxmox" || o.GitHubCredentials != "github" {
		t.Fatalf("options = %+v", o)
	}
	if o, _ := ParseFlags(nil, &bytes.Buffer{}); o.CTVLAN != -1 {
		t.Fatalf("default --ct-vlan = %d", o.CTVLAN)
	}
	for _, args := range [][]string{
		{"--repo", "octo"},
		{"--org", "octo/hello"},
		{"--repo", "a/b", "--org", "c"},
		{"--public-url", "garm.example.com"},
		{"--runner-labels", "self-hosted"},
		{"--ct-ip", "192.168.0.50"},
		{"--ct-vlan", "5000"},
		{"--github-auth", "oauth"},
		{"--github-credentials", "github", "--github-token-file", "/root/token"},
		{"--max-runners", "0"},
		{"extra"},
	} {
		if _, err := ParseFlags(args, &bytes.Buffer{}); err == nil {
			t.Errorf("ParseFlags(%v) accepted", args)
		}
	}
}

func TestChooseTemplate(t *testing.T) {
	apps := []pve.Appliance{
		{Template: "debian-12-standard_12.12-1_amd64.tar.zst", Package: "debian-12-standard", Version: "12.12-1"},
		{Template: "debian-13-standard_13.1-2_amd64.tar.zst", Package: "debian-13-standard", Version: "13.1-2"},
		{Template: "debian-13-standard_13.10-1_amd64.tar.zst", Package: "debian-13-standard", Version: "13.10-1"},
		{Template: "debian-13-standard_13.11-1_arm64.tar.zst", Package: "debian-13-standard", Version: "13.11-1"},
	}
	goarch = "amd64"
	a, err := chooseTemplate(apps)
	if err != nil || a.Version != "13.10-1" {
		t.Fatalf("chooseTemplate = %+v, %v", a, err)
	}
	a, err = chooseTemplate(apps[:1])
	if err != nil || a.Version != "12.12-1" {
		t.Fatalf("chooseTemplate(debian 12 only) = %+v, %v", a, err)
	}
	if _, err := chooseTemplate(nil); err == nil {
		t.Fatal("chooseTemplate(nil) found a template")
	}
}

func TestCheckers(t *testing.T) {
	for s, ok := range map[string]bool{"octo/hello": true, "octo": true, "octo/hello.go": true, "-octo": false, "a/b/c": false, "": false} {
		if (checkTarget(s) == nil) != ok {
			t.Errorf("checkTarget(%q) = %v", s, checkTarget(s))
		}
	}
	for s, ok := range map[string]bool{"proxmox": true, "proxmox, big": true, "Self-Hosted": false, "a b": false, " , ": false} {
		if (checkLabels(s) == nil) != ok {
			t.Errorf("checkLabels(%q) = %v", s, checkLabels(s))
		}
	}
	for s, ok := range map[string]bool{"https://garm.example.com": true, "http://10.0.0.5:9997/": true, "garm.example.com": false, "ftp://x": false} {
		if (checkPublicURL(s) == nil) != ok {
			t.Errorf("checkPublicURL(%q) = %v", s, checkPublicURL(s))
		}
	}
}

func TestCheckGitHubToken(t *testing.T) {
	tb := newTestbed(t)
	tb.ghTokens["read-only"] = []string{"octo/hello:read"}
	i := &installer{}
	i.env.HTTPClient = tb.github.Client()
	repo := EntityRequest{Kind: garm.KindRepo, Owner: "octo", Name: "hello"}
	org := EntityRequest{Kind: garm.KindOrg, Name: "octo-org"}
	var unchecked errUnchecked
	for _, c := range []struct {
		name, token string
		e           EntityRequest
		want        string // "" for no error
	}{
		{"can manage", githubToken, repo, ""},
		{"read-only", "read-only", repo, "the token can see the self-hosted runners of the repository octo/hello, but not add one (HTTP 403)"},
		{"other owner", githubToken, org, "Organization permissions >"},
		{"unknown token", "nope", repo, "GitHub refused the token (HTTP 401)"},
	} {
		err := i.checkGitHubToken(context.Background(), c.token, c.e)
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) || errors.As(err, &unchecked) {
			t.Errorf("%s: %v", c.name, err)
		}
	}

	// GitHub could not answer: the check is skipped, not failed.
	for name, h := range map[string]http.HandlerFunc{
		"rate limit": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.WriteHeader(http.StatusForbidden)
		},
		"server error": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
	} {
		srv := httptest.NewServer(h)
		GitHubAPIURL = srv.URL
		err := i.checkGitHubToken(context.Background(), githubToken, repo)
		srv.Close()
		if !errors.As(err, &unchecked) {
			t.Errorf("%s: %v, want an unchecked error", name, err)
		}
	}
}

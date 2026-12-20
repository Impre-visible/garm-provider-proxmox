// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package install

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Impre-visible/garm-provider-proxmox/internal/garm"
)

// The install command runs "garm-provider-proxmox garm-setup" inside the
// GARM container, where the GARM API is always at 127.0.0.1. It sends a
// SetupRequest as JSON on stdin (so that secrets never show up in a command
// line) and reads a SetupResult as JSON on stdout. Every step checks what
// exists first, so running it again changes nothing that is in place.

// SetupRequest describes the GARM configuration to reach.
type SetupRequest struct {
	GARMURL string `json:"garm_url"`
	Admin   Admin  `json:"admin"`
	// StatusOnly reports what exists and changes nothing.
	StatusOnly bool                `json:"status_only,omitempty"`
	Controller garm.ControllerURLs `json:"controller"`
	// Credentials are added when no credentials with this name exist.
	Credentials *Credentials `json:"credentials,omitempty"`
	// Entity is added when it does not exist yet.
	Entity *EntityRequest `json:"entity,omitempty"`
	// Pool is added to the entity when it has no pool of this provider.
	Pool *garm.NewPool `json:"pool,omitempty"`
	// Profile is the garm-cli profile to create for root.
	Profile *Profile `json:"profile,omitempty"`
}

// Admin is the GARM admin user. Its password is read from PasswordFile.
type Admin struct {
	Username     string `json:"username"`
	Email        string `json:"email"`
	PasswordFile string `json:"password_file"`
}

// Credentials are GitHub credentials: a personal access token (AuthType
// "pat") or a GitHub App (AuthType "app").
type Credentials struct {
	Name           string `json:"name"`
	AuthType       string `json:"auth_type"`
	Token          string `json:"token,omitempty"`
	AppID          int64  `json:"app_id,omitempty"`
	InstallationID int64  `json:"installation_id,omitempty"`
	PrivateKey     string `json:"private_key,omitempty"`
}

// EntityRequest is the repository or organization to serve.
type EntityRequest struct {
	Kind              garm.Kind `json:"kind"`
	Owner             string    `json:"owner,omitempty"` // repositories only
	Name              string    `json:"name"`
	Credentials       string    `json:"credentials"`
	WebhookSecretFile string    `json:"webhook_secret_file"`
}

// String returns owner/name for a repository, the name for an organization.
func (e EntityRequest) String() string {
	if e.Kind == garm.KindRepo {
		return e.Owner + "/" + e.Name
	}
	return e.Name
}

// EntityStatus is a repository or organization that GARM already serves.
type EntityStatus struct {
	Kind        garm.Kind `json:"kind"`
	Owner       string    `json:"owner"` // the repository owner, or the organization
	Name        string    `json:"name"`  // owner/name for a repository
	Credentials string    `json:"credentials"`
	// ProxmoxPool reports whether it has a pool of the Proxmox provider.
	ProxmoxPool bool `json:"proxmox_pool,omitempty"`
}

// Profile is a garm-cli profile.
type Profile struct {
	Name    string `json:"name"`
	Home    string `json:"home"`     // home directory of the user
	GARMCLI string `json:"garm_cli"` // path of garm-cli
}

// SetupResult reports what garm-setup found and did.
type SetupResult struct {
	Initialized   bool                `json:"initialized"`
	Controller    garm.ControllerInfo `json:"controller"`
	Credentials   []string            `json:"credentials,omitempty"`
	Repositories  []string            `json:"repositories,omitempty"`
	Organizations []string            `json:"organizations,omitempty"`
	Entities      []EntityStatus      `json:"entities,omitempty"`
	AdminCreated  bool                `json:"admin_created,omitempty"`
	CredsCreated  bool                `json:"credentials_created,omitempty"`
	EntityID      string              `json:"entity_id,omitempty"`
	EntityCreated bool                `json:"entity_created,omitempty"`
	// CredsChanged: the existing entity now uses the requested credentials.
	CredsChanged bool `json:"credentials_changed,omitempty"`
	// SecretReset: the existing entity had a webhook secret that install
	// did not know, and now has a new one.
	SecretReset    bool     `json:"secret_reset,omitempty"`
	WebhookSecret  string   `json:"webhook_secret,omitempty"`
	PoolID         string   `json:"pool_id,omitempty"`
	PoolTags       []string `json:"pool_tags,omitempty"`
	PoolCreated    bool     `json:"pool_created,omitempty"`
	ProfileCreated bool     `json:"profile_created,omitempty"`
}

// SetupMain runs "garm-provider-proxmox garm-setup" and returns the exit
// code.
func SetupMain(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) int {
	var req SetupRequest
	if err := json.NewDecoder(stdin).Decode(&req); err != nil {
		fmt.Fprintf(stderr, "garm-provider-proxmox garm-setup: reading the request on stdin: %v\n", err)
		return 2
	}
	res, err := Configure(ctx, req, runCLI)
	if err != nil {
		fmt.Fprintf(stderr, "garm-provider-proxmox garm-setup: %v\n", err)
		return 1
	}
	if err := json.NewEncoder(stdout).Encode(res); err != nil {
		fmt.Fprintf(stderr, "garm-provider-proxmox garm-setup: %v\n", err)
		return 1
	}
	return 0
}

// cliRunner runs garm-cli with an environment and arguments.
type cliRunner func(ctx context.Context, env []string, name string, args ...string) error

func runCLI(ctx context.Context, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ReadyTimeout is how long Configure waits for the GARM API.
var ReadyTimeout = 2 * time.Minute

// Configure brings GARM to the state that req describes.
func Configure(ctx context.Context, req SetupRequest, cli cliRunner) (SetupResult, error) {
	var res SetupResult
	c := garm.New(req.GARMURL)
	wctx, cancel := context.WithTimeout(ctx, ReadyTimeout)
	err := c.WaitReady(wctx, time.Second)
	cancel()
	if err != nil {
		return res, err
	}
	password, err := readSecretFile(req.Admin.PasswordFile)
	if err != nil {
		return res, err
	}

	if res.Initialized, err = c.Initialized(ctx); err != nil {
		return res, err
	}
	if !res.Initialized {
		if req.StatusOnly {
			return res, nil
		}
		err := c.FirstRun(ctx, garm.NewUser{
			Username: req.Admin.Username, Email: req.Admin.Email,
			FullName: "GARM administrator", Password: password,
		})
		if err != nil && !errors.Is(err, garm.ErrAlreadyInitialized) {
			return res, fmt.Errorf("creating the GARM admin user: %w", err)
		}
		res.AdminCreated = err == nil
		res.Initialized = true
	}
	if err := c.Login(ctx, req.Admin.Username, password); err != nil {
		if garm.IsStatus(err, http.StatusUnauthorized) {
			return res, fmt.Errorf("cannot log in to GARM as %s with the password in %s", req.Admin.Username, req.Admin.PasswordFile)
		}
		return res, fmt.Errorf("logging in to GARM: %w", err)
	}

	if req.StatusOnly {
		return res, status(ctx, c, &res)
	}

	if res.Controller, err = c.UpdateController(ctx, req.Controller); err != nil {
		return res, fmt.Errorf("setting the GARM URLs: %w", err)
	}

	if cr := req.Credentials; cr != nil {
		creds, err := c.Credentials(ctx)
		if err != nil {
			return res, fmt.Errorf("listing the GitHub credentials: %w", err)
		}
		if !slices.ContainsFunc(creds, func(x garm.Credentials) bool { return x.Name == cr.Name }) {
			nc := garm.NewCredentials{
				Name: cr.Name, Description: "Added by garm-provider-proxmox install",
				Endpoint: "github.com", AuthType: cr.AuthType,
			}
			nc.PAT.OAuth2Token = cr.Token
			nc.App.AppID, nc.App.InstallationID = cr.AppID, cr.InstallationID
			if cr.PrivateKey != "" {
				nc.App.PrivateKeyBytes = []byte(cr.PrivateKey)
			}
			if err := c.CreateCredentials(ctx, nc); err != nil {
				return res, fmt.Errorf("adding the GitHub credentials: %w", err)
			}
			res.CredsCreated = true
		}
	}

	if e := req.Entity; e != nil {
		if err := ensureEntity(ctx, c, *e, req.Pool, &res); err != nil {
			return res, err
		}
	}

	if p := req.Profile; p != nil {
		created, err := ensureProfile(ctx, cli, *p, req, password)
		if err != nil {
			return res, err
		}
		res.ProfileCreated = created
	}
	return res, status(ctx, c, &res)
}

// status fills in the controller, credentials and entities.
func status(ctx context.Context, c *garm.Client, res *SetupResult) error {
	var err error
	if res.Controller, err = c.ControllerInfo(ctx); err != nil {
		return fmt.Errorf("reading the GARM controller: %w", err)
	}
	creds, err := c.Credentials(ctx)
	if err != nil {
		return fmt.Errorf("listing the GitHub credentials: %w", err)
	}
	res.Credentials = nil
	for _, cr := range creds {
		res.Credentials = append(res.Credentials, cr.Name)
	}
	repos, err := c.Repositories(ctx, "", "")
	if err != nil {
		return fmt.Errorf("listing the repositories: %w", err)
	}
	res.Repositories, res.Entities = nil, nil
	for _, r := range repos {
		res.Repositories = append(res.Repositories, r.Owner+"/"+r.Name)
		st, err := entityStatus(ctx, c, garm.KindRepo, r, r.Owner, r.Owner+"/"+r.Name)
		if err != nil {
			return err
		}
		res.Entities = append(res.Entities, st)
	}
	orgs, err := c.Organizations(ctx, "")
	if err != nil {
		return fmt.Errorf("listing the organizations: %w", err)
	}
	res.Organizations = nil
	for _, o := range orgs {
		res.Organizations = append(res.Organizations, o.Name)
		st, err := entityStatus(ctx, c, garm.KindOrg, o, o.Name, o.Name)
		if err != nil {
			return err
		}
		res.Entities = append(res.Entities, st)
	}
	return nil
}

func entityStatus(ctx context.Context, c *garm.Client, kind garm.Kind, e garm.Entity, owner, name string) (EntityStatus, error) {
	st := EntityStatus{Kind: kind, Owner: owner, Name: name, Credentials: e.CredentialsName}
	pools, err := c.Pools(ctx, kind, e.ID)
	if err != nil {
		return st, fmt.Errorf("listing the pools of %s: %w", name, err)
	}
	st.ProxmoxPool = slices.ContainsFunc(pools, func(p garm.Pool) bool { return p.ProviderName == ProviderName })
	return st, nil
}

// ensureEntity adds the repository or organization, with a new webhook
// secret saved in e.WebhookSecretFile, and its pool.
func ensureEntity(ctx context.Context, c *garm.Client, e EntityRequest, pool *garm.NewPool, res *SetupResult) error {
	var (
		found []garm.Entity
		err   error
	)
	if e.Kind == garm.KindOrg {
		found, err = c.Organizations(ctx, e.Name)
	} else {
		found, err = c.Repositories(ctx, e.Owner, e.Name)
	}
	if err != nil {
		return fmt.Errorf("looking for %s in GARM: %w", e, err)
	}
	var ent garm.Entity
	for _, f := range found {
		if strings.EqualFold(f.Name, e.Name) && (e.Kind == garm.KindOrg || strings.EqualFold(f.Owner, e.Owner)) {
			ent = f
		}
	}
	if ent.ID == "" {
		secret, err := randomSecret()
		if err != nil {
			return err
		}
		// Save the secret first: if adding the entity fails, a new run
		// makes a new one.
		if err := writePrivate(e.WebhookSecretFile, secret+"\n"); err != nil {
			return fmt.Errorf("saving the webhook secret: %w", err)
		}
		if e.Kind == garm.KindOrg {
			ent, err = c.CreateOrganization(ctx, e.Name, e.Credentials, secret)
		} else {
			ent, err = c.CreateRepository(ctx, e.Owner, e.Name, e.Credentials, secret)
		}
		if err != nil {
			return fmt.Errorf("adding %s to GARM: %w", e, err)
		}
		res.EntityCreated = true
		res.WebhookSecret = secret
	} else if err := fixEntity(ctx, c, e, ent, res); err != nil {
		return err
	}
	res.EntityID = ent.ID

	if pool == nil {
		return nil
	}
	pools, err := c.Pools(ctx, e.Kind, ent.ID)
	if err != nil {
		return fmt.Errorf("listing the pools of %s: %w", e, err)
	}
	for _, p := range pools {
		if p.ProviderName == pool.ProviderName {
			res.PoolID, res.PoolTags = p.ID, p.TagNames()
			return nil
		}
	}
	p, err := c.CreatePool(ctx, e.Kind, ent.ID, *pool)
	if err != nil {
		return fmt.Errorf("adding a pool to %s: %w", e, err)
	}
	res.PoolID, res.PoolTags, res.PoolCreated = p.ID, p.TagNames(), true
	if len(res.PoolTags) == 0 {
		res.PoolTags = slices.Clone(pool.Tags)
	}
	return nil
}

// fixEntity makes an existing repository or organization use the requested
// credentials, and gives it a new webhook secret when install does not know
// its secret, for example when it was added in the web interface.
func fixEntity(ctx context.Context, c *garm.Client, e EntityRequest, ent garm.Entity, res *SetupResult) error {
	u := garm.EntityUpdate{PoolBalancerType: ent.PoolBalancerType}
	if e.Credentials != "" && ent.CredentialsName != e.Credentials {
		u.CredentialsName = e.Credentials
		res.CredsChanged = true
	}
	secret, err := readSecretFile(e.WebhookSecretFile)
	switch {
	case err == nil:
		res.WebhookSecret = secret
	case errors.Is(err, os.ErrNotExist):
		if secret, err = randomSecret(); err != nil {
			return err
		}
		u.WebhookSecret = secret
	default:
		return err
	}
	if u.CredentialsName == "" && u.WebhookSecret == "" {
		return nil
	}
	if _, err := c.UpdateEntity(ctx, e.Kind, ent.ID, u); err != nil {
		return fmt.Errorf("updating %s in GARM: %w", e, err)
	}
	// Saved once GARM has it: if this fails, a new run makes a new one.
	if u.WebhookSecret != "" {
		if err := writePrivate(e.WebhookSecretFile, u.WebhookSecret+"\n"); err != nil {
			return fmt.Errorf("saving the webhook secret: %w", err)
		}
		res.WebhookSecret, res.SecretReset = u.WebhookSecret, true
	}
	return nil
}

// ensureProfile creates the garm-cli profile of root, so that garm-cli
// works in the container without logging in.
func ensureProfile(ctx context.Context, cli cliRunner, p Profile, req SetupRequest, password string) (bool, error) {
	cfg := filepath.Join(p.Home, ".local", "share", "garm-cli", "config.toml")
	if data, err := os.ReadFile(cfg); err == nil && strings.Contains(string(data), fmt.Sprintf("name = %q", p.Name)) {
		return false, nil
	}
	err := cli(ctx, []string{"HOME=" + p.Home}, p.GARMCLI, "profile", "add",
		"--name", p.Name, "--url", req.GARMURL,
		"--username", req.Admin.Username, "--password-file", req.Admin.PasswordFile)
	if err != nil {
		return false, fmt.Errorf("creating the garm-cli profile: %w", err)
	}
	return true, nil
}

func readSecretFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(data))
	if s == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return s, nil
}

// writePrivate writes a file that only its owner can read.
func writePrivate(path, data string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(data), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// randomSecret returns 32 random bytes as 64 hexadecimal characters.
func randomSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

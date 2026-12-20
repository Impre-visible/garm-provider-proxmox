// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

// Package garm is a small client for the REST API of GARM. It covers what
// the install command needs to set up a new GARM: the first admin user, the
// controller URLs, GitHub credentials, a repository or organization and a
// pool. The request and response fields follow GARM v0.2 (package params of
// github.com/cloudbase/garm).
package garm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client talks to one GARM instance.
type Client struct {
	base  string
	http  *http.Client
	token string
}

// New returns a client for the GARM instance at baseURL, for example
// http://127.0.0.1:9997.
func New(baseURL string) *Client {
	return &Client{
		base: strings.TrimSuffix(baseURL, "/"),
		http: &http.Client{Timeout: 30 * time.Second},
	}
}

// APIError is an error answer of the GARM API.
type APIError struct {
	Status  int
	Message string // GARM's "error" field, for example "Conflict"
	Details string
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	if e.Details != "" {
		return fmt.Sprintf("GARM API: %s (%d): %s", msg, e.Status, e.Details)
	}
	return fmt.Sprintf("GARM API: %s (%d)", msg, e.Status)
}

// IsStatus reports whether err is an API error with the given HTTP status.
func IsStatus(err error, status int) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == status
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("GARM API %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("GARM API %s %s: %w", method, path, err)
	}
	if resp.StatusCode >= 300 {
		apiErr := &APIError{Status: resp.StatusCode}
		var e struct {
			Error   string `json:"error"`
			Details string `json:"details"`
		}
		if json.Unmarshal(data, &e) == nil {
			apiErr.Message, apiErr.Details = e.Error, e.Details
		}
		return apiErr
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("GARM API %s %s: decoding the answer: %w", method, path, err)
	}
	return nil
}

// Ready reports whether the API server answers. It needs no login.
func (c *Client) Ready(ctx context.Context) bool {
	_, err := c.Initialized(ctx)
	return err == nil
}

// Initialized reports whether GARM has its admin user. It needs no login:
// before the first run GARM answers every API call with 409 Conflict, and
// after it, calls without a token get 401 Unauthorized.
func (c *Client) Initialized(ctx context.Context) (bool, error) {
	saved := c.token
	c.token = ""
	err := c.do(ctx, http.MethodGet, "/api/v1/controller-info", nil, nil)
	c.token = saved
	switch {
	case err == nil, IsStatus(err, http.StatusUnauthorized):
		return true, nil
	case IsStatus(err, http.StatusConflict):
		return false, nil
	}
	return false, err
}

// WaitReady waits until the API server answers or ctx ends.
func (c *Client) WaitReady(ctx context.Context, poll time.Duration) error {
	for {
		if c.Ready(ctx) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("GARM does not answer on %s: %w", c.base, ctx.Err())
		case <-time.After(poll):
		}
	}
}

// ErrAlreadyInitialized is returned by FirstRun when GARM already has its
// admin user.
var ErrAlreadyInitialized = errors.New("GARM is already initialized")

// NewUser is the first admin user.
type NewUser struct {
	Username string `json:"username"`
	Email    string `json:"email"`
	FullName string `json:"full_name,omitempty"`
	Password string `json:"password"`
}

// FirstRun creates the admin user of a new GARM.
func (c *Client) FirstRun(ctx context.Context, u NewUser) error {
	err := c.do(ctx, http.MethodPost, "/api/v1/first-run", u, nil)
	if IsStatus(err, http.StatusConflict) {
		return ErrAlreadyInitialized
	}
	return err
}

// Login logs in; later calls use the token it returns.
func (c *Client) Login(ctx context.Context, username, password string) error {
	var res struct {
		Token string `json:"token"`
	}
	body := map[string]string{"username": username, "password": password}
	if err := c.do(ctx, http.MethodPost, "/api/v1/auth/login", body, &res); err != nil {
		return err
	}
	if res.Token == "" {
		return errors.New("GARM API: the login answer holds no token")
	}
	c.token = res.Token
	return nil
}

// ControllerInfo describes the GARM controller.
type ControllerInfo struct {
	ControllerID         string `json:"controller_id"`
	MetadataURL          string `json:"metadata_url"`
	CallbackURL          string `json:"callback_url"`
	WebhookURL           string `json:"webhook_url"`
	ControllerWebhookURL string `json:"controller_webhook_url"`
	AgentURL             string `json:"agent_url"`
	Version              string `json:"version"`
}

// ControllerURLs are the addresses GARM gives to runners and GitHub.
type ControllerURLs struct {
	MetadataURL string `json:"metadata_url,omitempty"`
	CallbackURL string `json:"callback_url,omitempty"`
	WebhookURL  string `json:"webhook_url,omitempty"`
	AgentURL    string `json:"agent_url,omitempty"`
}

// ControllerInfo returns the controller settings.
func (c *Client) ControllerInfo(ctx context.Context) (ControllerInfo, error) {
	var info ControllerInfo
	err := c.do(ctx, http.MethodGet, "/api/v1/controller-info", nil, &info)
	return info, err
}

// UpdateController sets the controller URLs.
func (c *Client) UpdateController(ctx context.Context, u ControllerURLs) (ControllerInfo, error) {
	var info ControllerInfo
	err := c.do(ctx, http.MethodPut, "/api/v1/controller", u, &info)
	return info, err
}

// Credentials are GitHub credentials known to GARM.
type Credentials struct {
	ID       uint   `json:"id"`
	Name     string `json:"name"`
	AuthType string `json:"auth-type"`
}

// NewCredentials are GitHub credentials to add: a personal access token
// (AuthType "pat") or a GitHub App (AuthType "app").
type NewCredentials struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Endpoint    string `json:"endpoint"`
	AuthType    string `json:"auth_type"`
	PAT         struct {
		OAuth2Token string `json:"oauth2_token,omitempty"`
	} `json:"pat,omitzero"`
	App struct {
		AppID           int64  `json:"app_id,omitempty"`
		InstallationID  int64  `json:"installation_id,omitempty"`
		PrivateKeyBytes []byte `json:"private_key_bytes,omitempty"`
	} `json:"app,omitzero"`
}

// Credentials lists the GitHub credentials.
func (c *Client) Credentials(ctx context.Context) ([]Credentials, error) {
	var out []Credentials
	err := c.do(ctx, http.MethodGet, "/api/v1/github/credentials", nil, &out)
	return out, err
}

// CreateCredentials adds GitHub credentials.
func (c *Client) CreateCredentials(ctx context.Context, cr NewCredentials) error {
	return c.do(ctx, http.MethodPost, "/api/v1/github/credentials", cr, nil)
}

// Entity is a repository or an organization known to GARM.
type Entity struct {
	ID               string `json:"id"`
	Owner            string `json:"owner,omitempty"` // repositories only
	Name             string `json:"name"`
	CredentialsName  string `json:"credentials_name,omitempty"`
	PoolBalancerType string `json:"pool_balancing_type,omitempty"`
}

// EntityUpdate changes a repository or an organization. GARM requires the
// pool balancer type; empty fields keep their value.
type EntityUpdate struct {
	CredentialsName  string `json:"credentials_name,omitempty"`
	WebhookSecret    string `json:"webhook_secret,omitempty"`
	PoolBalancerType string `json:"pool_balancer_type"`
}

// UpdateEntity changes a repository or an organization.
func (c *Client) UpdateEntity(ctx context.Context, kind Kind, id string, u EntityUpdate) (Entity, error) {
	if u.PoolBalancerType == "" {
		u.PoolBalancerType = "roundrobin"
	}
	var out Entity
	err := c.do(ctx, http.MethodPut, kind.path()+url.PathEscape(id), u, &out)
	return out, err
}

// Repositories lists the repositories, filtered by owner and name when set.
func (c *Client) Repositories(ctx context.Context, owner, name string) ([]Entity, error) {
	q := url.Values{}
	if owner != "" {
		q.Set("owner", owner)
	}
	if name != "" {
		q.Set("name", name)
	}
	var out []Entity
	err := c.do(ctx, http.MethodGet, "/api/v1/repositories"+query(q), nil, &out)
	return out, err
}

// Organizations lists the organizations, filtered by name when set.
func (c *Client) Organizations(ctx context.Context, name string) ([]Entity, error) {
	q := url.Values{}
	if name != "" {
		q.Set("name", name)
	}
	var out []Entity
	err := c.do(ctx, http.MethodGet, "/api/v1/organizations"+query(q), nil, &out)
	return out, err
}

// CreateRepository adds a repository that uses the named credentials.
func (c *Client) CreateRepository(ctx context.Context, owner, name, credentials, webhookSecret string) (Entity, error) {
	body := map[string]string{
		"owner": owner, "name": name, "credentials_name": credentials,
		"webhook_secret": webhookSecret, "pool_balancer_type": "roundrobin",
	}
	var out Entity
	err := c.do(ctx, http.MethodPost, "/api/v1/repositories", body, &out)
	return out, err
}

// CreateOrganization adds an organization that uses the named credentials.
func (c *Client) CreateOrganization(ctx context.Context, name, credentials, webhookSecret string) (Entity, error) {
	body := map[string]string{
		"name": name, "credentials_name": credentials,
		"webhook_secret": webhookSecret, "pool_balancer_type": "roundrobin",
	}
	var out Entity
	err := c.do(ctx, http.MethodPost, "/api/v1/organizations", body, &out)
	return out, err
}

// Kind is the kind of an entity: KindRepo or KindOrg.
type Kind string

// Entity kinds.
const (
	KindRepo Kind = "repo"
	KindOrg  Kind = "org"
)

func (k Kind) path() string {
	if k == KindOrg {
		return "/api/v1/organizations/"
	}
	return "/api/v1/repositories/"
}

// Pool is a runner pool.
type Pool struct {
	ID           string `json:"id"`
	ProviderName string `json:"provider_name"`
	Image        string `json:"image"`
	Flavor       string `json:"flavor"`
	MaxRunners   uint   `json:"max_runners"`
	Tags         []struct {
		Name string `json:"name"`
	} `json:"tags"`
}

// TagNames returns the names of the pool tags.
func (p Pool) TagNames() []string {
	out := make([]string, 0, len(p.Tags))
	for _, t := range p.Tags {
		out = append(out, t.Name)
	}
	return out
}

// NewPool is a pool to create.
type NewPool struct {
	ProviderName   string   `json:"provider_name"`
	MaxRunners     uint     `json:"max_runners"`
	MinIdleRunners uint     `json:"min_idle_runners"`
	Image          string   `json:"image"`
	Flavor         string   `json:"flavor"`
	OSType         string   `json:"os_type"`
	OSArch         string   `json:"os_arch"`
	Tags           []string `json:"tags"`
	Enabled        bool     `json:"enabled"`
	// RunnerBootstrapTimeout is in minutes.
	RunnerBootstrapTimeout uint `json:"runner_bootstrap_timeout,omitempty"`
}

// Pools lists the pools of an entity.
func (c *Client) Pools(ctx context.Context, kind Kind, entityID string) ([]Pool, error) {
	var out []Pool
	err := c.do(ctx, http.MethodGet, kind.path()+url.PathEscape(entityID)+"/pools", nil, &out)
	return out, err
}

// CreatePool adds a pool to an entity.
func (c *Client) CreatePool(ctx context.Context, kind Kind, entityID string, p NewPool) (Pool, error) {
	var out Pool
	err := c.do(ctx, http.MethodPost, kind.path()+url.PathEscape(entityID)+"/pools", p, &out)
	return out, err
}

func query(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	return "?" + q.Encode()
}

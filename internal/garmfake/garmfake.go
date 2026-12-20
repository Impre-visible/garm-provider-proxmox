// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

// Package garmfake is a fake GARM REST API for tests. It keeps its state in
// memory and follows the behavior of GARM v0.2: every API call answers 409
// until the first run, then calls without a valid token answer 401.
package garmfake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Credentials are GitHub credentials stored by the fake.
type Credentials struct {
	ID             uint
	Name           string
	AuthType       string
	Token          string
	AppID          int64
	InstallationID int64
	PrivateKey     []byte
}

// Entity is a repository or organization stored by the fake.
type Entity struct {
	ID            string
	Kind          string // "repo" or "org"
	Owner         string
	Name          string
	Credentials   string
	WebhookSecret string
}

// Pool is a pool stored by the fake.
type Pool struct {
	ID             string
	EntityID       string
	ProviderName   string
	Image          string
	Flavor         string
	OSType         string
	OSArch         string
	MaxRunners     uint
	MinIdleRunners uint
	Tags           []string
	Enabled        bool
}

// Controller holds the controller settings.
type Controller struct {
	ID          string
	MetadataURL string
	CallbackURL string
	WebhookURL  string
	AgentURL    string
}

// Server is a fake GARM.
type Server struct {
	*httptest.Server

	mu          sync.Mutex
	admin       map[string]string // username -> password
	email       string
	token       string
	controller  Controller
	creds       []Credentials
	entities    []Entity
	pools       []Pool
	nextID      int
	requests    []string
	unavailable int
}

// New starts a fake GARM.
func New() *Server {
	s := &Server{controller: Controller{ID: "11111111-2222-3333-4444-555555555555"}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// SetUnavailable makes the next n requests fail with 503, like a GARM that
// is still starting.
func (s *Server) SetUnavailable(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unavailable = n
}

// Initialized reports whether the admin user exists.
func (s *Server) Initialized() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.admin != nil
}

// AdminPassword returns the password of the admin user.
func (s *Server) AdminPassword(user string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.admin[user]
}

// Controller returns the controller settings.
func (s *Server) Controller() Controller {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.controller
}

// Credentials returns the stored credentials.
func (s *Server) Credentials() []Credentials {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Credentials(nil), s.creds...)
}

// Entities returns the stored repositories and organizations.
func (s *Server) Entities() []Entity {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Entity(nil), s.entities...)
}

// Pools returns the stored pools.
func (s *Server) Pools() []Pool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Pool(nil), s.pools...)
}

// Requests returns "METHOD path" for every request served.
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, details string) {
	writeJSON(w, status, map[string]string{"error": http.StatusText(status), "details": details})
}

var (
	rePools  = regexp.MustCompile(`^/api/v1/(repositories|organizations)/([^/]+)/pools$`)
	reEntity = regexp.MustCompile(`^/api/v1/(repositories|organizations)/([^/]+)$`)
)

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r.Method+" "+r.URL.Path)
	if s.unavailable > 0 {
		s.unavailable--
		writeErr(w, http.StatusServiceUnavailable, "starting")
		return
	}
	path := r.URL.Path
	if path == "/api/v1/first-run" && r.Method == http.MethodPost {
		s.firstRun(w, r)
		return
	}
	if s.admin == nil {
		writeErr(w, http.StatusConflict, "init required")
		return
	}
	if path == "/api/v1/auth/login" && r.Method == http.MethodPost {
		var body struct{ Username, Password string }
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			writeErr(w, http.StatusBadRequest, "invalid body")
			return
		}
		if pw, ok := s.admin[body.Username]; !ok || pw != body.Password {
			writeErr(w, http.StatusUnauthorized, "invalid username or password")
			return
		}
		s.token = fmt.Sprintf("token-%d", s.id())
		writeJSON(w, http.StatusOK, map[string]string{"token": s.token})
		return
	}
	if s.token == "" || r.Header.Get("Authorization") != "Bearer "+s.token {
		writeErr(w, http.StatusUnauthorized, "authorization required")
		return
	}

	switch {
	case path == "/api/v1/controller-info" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, s.controllerInfo())
	case path == "/api/v1/controller" && r.Method == http.MethodPut:
		var body struct {
			MetadataURL *string `json:"metadata_url"`
			CallbackURL *string `json:"callback_url"`
			WebhookURL  *string `json:"webhook_url"`
			AgentURL    *string `json:"agent_url"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			writeErr(w, http.StatusBadRequest, "invalid body")
			return
		}
		set := func(dst *string, v *string) {
			if v != nil {
				*dst = *v
			}
		}
		set(&s.controller.MetadataURL, body.MetadataURL)
		set(&s.controller.CallbackURL, body.CallbackURL)
		set(&s.controller.WebhookURL, body.WebhookURL)
		set(&s.controller.AgentURL, body.AgentURL)
		writeJSON(w, http.StatusOK, s.controllerInfo())
	case path == "/api/v1/github/credentials" && r.Method == http.MethodGet:
		out := []map[string]any{}
		for _, c := range s.creds {
			out = append(out, map[string]any{"id": c.ID, "name": c.Name, "auth-type": c.AuthType})
		}
		writeJSON(w, http.StatusOK, out)
	case path == "/api/v1/github/credentials" && r.Method == http.MethodPost:
		s.createCredentials(w, r)
	case (path == "/api/v1/repositories" || path == "/api/v1/organizations") && r.Method == http.MethodGet:
		kind := "repo"
		if path == "/api/v1/organizations" {
			kind = "org"
		}
		q := r.URL.Query()
		out := []map[string]any{}
		for _, e := range s.entities {
			if e.Kind != kind || (q.Get("owner") != "" && q.Get("owner") != e.Owner) || (q.Get("name") != "" && q.Get("name") != e.Name) {
				continue
			}
			out = append(out, entityJSON(e))
		}
		writeJSON(w, http.StatusOK, out)
	case (path == "/api/v1/repositories" || path == "/api/v1/organizations") && r.Method == http.MethodPost:
		s.createEntity(w, r, path == "/api/v1/organizations")
	case reEntity.MatchString(path) && r.Method == http.MethodPut:
		s.updateEntity(w, r, reEntity.FindStringSubmatch(path)[2])
	case rePools.MatchString(path):
		m := rePools.FindStringSubmatch(path)
		s.servePools(w, r, m[2])
	default:
		writeErr(w, http.StatusNotFound, "not found")
	}
}

func (s *Server) id() int {
	s.nextID++
	return s.nextID
}

func (s *Server) firstRun(w http.ResponseWriter, r *http.Request) {
	if s.admin != nil {
		writeErr(w, http.StatusConflict, "already initialized")
		return
	}
	var body struct {
		Username string `json:"username"`
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if json.NewDecoder(r.Body).Decode(&body) != nil || body.Username == "" || !strings.Contains(body.Email, "@") || len(body.Password) < 8 {
		writeErr(w, http.StatusBadRequest, "invalid user")
		return
	}
	s.admin = map[string]string{body.Username: body.Password}
	s.email = body.Email
	writeJSON(w, http.StatusOK, map[string]any{"username": body.Username, "email": body.Email})
}

func (s *Server) controllerInfo() map[string]string {
	c := s.controller
	hook := ""
	if c.WebhookURL != "" {
		hook = strings.TrimSuffix(c.WebhookURL, "/") + "/" + c.ID
	}
	return map[string]string{
		"controller_id": c.ID, "metadata_url": c.MetadataURL, "callback_url": c.CallbackURL,
		"webhook_url": c.WebhookURL, "controller_webhook_url": hook, "agent_url": c.AgentURL,
		"version": "v0.2.2",
	}
}

func (s *Server) createCredentials(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Endpoint string `json:"endpoint"`
		AuthType string `json:"auth_type"`
		PAT      struct {
			OAuth2Token string `json:"oauth2_token"`
		} `json:"pat"`
		App struct {
			AppID           int64  `json:"app_id"`
			InstallationID  int64  `json:"installation_id"`
			PrivateKeyBytes []byte `json:"private_key_bytes"`
		} `json:"app"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	switch {
	case body.Name == "" || body.Endpoint != "github.com":
		writeErr(w, http.StatusBadRequest, "missing name or endpoint")
		return
	case body.AuthType == "pat" && body.PAT.OAuth2Token == "":
		writeErr(w, http.StatusBadRequest, "missing token")
		return
	case body.AuthType == "app" && (body.App.AppID == 0 || body.App.InstallationID == 0 || len(body.App.PrivateKeyBytes) == 0):
		writeErr(w, http.StatusBadRequest, "missing app settings")
		return
	case body.AuthType != "pat" && body.AuthType != "app":
		writeErr(w, http.StatusBadRequest, "invalid auth type")
		return
	}
	for _, c := range s.creds {
		if c.Name == body.Name {
			writeErr(w, http.StatusConflict, "credentials already exist")
			return
		}
	}
	c := Credentials{
		ID: uint(s.id()), Name: body.Name, AuthType: body.AuthType, Token: body.PAT.OAuth2Token,
		AppID: body.App.AppID, InstallationID: body.App.InstallationID, PrivateKey: body.App.PrivateKeyBytes,
	}
	s.creds = append(s.creds, c)
	writeJSON(w, http.StatusOK, map[string]any{"id": c.ID, "name": c.Name, "auth-type": c.AuthType})
}

func entityJSON(e Entity) map[string]any {
	m := map[string]any{"id": e.ID, "name": e.Name, "credentials_name": e.Credentials, "pool_balancing_type": "roundrobin"}
	if e.Kind == "repo" {
		m["owner"] = e.Owner
	}
	return m
}

// AddEntity adds a repository or an organization directly, as the GARM web
// interface would, and returns it with its ID.
func (s *Server) AddEntity(e Entity) Entity {
	s.mu.Lock()
	defer s.mu.Unlock()
	e.ID = fmt.Sprintf("entity-%d", s.id())
	s.entities = append(s.entities, e)
	return e
}

func (s *Server) updateEntity(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		Credentials      string `json:"credentials_name"`
		WebhookSecret    string `json:"webhook_secret"`
		PoolBalancerType string `json:"pool_balancer_type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.PoolBalancerType != "roundrobin" && body.PoolBalancerType != "pack" {
		writeErr(w, http.StatusBadRequest, "invalid pool balancer type: "+body.PoolBalancerType)
		return
	}
	if body.Credentials != "" && !slices.ContainsFunc(s.creds, func(c Credentials) bool { return c.Name == body.Credentials }) {
		writeErr(w, http.StatusBadRequest, "credentials not found")
		return
	}
	for i := range s.entities {
		e := &s.entities[i]
		if e.ID != id {
			continue
		}
		if body.Credentials != "" {
			e.Credentials = body.Credentials
		}
		if body.WebhookSecret != "" {
			e.WebhookSecret = body.WebhookSecret
		}
		writeJSON(w, http.StatusOK, entityJSON(*e))
		return
	}
	writeErr(w, http.StatusNotFound, "entity not found")
}

func (s *Server) createEntity(w http.ResponseWriter, r *http.Request, org bool) {
	var body struct {
		Owner         string `json:"owner"`
		Name          string `json:"name"`
		Credentials   string `json:"credentials_name"`
		WebhookSecret string `json:"webhook_secret"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	e := Entity{Kind: "repo", Owner: body.Owner, Name: body.Name, Credentials: body.Credentials, WebhookSecret: body.WebhookSecret}
	if org {
		e.Kind, e.Owner = "org", ""
	}
	if e.Name == "" || (!org && e.Owner == "") || e.WebhookSecret == "" {
		writeErr(w, http.StatusBadRequest, "missing name, owner or webhook secret")
		return
	}
	found := false
	for _, c := range s.creds {
		found = found || c.Name == e.Credentials
	}
	if !found {
		writeErr(w, http.StatusBadRequest, "credentials not found")
		return
	}
	for _, x := range s.entities {
		if x.Kind == e.Kind && x.Owner == e.Owner && x.Name == e.Name {
			writeErr(w, http.StatusConflict, "already exists")
			return
		}
	}
	e.ID = fmt.Sprintf("entity-%d", s.id())
	s.entities = append(s.entities, e)
	writeJSON(w, http.StatusOK, entityJSON(e))
}

func poolJSON(p Pool) map[string]any {
	tags := []map[string]string{}
	for _, t := range p.Tags {
		tags = append(tags, map[string]string{"id": "tag-" + t, "name": t})
	}
	return map[string]any{
		"id": p.ID, "provider_name": p.ProviderName, "image": p.Image, "flavor": p.Flavor,
		"max_runners": p.MaxRunners, "min_idle_runners": p.MinIdleRunners, "tags": tags, "enabled": p.Enabled,
	}
}

func (s *Server) servePools(w http.ResponseWriter, r *http.Request, entityID string) {
	exists := false
	for _, e := range s.entities {
		exists = exists || e.ID == entityID
	}
	if !exists {
		writeErr(w, http.StatusNotFound, "entity not found")
		return
	}
	switch r.Method {
	case http.MethodGet:
		out := []map[string]any{}
		for _, p := range s.pools {
			if p.EntityID == entityID {
				out = append(out, poolJSON(p))
			}
		}
		writeJSON(w, http.StatusOK, out)
	case http.MethodPost:
		var body struct {
			ProviderName   string   `json:"provider_name"`
			MaxRunners     uint     `json:"max_runners"`
			MinIdleRunners uint     `json:"min_idle_runners"`
			Image          string   `json:"image"`
			Flavor         string   `json:"flavor"`
			OSType         string   `json:"os_type"`
			OSArch         string   `json:"os_arch"`
			Tags           []string `json:"tags"`
			Enabled        bool     `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if body.ProviderName == "" || body.MaxRunners == 0 || body.Image == "" || body.Flavor == "" || len(body.Tags) == 0 || body.MinIdleRunners > body.MaxRunners {
			writeErr(w, http.StatusBadRequest, "invalid pool")
			return
		}
		p := Pool{
			ID: fmt.Sprintf("pool-%d", s.id()), EntityID: entityID, ProviderName: body.ProviderName,
			Image: body.Image, Flavor: body.Flavor, OSType: body.OSType, OSArch: body.OSArch,
			MaxRunners: body.MaxRunners, MinIdleRunners: body.MinIdleRunners, Tags: body.Tags, Enabled: body.Enabled,
		}
		s.pools = append(s.pools, p)
		writeJSON(w, http.StatusOK, poolJSON(p))
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

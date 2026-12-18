// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

// Package provider implements the GARM external provider interface on top
// of Proxmox VE.
//
// Identification rules:
//   - The provider ID of an instance is the VM name, which is the GARM
//     instance name.
//   - Every VM the provider creates carries the tags "garm",
//     "garm-ctrl-<controller ID>" and "garm-pool-<pool ID>".
//   - The provider never changes or deletes a VM outside the configured VMID
//     range, and never touches a VM in that range that is not tagged with
//     its controller ID. The only exception is a VM whose creation was
//     interrupted before it could be tagged: it is recognised by the
//     controller ID that the clone call writes into its description.
package provider

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	commonErrors "github.com/cloudbase/garm-provider-common/errors"
	executionCommon "github.com/cloudbase/garm-provider-common/execution/common"
	executionv010 "github.com/cloudbase/garm-provider-common/execution/v0.1.0"
	execution "github.com/cloudbase/garm-provider-common/execution/v0.1.1"

	"github.com/Impre-visible/garm-provider-proxmox/internal/cloudinit"
	"github.com/Impre-visible/garm-provider-proxmox/internal/config"
	"github.com/Impre-visible/garm-provider-proxmox/internal/logging"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
	"github.com/Impre-visible/garm-provider-proxmox/internal/version"
)

// The provider serves both interface versions that GARM knows.
var (
	_ executionv010.ExternalProvider = (*Provider)(nil)
	_ execution.ExternalProvider     = (*Provider)(nil)
)

const (
	// TagManaged is set on every VM created by the provider.
	TagManaged = "garm"
	// tagControllerPrefix + controller ID identifies the GARM installation.
	tagControllerPrefix = "garm-ctrl-"
	// tagPoolPrefix + pool ID identifies the GARM pool.
	tagPoolPrefix = "garm-pool-"

	// descriptionMarker prefixes the controller ID in the VM description.
	descriptionMarker = "garm-controller-id: "
)

// cleanupTimeout bounds the cleanup of a failed creation. It uses its own
// context so that cleanup still runs after the caller context is cancelled.
var cleanupTimeout = 5 * time.Minute

var tagInvalidRe = regexp.MustCompile(`[^a-z0-9_\-+.]`)

// API is the subset of the Proxmox VE API the provider uses. *pve.Client
// implements it.
type API interface {
	Version(ctx context.Context) (string, error)
	Guests(ctx context.Context) ([]pve.Guest, error)
	Nodes(ctx context.Context) ([]pve.Node, error)
	VMIDFree(ctx context.Context, vmid int) (bool, error)
	Clone(ctx context.Context, node string, srcVMID int, spec pve.CloneSpec) error
	VM(ctx context.Context, node string, vmid int) (*pve.VM, error)
	Status(ctx context.Context, node string, vmid int) (string, error)
	SetConfig(ctx context.Context, node string, vmid int, set map[string]string, del []string) error
	ResizeDisk(ctx context.Context, node string, vmid int, disk, size string) error
	Start(ctx context.Context, node string, vmid int) error
	Stop(ctx context.Context, node string, vmid int) error
	Shutdown(ctx context.Context, node string, vmid int) error
	Delete(ctx context.Context, node string, vmid int) error
	UploadISO(ctx context.Context, node, storage, filename string, data []byte) error
	DeleteVolume(ctx context.Context, node, storage, volid string) error
	GuestAddresses(ctx context.Context, node string, vmid int) ([]string, error)
}

// SnippetStore writes and removes snippet files on the nodes.
// *cloudinit.SnippetWriter implements it.
type SnippetStore interface {
	Write(ctx context.Context, node, name string, data []byte) error
	Remove(ctx context.Context, node string, names ...string) error
}

// Provider implements the GARM external provider interface (v0.1.0 and
// v0.1.1).
type Provider struct {
	cfg          *config.Config
	api          API
	snippets     SnippetStore
	controllerID string
	log          *slog.Logger
}

// Options configures a Provider.
type Options struct {
	Config       *config.Config
	ControllerID string
	Logger       *slog.Logger
	// API replaces the Proxmox API client built from the config. Tests use
	// it.
	API API
	// Snippets replaces the SSH snippet writer built from the config.
	Snippets SnippetStore
}

// New returns a Provider.
func New(o Options) (*Provider, error) {
	if o.Config == nil {
		return nil, fmt.Errorf("missing config")
	}
	if strings.TrimSpace(o.ControllerID) == "" {
		return nil, fmt.Errorf("missing GARM controller ID")
	}
	if o.Logger == nil {
		o.Logger = logging.Discard()
	}
	cfg := o.Config
	p := &Provider{
		cfg:          cfg,
		api:          o.API,
		snippets:     o.Snippets,
		controllerID: o.ControllerID,
		log:          o.Logger,
	}
	if p.api == nil {
		apiURL, err := config.NormalizeAPIURL(cfg.Proxmox.APIURL)
		if err != nil {
			return nil, fmt.Errorf("proxmox.api_url: %w", err)
		}
		client, err := pve.New(pve.Options{
			URL:                apiURL,
			TokenID:            cfg.Proxmox.TokenID,
			TokenSecret:        cfg.Proxmox.TokenSecret,
			InsecureSkipVerify: cfg.Proxmox.InsecureSkipVerify,
			CACertFile:         cfg.Proxmox.CACertFile,
			TLSFingerprint:     cfg.Proxmox.TLSFingerprint,
			Timeout:            cfg.RequestTimeout(),
			UserAgent:          version.UserAgent(),
			Logger:             o.Logger,
		})
		if err != nil {
			return nil, err
		}
		p.api = client
	}
	if p.snippets == nil && cfg.CloudInit.Method == config.CloudInitSnippet {
		ssh := cfg.CloudInit.SSH
		p.snippets = &cloudinit.SnippetWriter{
			Dir:            cfg.CloudInit.SnippetsDir,
			User:           ssh.User,
			Port:           ssh.Port,
			PrivateKeyFile: ssh.PrivateKeyFile,
			KnownHostsFile: ssh.KnownHostsFile,
			Hosts:          ssh.Hosts,
			DialTimeout:    cfg.RequestTimeout(),
		}
	}
	return p, nil
}

// controllerTag returns the tag that identifies this GARM installation.
func (p *Provider) controllerTag() string {
	return tagControllerPrefix + tagSafe(p.controllerID)
}

// poolTag returns the tag that identifies a GARM pool.
func poolTag(poolID string) string {
	return tagPoolPrefix + tagSafe(poolID)
}

// tagSafe lowercases s and replaces the characters Proxmox does not accept
// in tags. GARM IDs are UUIDs, which need no change.
func tagSafe(s string) string {
	return tagInvalidRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), "_")
}

// owned reports whether the provider may manage guest g.
func (p *Provider) owned(g pve.Guest) bool {
	return g.Type == "qemu" && !g.Template && p.cfg.InRange(g.VMID) && g.HasTag(p.controllerTag())
}

// description is written on every VM at clone time.
func (p *Provider) description(poolID string) string {
	return fmt.Sprintf("Ephemeral GitHub Actions runner managed by GARM through garm-provider-proxmox.\n"+
		"Do not edit this VM: GARM deletes it when the job finishes.\n\n%s%s\ngarm-pool-id: %s\n",
		descriptionMarker, p.controllerID, poolID)
}

// hasDescriptionMarker reports whether a VM description carries this
// controller ID.
func (p *Provider) hasDescriptionMarker(desc string) bool {
	for _, line := range strings.Split(desc, "\n") {
		if strings.TrimSpace(line) == descriptionMarker+p.controllerID {
			return true
		}
	}
	return false
}

// GetVersion returns the provider version.
func (p *Provider) GetVersion(context.Context) string {
	return version.Version
}

// GetSupportedInterfaceVersions returns the GARM interface versions the
// provider implements.
func (p *Provider) GetSupportedInterfaceVersions(context.Context) []string {
	return []string{executionCommon.Version010, executionCommon.Version011}
}

// ValidatePoolInfo checks the image, flavor and extra specs of a pool
// without calling the Proxmox API.
func (p *Provider) ValidatePoolInfo(_ context.Context, image, flavor, _ string, extraspecs string) error {
	if image != "" {
		if _, err := p.cfg.ResolveTemplate(image); err != nil {
			return commonErrors.NewBadRequestError("%s", err)
		}
	}
	if flavor != "" {
		if _, err := p.cfg.ResolveFlavor(flavor); err != nil {
			return commonErrors.NewBadRequestError("%s", err)
		}
	}
	raw, err := decodeEnvExtraSpecs(extraspecs)
	if err != nil {
		return commonErrors.NewBadRequestError("%s", err)
	}
	if _, err := ParseExtraSpecs(raw); err != nil {
		return commonErrors.NewBadRequestError("%s", err)
	}
	return nil
}

// GetConfigJSONSchema returns the JSON schema of the provider config file.
func (p *Provider) GetConfigJSONSchema(context.Context) (string, error) {
	return schemaJSON(&config.Config{})
}

// GetExtraSpecsJSONSchema returns the JSON schema of the pool extra specs.
func (p *Provider) GetExtraSpecsJSONSchema(context.Context) (string, error) {
	return schemaJSON(&ExtraSpecs{})
}

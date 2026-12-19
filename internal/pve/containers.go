// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package pve

import (
	"context"
	"fmt"
	"net/url"

	proxmox "github.com/luthermonson/go-proxmox"
)

// This file holds the container (LXC) calls used by the install command,
// which runs GARM in a container.

// Appliance is a container template that a node can download, as listed
// by "pveam available".
type Appliance struct {
	Template string // file name, for example debian-13-standard_13.1-2_amd64.tar.zst
	Package  string // for example debian-13-standard
	Version  string
	Section  string
	OS       string
}

// Appliances lists the container templates that node can download.
func (c *Client) Appliances(ctx context.Context, node string) ([]Appliance, error) {
	var raw []struct {
		Template string `json:"template"`
		Package  string `json:"package"`
		Version  string `json:"version"`
		Section  string `json:"section"`
		OS       string `json:"os"`
	}
	if err := c.api.Get(ctx, "/nodes/"+url.PathEscape(node)+"/aplinfo", &raw); err != nil {
		return nil, fmt.Errorf("listing the container templates of %s: %w", node, err)
	}
	out := make([]Appliance, 0, len(raw))
	for _, a := range raw {
		out = append(out, Appliance(a))
	}
	return out, nil
}

// DownloadAppliance makes node download a container template into storage
// and waits.
func (c *Client) DownloadAppliance(ctx context.Context, node, storage, template string) error {
	var upid string
	body := map[string]string{"storage": storage, "template": template}
	if err := c.api.Post(ctx, "/nodes/"+url.PathEscape(node)+"/aplinfo", body, &upid); err != nil {
		return fmt.Errorf("downloading %s to %s on %s: %w", template, storage, node, err)
	}
	if err := c.wait(ctx, proxmox.NewTask(proxmox.UPID(upid), c.api), DownloadTimeout); err != nil {
		return fmt.Errorf("downloading %s to %s on %s: %w", template, storage, node, err)
	}
	return nil
}

// CreateContainer creates a container with the given options and waits.
func (c *Client) CreateContainer(ctx context.Context, node string, vmid int, opts map[string]string) error {
	body := map[string]any{"vmid": vmid}
	for k, v := range opts {
		body[k] = v
	}
	var upid string
	if err := c.api.Post(ctx, "/nodes/"+url.PathEscape(node)+"/lxc", body, &upid); err != nil {
		return fmt.Errorf("creating container %d: %w", vmid, err)
	}
	if err := c.wait(ctx, proxmox.NewTask(proxmox.UPID(upid), c.api), CreateTimeout); err != nil {
		return fmt.Errorf("creating container %d: %w", vmid, err)
	}
	return nil
}

// ContainerStatus returns the power state of a container: "running" or
// "stopped".
func (c *Client) ContainerStatus(ctx context.Context, node string, vmid int) (string, error) {
	var res struct {
		Status string `json:"status"`
	}
	if err := c.api.Get(ctx, fmt.Sprintf("/nodes/%s/lxc/%d/status/current", url.PathEscape(node), vmid), &res); err != nil {
		return "", fmt.Errorf("reading the status of container %d: %w", vmid, err)
	}
	return res.Status, nil
}

// ContainerConfig returns the configuration of a container, with every
// value as a string.
func (c *Client) ContainerConfig(ctx context.Context, node string, vmid int) (map[string]string, error) {
	var raw map[string]any
	if err := c.api.Get(ctx, fmt.Sprintf("/nodes/%s/lxc/%d/config", url.PathEscape(node), vmid), &raw); err != nil {
		return nil, fmt.Errorf("reading the configuration of container %d: %w", vmid, err)
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		switch v := v.(type) {
		case string:
			out[k] = v
		case float64:
			out[k] = fmt.Sprintf("%v", v)
		case bool:
			out[k] = fmt.Sprint(boolInt(v))
		}
	}
	return out, nil
}

// StartContainer starts a container and waits.
func (c *Client) StartContainer(ctx context.Context, node string, vmid int) error {
	var upid string
	if err := c.api.Post(ctx, fmt.Sprintf("/nodes/%s/lxc/%d/status/start", url.PathEscape(node), vmid), nil, &upid); err != nil {
		return fmt.Errorf("starting container %d: %w", vmid, err)
	}
	if err := c.wait(ctx, proxmox.NewTask(proxmox.UPID(upid), c.api), StartTimeout); err != nil {
		return fmt.Errorf("starting container %d: %w", vmid, err)
	}
	return nil
}

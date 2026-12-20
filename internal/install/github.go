// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/Impre-visible/garm-provider-proxmox/internal/garm"
	"github.com/Impre-visible/garm-provider-proxmox/internal/version"
)

// GitHubAPIURL is the GitHub REST API. Tests point it at a fake.
var GitHubAPIURL = "https://api.github.com"

// errUnchecked wraps an error that prevented the token check, as opposed
// to a token that GitHub refused.
type errUnchecked struct{ err error }

func (e errUnchecked) Error() string { return e.err.Error() }
func (e errUnchecked) Unwrap() error { return e.err }

// checkGitHubToken checks that a personal access token can manage the
// self-hosted runners of e, as GARM does: it lists them, then asks for a
// runner registration token. That token expires after an hour, registers
// nothing by itself, and is thrown away. GARM does not check the token
// itself: a wrong one only shows later, as jobs that stay queued.
func (i *installer) checkGitHubToken(ctx context.Context, token string, e EntityRequest) error {
	base := "/repos/" + url.PathEscape(e.Owner) + "/" + url.PathEscape(e.Name) + "/actions/runners"
	if e.Kind == garm.KindOrg {
		base = "/orgs/" + url.PathEscape(e.Name) + "/actions/runners"
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	status, err := i.gitHubCall(ctx, token, http.MethodGet, base+"?per_page=1")
	if err != nil {
		return err
	}
	if status == http.StatusOK {
		status, err = i.gitHubCall(ctx, token, http.MethodPost, base+"/registration-token")
		if err != nil {
			return err
		}
		if status == http.StatusCreated {
			return nil
		}
		if status == http.StatusForbidden || status == http.StatusNotFound {
			return fmt.Errorf("the token can see the self-hosted runners of %s, but not add one (HTTP %d).\n%s", describe(e), status, permissionHint(e))
		}
	}
	switch status {
	case http.StatusUnauthorized:
		return errors.New("GitHub refused the token (HTTP 401): it is mistyped, expired or revoked")
	case http.StatusForbidden, http.StatusNotFound:
		return fmt.Errorf("the token cannot manage the self-hosted runners of %s (HTTP %d).\n%s", describe(e), status, permissionHint(e))
	default:
		return errUnchecked{fmt.Errorf("unexpected answer from GitHub: HTTP %d", status)}
	}
}

// gitHubCall sends a request to the GitHub API and returns the HTTP status.
// The body, which may hold a registration token, is thrown away. A rate
// limit or a network error returns errUnchecked.
func (i *installer) gitHubCall(ctx context.Context, token, method, path string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, GitHubAPIURL+path, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", version.UserAgent())
	resp, err := i.env.HTTPClient.Do(req)
	if err != nil {
		return 0, errUnchecked{err}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) && resp.Header.Get("X-RateLimit-Remaining") == "0" {
		return 0, errUnchecked{errors.New("GitHub rate limit reached")}
	}
	return resp.StatusCode, nil
}

// describe names e for a person: "the organization octo".
func describe(e EntityRequest) string {
	if e.Kind == garm.KindOrg {
		return "the organization " + e.Name
	}
	return "the repository " + e.String()
}

// permissionHint says which permissions a token needs for e.
func permissionHint(e EntityRequest) string {
	if e.Kind == garm.KindOrg {
		return fmt.Sprintf("A fine-grained token must have %s as its resource owner, with Organization permissions >\n"+
			"Self-hosted runners: Read and write (not Read-only). If the organization requires approval of\n"+
			"fine-grained tokens, approve it in its settings (Personal access tokens > Pending requests).\n"+
			"A classic token needs the admin:org scope", e.Name)
	}
	return fmt.Sprintf("A fine-grained token must have %s as its resource owner, give access to %s, with\n"+
		"Repository permissions > Administration: Read and write (not Read-only). A classic token needs\n"+
		"the repo scope", e.Owner, e)
}

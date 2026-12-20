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
// self-hosted runners of e, by listing them. GARM itself does not check the
// token: a wrong one only shows later, as jobs that stay queued.
func (i *installer) checkGitHubToken(ctx context.Context, token string, e EntityRequest) error {
	path := "/repos/" + url.PathEscape(e.Owner) + "/" + url.PathEscape(e.Name) + "/actions/runners?per_page=1"
	if e.Kind == garm.KindOrg {
		path = "/orgs/" + url.PathEscape(e.Name) + "/actions/runners?per_page=1"
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, GitHubAPIURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", version.UserAgent())
	resp, err := i.env.HTTPClient.Do(req)
	if err != nil {
		return errUnchecked{err}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))

	switch {
	case resp.StatusCode == http.StatusOK:
		return nil
	case resp.StatusCode == http.StatusUnauthorized:
		return errors.New("GitHub refused the token (HTTP 401): it is mistyped, expired or revoked")
	case resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0":
		return errUnchecked{errors.New("GitHub rate limit reached")}
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound:
		if e.Kind == garm.KindOrg {
			return fmt.Errorf("the token cannot manage the self-hosted runners of the organization %s (HTTP %d).\n"+
				"A fine-grained token must have %s as its resource owner, with Organization permissions >\n"+
				"Self-hosted runners: Read and write. If the organization requires approval of fine-grained\n"+
				"tokens, approve it in its settings (Personal access tokens > Pending requests).\n"+
				"A classic token needs the admin:org scope", e, resp.StatusCode, e.Name)
		}
		return fmt.Errorf("the token cannot manage the self-hosted runners of the repository %s (HTTP %d).\n"+
			"A fine-grained token must have %s as its resource owner, give access to %s, with\n"+
			"Repository permissions > Administration: Read and write. A classic token needs the repo scope",
			e, resp.StatusCode, e.Owner, e)
	default:
		return errUnchecked{fmt.Errorf("unexpected answer from GitHub: HTTP %d", resp.StatusCode)}
	}
}

# Contributing to the GARM Proxmox Provider

Thank you for helping. Bug reports, reports of setups where it works (or
not), documentation fixes and pull requests are all welcome.

- **A bug or a question:** open an
  [issue](https://github.com/Impre-visible/garm-provider-proxmox/issues/new/choose).
  Remove tokens, passwords and webhook secrets from the logs you paste.
- **A security problem:** do not open an issue. See [SECURITY.md](SECURITY.md).
- **A larger change:** open an issue first, so we can agree on the approach
  before you write the code.

## House rules

- **English everywhere:** code, comments, commit messages, CLI output,
  errors, logs and docs.
- **Names:** `garm-provider-proxmox` for the program, the repository and the
  package; "GARM Proxmox Provider" in prose.
- **stdout belongs to GARM.** The provider commands print only the JSON that
  GARM expects on stdout. Everything else, logs included, goes to stderr.
- **No secrets** in the repository, in logs, in error messages or on command
  lines. Secrets come from files or environment variables. Test fixtures use
  values that are obviously fake.
- **Never touch a guest that is not ours.** The provider only acts on VMs
  inside its VMID range that carry its tags.
- **Small dependencies:** the Proxmox API goes through
  [go-proxmox](https://github.com/luthermonson/go-proxmox), wrapped in
  `internal/pve`. Do not write raw HTTP calls to Proxmox.

## Layout

| Path | What |
| ---- | ---- |
| `main.go` | Entry point: the GARM commands, `init`, `install`, `version` |
| `internal/provider` | The 7 commands of the GARM external provider interface |
| `internal/pve` | Thin layer over go-proxmox |
| `internal/cloudinit` | Runner user data, NoCloud ISO and snippets over SSH |
| `internal/config` | The TOML configuration file |
| `internal/setup` | `init`: role, user, token, template, configuration file |
| `internal/install` | `install`: the GARM container and its configuration |
| `internal/garm` | Small client for the GARM REST API |
| `internal/pvefake`, `internal/garmfake` | Fake Proxmox and GARM APIs for the tests |
| `install.sh` | The one-command installer: downloads a release and runs `install` |
| `scripts/smoke-test.sh` | Test on a real Proxmox node, see below |

## Build and test

You need Go (the version in [go.mod](go.mod); Go 1.21 or later downloads it
for you) on Linux or macOS.

```bash
go build -o garm-provider-proxmox .
go test -race ./...
```

The tests run against `httptest` fakes of the Proxmox and GARM APIs: they
never need a real server, and CI never uses one. When you use a new
Proxmox API call, add it to `internal/pvefake` with the same answers and
errors as the real API, and add a test.

Before you open a pull request, also run what CI runs:

```bash
golangci-lint run          # version 2.16.0, configuration in .golangci.yml
go mod tidy -diff
shellcheck install.sh scripts/*.sh
```

### Optional: with a real GARM

`TestRealGARM` starts real `garm` and `garm-cli` binaries and checks the
GARM configuration that `install` writes. Download them from the
[GARM releases](https://github.com/cloudbase/garm/releases), then:

```bash
GPP_GARM_DIR=/path/to/garm/bin go test ./internal/install -run RealGARM -v
```

### Optional: on a real Proxmox node

`scripts/smoke-test.sh` builds a branch on a Proxmox node, runs `init`,
and runs every provider command the way GARM does. It needs about 3 GB of
free RAM for a few minutes. See [docs/manual-testing.md](docs/manual-testing.md).

```bash
GPP_REF=my-branch bash -c "$(curl -fsSL https://raw.githubusercontent.com/Impre-visible/garm-provider-proxmox/HEAD/scripts/smoke-test.sh)"
```

Use a test node or a VMID range that nothing else uses, and remove what the
test created with `smoke-test.sh cleanup`.

## Commits and pull requests

- One topic per pull request, with tests and docs updated in the same
  pull request.
- Commit subject in the imperative, under about 70 characters ("Retry
  the clone when the VMID is taken"). The body says why.
- CI must be green: lint, tests and a GoReleaser dry run.
- New files start with the license header:

  ```go
  // SPDX-License-Identifier: Apache-2.0
  // Copyright 2026 The garm-provider-proxmox Authors
  ```

By contributing, you agree that your contribution is licensed under the
[Apache License 2.0](LICENSE).

## Releases

Versions are dates (CalVer): `YEAR.MONTH.N`, where `N` starts at 0 each
month. For example `2026.12.0`, then `2026.12.1`, then `2027.1.0` in
January. A suffix `-rc.N`, `-beta.N` or `-alpha.N` makes a pre-release
(`2027.1.0-rc.1`). There is no `v` in front.

To release, for maintainers:

1. Check that CI is green on the default branch.
2. In **Actions > Release > Run workflow**, enter the version and run it.
   Or push an annotated tag: `git tag -a 2027.1.0 -m 2027.1.0 && git push origin 2027.1.0`.
3. The workflow runs the tests, creates the tag, and GoReleaser publishes
   the release: archives and `.deb` packages for amd64 and arm64, and
   `checksums.txt`.
4. Check the release, then try `install.sh` on a test node:
   `GPP_VERSION=2027.1.0 bash -c "$(curl ...)"`.

Updating GARM: change `DefaultGARMVersion` in
`internal/install/garmfiles.go`, run `TestRealGARM` with the new binaries,
and update the table of tested versions in the README.

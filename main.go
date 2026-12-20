// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

// Command garm-provider-proxmox is an external provider for GARM (GitHub
// Actions Runner Manager) that runs ephemeral GitHub Actions runners as
// Proxmox VE virtual machines.
//
// GARM runs it without arguments and passes the operation in the
// GARM_COMMAND environment variable. Its JSON answer goes to stdout; logs go
// to stderr.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	commonErrors "github.com/cloudbase/garm-provider-common/errors"
	"github.com/cloudbase/garm-provider-common/execution"
	executionCommon "github.com/cloudbase/garm-provider-common/execution/common"
	commonParams "github.com/cloudbase/garm-provider-common/params"

	"github.com/Impre-visible/garm-provider-proxmox/internal/config"
	"github.com/Impre-visible/garm-provider-proxmox/internal/install"
	"github.com/Impre-visible/garm-provider-proxmox/internal/logging"
	"github.com/Impre-visible/garm-provider-proxmox/internal/provider"
	"github.com/Impre-visible/garm-provider-proxmox/internal/setup"
	"github.com/Impre-visible/garm-provider-proxmox/internal/version"
)

const usage = `garm-provider-proxmox: GARM external provider for Proxmox VE

GARM runs this program and passes the operation in GARM_COMMAND.

Usage:
  garm-provider-proxmox            run the operation named by GARM_COMMAND
  garm-provider-proxmox init       prepare Proxmox VE and write the config
                                   ("init --help" lists its flags)
  garm-provider-proxmox install    install GARM and the provider in a
                                   container of this Proxmox VE node
                                   ("install --help" lists its flags)
  garm-provider-proxmox version    print the version
  garm-provider-proxmox help       print this help
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "version", "--version", "-v":
			fmt.Fprintln(stdout, version.Version)
			return 0
		case "help", "--help", "-h":
			fmt.Fprint(stdout, usage)
			return 0
		case "init":
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return setup.Main(ctx, args[1:], os.Stdin, stdout, stderr)
		case "install":
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return install.Main(ctx, args[1:], os.Stdin, stdout, stderr)
		case "garm-setup":
			// Used by install inside the GARM container: reads a JSON
			// request on stdin and configures GARM through its API.
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return install.SetupMain(ctx, os.Stdin, stdout, stderr)
		default:
			fmt.Fprintf(stderr, "unknown command %q\n\n%s", args[0], usage)
			return 2
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runProvider(ctx, stdout, stderr)
}

func runProvider(ctx context.Context, stdout, stderr io.Writer) int {
	env, err := execution.GetEnvironment()
	if err != nil {
		fmt.Fprintf(stderr, "garm-provider-proxmox: %s\n", err)
		return 1
	}
	command, bootstrap := commandAndBootstrap(env)

	cfg, err := config.Load(env.ProviderConfigFile)
	if err != nil {
		return failEarly(command, bootstrap, fmt.Errorf("invalid provider config %s: %w", env.ProviderConfigFile, err), stdout, stderr)
	}
	log, closeLog, err := logging.New(cfg.LogLevel, cfg.LogFile)
	if err != nil {
		return failEarly(command, bootstrap, err, stdout, stderr)
	}
	defer func() { _ = closeLog() }()
	log = log.With("controller_id", env.ControllerID)
	log.Debug("running command", "command", command, "version", version.Version, "interface_version", env.InterfaceVersion)

	prov, err := provider.New(provider.Options{
		Config:       cfg,
		ControllerID: env.ControllerID,
		Logger:       log,
	})
	if err != nil {
		return failEarly(command, bootstrap, err, stdout, stderr)
	}

	result, err := env.Run(ctx, prov)
	if err != nil {
		if errors.Is(err, commonErrors.ErrNotFound) {
			// GARM asks for missing instances as part of its normal work.
			log.Info("instance not found", "command", command, "error", err)
		} else {
			log.Error("command failed", "command", command, "error", err)
		}
		return executionCommon.ResolveErrorToExitCode(err)
	}
	if result != "" {
		fmt.Fprint(stdout, result)
	}
	return 0
}

// failEarly reports an error that happened before the provider could run.
// For CreateInstance it prints an instance in the "error" state, so that
// GARM shows the reason to the user; for other commands it exits with 1.
func failEarly(command executionCommon.ExecutionCommand, bootstrap commonParams.BootstrapInstance, err error, stdout, stderr io.Writer) int {
	slog.New(slog.NewTextHandler(stderr, nil)).Error("garm-provider-proxmox failed", "command", command, "error", err)
	if command != executionCommon.CreateInstanceCommand || bootstrap.Name == "" {
		return 1
	}
	out, mErr := json.Marshal(commonParams.ProviderInstance{
		ProviderID:    bootstrap.Name,
		Name:          bootstrap.Name,
		OSType:        bootstrap.OSType,
		OSArch:        bootstrap.OSArch,
		Status:        commonParams.InstanceError,
		ProviderFault: []byte("garm-provider-proxmox: " + err.Error()),
	})
	if mErr != nil {
		return 1
	}
	fmt.Fprint(stdout, string(out))
	return 0
}

func commandAndBootstrap(env execution.Environment) (executionCommon.ExecutionCommand, commonParams.BootstrapInstance) {
	if env.EnvironmentV011.Command != "" {
		return env.EnvironmentV011.Command, env.EnvironmentV011.BootstrapParams
	}
	return env.EnvironmentV010.Command, env.EnvironmentV010.BootstrapParams
}

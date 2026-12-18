// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

// Package logging sets up the provider logger. Logs always go to stderr:
// stdout is reserved for the JSON documents GARM reads.
package logging

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
)

// New returns a text logger that writes to stderr and, if file is not
// empty, also appends to file. The returned function closes the file.
func New(level, file string) (*slog.Logger, func() error, error) {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(strings.ToUpper(level))); err != nil {
		return nil, nil, fmt.Errorf("invalid log level %q", level)
	}

	var w io.Writer = os.Stderr
	closeFn := func() error { return nil }
	if file != "" {
		f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, nil, fmt.Errorf("opening log file: %w", err)
		}
		w = io.MultiWriter(os.Stderr, f)
		closeFn = f.Close
	}

	h := slog.NewTextHandler(w, &slog.HandlerOptions{Level: lvl})
	return slog.New(h), closeFn, nil
}

// Discard returns a logger that drops every record.
func Discard() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

// ProxmoxAdapter forwards go-proxmox library logs to slog.
//
// Debug messages are dropped on purpose: the library logs full request and
// response bodies at debug level, which can contain secrets.
type ProxmoxAdapter struct {
	Logger *slog.Logger
}

// Debugf drops the message. See the type documentation.
func (a ProxmoxAdapter) Debugf(string, ...any) {}

// Infof logs at info level.
func (a ProxmoxAdapter) Infof(format string, v ...any) {
	a.Logger.Info(fmt.Sprintf(format, v...), "source", "go-proxmox")
}

// Warnf logs at warn level.
func (a ProxmoxAdapter) Warnf(format string, v ...any) {
	a.Logger.Warn(fmt.Sprintf(format, v...), "source", "go-proxmox")
}

// Errorf logs at error level.
func (a ProxmoxAdapter) Errorf(format string, v ...any) {
	a.Logger.Error(fmt.Sprintf(format, v...), "source", "go-proxmox")
}

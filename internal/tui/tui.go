// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

// Package tui asks questions and shows progress on a terminal. The init and
// install commands share it, so that they read the same input stream.
package tui

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

// UI writes progress and questions to its output (stderr in practice), so
// that stdout only carries the final summary.
type UI struct {
	in           *bufio.Reader
	out          io.Writer
	interactive  bool
	readPassword func() (string, error)
}

// New returns a UI. Without interactive, questions return their default
// at once. readPassword reads a secret without echo; it may be nil.
func New(in io.Reader, out io.Writer, interactive bool, readPassword func() (string, error)) *UI {
	return &UI{in: bufio.NewReader(in), out: out, interactive: interactive, readPassword: readPassword}
}

// Interactive reports whether the UI may ask questions.
func (u *UI) Interactive() bool { return u.interactive }

// Out is where the UI writes.
func (u *UI) Out() io.Writer { return u.out }

// Step announces a step.
func (u *UI) Step(format string, args ...any) {
	fmt.Fprintf(u.out, "==> "+format+"\n", args...)
}

// Info writes a detail of the current step.
func (u *UI) Info(format string, args ...any) {
	fmt.Fprintf(u.out, "    "+format+"\n", args...)
}

// Warn writes a warning.
func (u *UI) Warn(format string, args ...any) {
	fmt.Fprintf(u.out, "WARNING: "+format+"\n", args...)
}

// Ask asks a question and returns the answer, or def for an empty answer.
// Without a terminal it returns def at once.
func (u *UI) Ask(question, def string) (string, error) {
	if !u.interactive {
		return def, nil
	}
	if def != "" {
		fmt.Fprintf(u.out, "%s [%s]: ", question, def)
	} else {
		fmt.Fprintf(u.out, "%s: ", question)
	}
	line, err := u.in.ReadString('\n')
	if err != nil && (!errors.Is(err, io.EOF) || line == "") {
		return "", fmt.Errorf("reading the answer to %q: %w", question, err)
	}
	if answer := strings.TrimSpace(line); answer != "" {
		return answer, nil
	}
	return def, nil
}

// AskValid asks until check accepts the answer. Without a terminal, an
// invalid default is an error.
func (u *UI) AskValid(question, def string, check func(string) error) (string, error) {
	for {
		answer, err := u.Ask(question, def)
		if err != nil {
			return "", err
		}
		err = check(answer)
		if err == nil {
			return answer, nil
		}
		if !u.interactive {
			return "", err
		}
		fmt.Fprintf(u.out, "    %v\n", err)
	}
}

// AskBool asks a yes/no question.
func (u *UI) AskBool(question string, def bool) (bool, error) {
	d := "y/N"
	if def {
		d = "Y/n"
	}
	answer, err := u.AskValid(question, d, func(a string) error {
		switch strings.ToLower(a) {
		case "y", "yes", "n", "no", "y/n":
			return nil
		}
		return errors.New("answer y or n")
	})
	if err != nil {
		return false, err
	}
	switch strings.ToLower(answer) {
	case "y", "yes":
		return true, nil
	case "n", "no":
		return false, nil
	}
	return def, nil
}

// Password reads a secret without echo.
func (u *UI) Password(prompt string) (string, error) {
	if !u.interactive || u.readPassword == nil {
		return "", errors.New("a secret is needed but there is no terminal to ask for it")
	}
	fmt.Fprintf(u.out, "%s: ", prompt)
	p, err := u.readPassword()
	fmt.Fprintln(u.out)
	if err != nil {
		return "", fmt.Errorf("reading the secret: %w", err)
	}
	return p, nil
}

// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package setup

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ui writes progress and questions to stderr, so that stdout only carries
// the final summary.
type ui struct {
	in           *bufio.Reader
	out          io.Writer
	interactive  bool
	readPassword func() (string, error)
}

func newUI(env Env) *ui {
	return &ui{
		in:           bufio.NewReader(env.Stdin),
		out:          env.Stderr,
		interactive:  env.Interactive,
		readPassword: env.ReadPassword,
	}
}

func (u *ui) step(format string, args ...any) {
	fmt.Fprintf(u.out, "==> "+format+"\n", args...)
}

func (u *ui) info(format string, args ...any) {
	fmt.Fprintf(u.out, "    "+format+"\n", args...)
}

func (u *ui) warn(format string, args ...any) {
	fmt.Fprintf(u.out, "WARNING: "+format+"\n", args...)
}

// ask asks a question and returns the answer, or def for an empty answer.
// Without a terminal it returns def at once.
func (u *ui) ask(question, def string) (string, error) {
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

// askValid asks until check accepts the answer. Without a terminal, an
// invalid default is an error.
func (u *ui) askValid(question, def string, check func(string) error) (string, error) {
	for {
		answer, err := u.ask(question, def)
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

func (u *ui) askBool(question string, def bool) (bool, error) {
	d := "y/N"
	if def {
		d = "Y/n"
	}
	answer, err := u.askValid(question, d, func(a string) error {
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

// password reads a secret without echo.
func (u *ui) password(prompt string) (string, error) {
	if !u.interactive || u.readPassword == nil {
		return "", errors.New("a password is needed but there is no terminal to ask for it")
	}
	fmt.Fprintf(u.out, "%s: ", prompt)
	p, err := u.readPassword()
	fmt.Fprintln(u.out)
	if err != nil {
		return "", fmt.Errorf("reading the password: %w", err)
	}
	return p, nil
}

// Copyright (c) 2022-2024 The authors (see the AUTHORS file)
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as
// published by the Free Software Foundation, either version 3 of the
// License, or (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
)

// run runs cams-agent-cli with args, as main does, and returns its exit status,
// what it printed, and what it said.
func run(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out, said bytes.Buffer
	cmd := newCommand(ctx, &out)
	cmd.SetArgs(args)
	// Where cobra writes the usage when it is told: on stderr when it is not.
	cmd.SetOut(&said)
	cmd.SetErr(&said)
	c, err := cmd.ExecuteC()
	return utils.ExitCode(err, c != nil && !c.SilenceUsage), out.String(), said.String()
}

// A command line that is wrong exits 2 and tries nothing; what fails once it is
// good exits 1. Nothing here reaches the network: the password is checked
// first.
func TestExitStatus(t *testing.T) {
	t.Setenv(envCamPassword, "")
	for _, tc := range []struct {
		name string
		args []string
		want int
		says string
	}{
		{"no command", nil, utils.ExitUsage, "a command is needed: cam"},
		{"a group alone", []string{"cam"}, utils.ExitUsage, "a command is needed: play"},
		{"an unknown command", []string{"cam", "plya"}, utils.ExitUsage, `unknown command "plya"`},
		{"no camera", []string{"cam", "play"}, utils.ExitUsage, "accepts 1 arg(s)"},
		{"an unknown flag", []string{"cam", "play", "--interfac", "lo", "x"}, utils.ExitUsage, "unknown flag"},
		{"no password", []string{"cam", "play", "192.0.2.1"}, utils.ExitFailure, envCamPassword},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, printed, said := run(t, tc.args...)
			if got != tc.want {
				t.Errorf("exit status %d, want %d; it said %q", got, tc.want, said)
			}
			if !strings.Contains(said, tc.says) {
				t.Errorf("it said %q, want %q in it", said, tc.says)
			}
			if printed != "" {
				t.Errorf("it printed %q on stdout", printed)
			}
		})
	}
}

// What was `cams-cli hub` says where the hub's client went, whatever follows
// it, and is a wrong command line.
func TestHubClientLeft(t *testing.T) {
	for _, args := range [][]string{
		{"hub"},
		{"hub", "login", "--issuer", "https://idp.example"},
		{"hub", "play", "--control", "127.0.0.1:6001", "sandbox", "garage"},
	} {
		got, _, said := run(t, args...)
		if got != utils.ExitUsage || !strings.Contains(said, errHubClient.Error()) {
			t.Errorf("%v: exit status %d, said %q", args, got, said)
		}
		if strings.Contains(said, "unknown flag") || strings.Contains(said, "Usage:") {
			t.Errorf("%v: said %q, where only the hub's client should be named", args, said)
		}
	}
	if got, _, said := run(t, "--help"); got != 0 || strings.Contains(said, "\n  hub ") {
		t.Errorf("--help: exit status %d, and it lists hub: %q", got, said)
	}
}

// A discovery that was cancelled is said to be, and not to have found nothing.
// The probe is pinned to the loopback interface, which a probe cannot leave.
func TestCamPlay_CancelledDiscovery(t *testing.T) {
	t.Setenv(envCamPassword, "secret")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	err := camPlay(ctx, "192.0.2.1", "lo", &out)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("camPlay() = %v, want %v", err, context.Canceled)
	}
	if out.Len() != 0 {
		t.Fatalf("camPlay() printed %q", out.String())
	}
}

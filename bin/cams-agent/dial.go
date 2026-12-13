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
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"

	"github.com/ontavu/cams-agent/errkind"
	"github.com/ontavu/cams-agent/upagent"
	"github.com/ontavu/cams-api/wire"
	"github.com/ontavu/cams-go-utils/utils"
	"google.golang.org/grpc"
)

// newDialer builds the one dial this process makes towards the hub, which both
// upstreams share: TLS with the agent's token on every call, or with its
// certificate; or cleartext, when asked for by name.
//
// The dial is shared, never a connection: each call returns a connection of its
// own, and the control stream and every upload keep theirs. Every stream on a
// connection shares its flow-control window, so a few uploads stalled by the
// hub's back pressure would otherwise freeze the control stream with them.
//
// The files are read here, once, so that a key that cannot be read stops the
// agent when it starts rather than failing every reconnection after it. Rotating
// the certificate takes a restart, and so does replacing the token, which
// loadConfig read.
func newDialer(cfg TLSConfig, token *utils.BearerToken, insecure bool) (upagent.Dialer, error) {
	if insecure {
		// gRPC would refuse to dial with it, since the token requires transport
		// security; this says why, and says it at start-up.
		if token != nil {
			return nil, errTokenInCleartext
		}
		return func(ctx context.Context, endpoint string) (*grpc.ClientConn, error) {
			return utils.DialInsecure(ctx, endpoint, wire.DialOptions()...)
		}, nil
	}

	client := utils.ClientConfig{
		PathCA:     cfg.CA,
		PathCrt:    cfg.Cert,
		PathKey:    cfg.Key,
		ServerName: cfg.ServerName,
	}
	creds, err := client.Credentials()
	if err != nil {
		return nil, fmt.Errorf("TLS: %w", err)
	}
	// The token goes on every call of every connection: the registrations, the
	// control stream and each upload. It checks, on each, that the connection is
	// private before it is attached.
	opts := wire.DialOptions()
	if token != nil {
		opts = append(opts, grpc.WithPerRPCCredentials(token))
	}
	return func(ctx context.Context, endpoint string) (*grpc.ClientConn, error) {
		return utils.DialTLS(ctx, endpoint, creds, opts...)
	}, nil
}

// errTokenInCleartext is a token beside --insecure, which would send it in
// cleartext.
var errTokenInCleartext = fmt.Errorf("a token beside --insecure %w: it would travel in "+
	"cleartext, readable by anyone on the way; --insecure is for a hub with no proxy, "+
	"which takes no token", errkind.ErrNotValid)

// errNoCredential is an agent given no way to prove who it is: the first thing
// somebody installing one meets, so it says what to do.
var errNoCredential = fmt.Errorf("a credential for the hub %w: add this agent on the hub's "+
	"page, under My agents, or with 'cams-hub-cli agents add', and give the token it shows "+
	"with --token-file or %s; or give a certificate the hub signed with --tls-cert and "+
	"--tls-key; --insecure is for a hub with no proxy in front of it, in development",
	errkind.ErrNotFound, EnvAgentToken)

// resolveCredential settles how the agent proves who it is to the hub, and so
// which account, if any, it names; and refuses what cannot work.
//
// A token is the default. The hub issued it to one agent of one person, and the
// proxy in front of the hub asks the hub whose it is and writes that person into
// every call, over whatever the agent sent. So the agent names no account, and a
// user configured beside a token is refused here, at start-up.
//
// A certificate is the opt-in, and how a hub before v0.6 knows an agent: by the
// account of its one DNS name, which the proxy writes into every call and the hub
// requires each registration's body to repeat. So the account is read from the
// certificate, and a user configured otherwise is refused here rather than by
// every registration afterwards.
//
// The agent has one or the other, never both: the hub knows an agent by one
// credential.
func (cfg *AgentConfig) resolveCredential(insecure bool) error {
	if err := cfg.readToken(); err != nil {
		return err
	}
	certificate := cfg.TLS.Cert != "" || cfg.TLS.Key != ""

	switch {
	case insecure:
		if cfg.token != nil {
			return errTokenInCleartext
		}
		if cfg.TLS != (TLSConfig{}) {
			return fmt.Errorf("--insecure beside TLS settings %w: it dials in cleartext, "+
				"so choose one", errkind.ErrNotValid)
		}
		if cfg.User == "" {
			cfg.User = InsecureUser
		}
		return nil

	case cfg.token != nil && certificate:
		return fmt.Errorf("a token beside a certificate %w: the hub knows an agent by one "+
			"credential, so choose one", errkind.ErrNotValid)

	case cfg.token != nil:
		if cfg.User != "" {
			return fmt.Errorf("user %q beside a token %w: the hub knows whose cameras these "+
				"are by the token, so name no account", cfg.User, errkind.ErrNotValid)
		}
		return nil

	case !certificate:
		return errNoCredential
	}

	switch {
	case cfg.TLS.Key == "":
		return fmt.Errorf("the certificate's key %w: give --tls-key beside --tls-cert",
			errkind.ErrNotFound)
	case cfg.TLS.Cert == "":
		return fmt.Errorf("the key's certificate %w: give --tls-cert beside --tls-key",
			errkind.ErrNotFound)
	}
	account, err := accountOf(cfg.TLS.Cert)
	if err != nil {
		return fmt.Errorf("certificate: %w", err)
	}
	if cfg.User != "" && cfg.User != account {
		return fmt.Errorf("user %q %w: the certificate is for %q, the only account the hub "+
			"knows this agent by", cfg.User, errkind.ErrNotValid, account)
	}
	cfg.User = account
	return nil
}

// accountOf reads the account a certificate is issued for: its one DNS name.
//
// One, because the proxy writes the account from the certificate's DNS names
// and a certificate with two would leave the choice to it. Whether the name is
// an account the hub accepts is the hub's to say.
func accountOf(path string) (string, error) {
	encoded, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	block, _ := pem.Decode(encoded)
	if block == nil || block.Type != "CERTIFICATE" {
		return "", fmt.Errorf("a PEM certificate first in the file %w", errkind.ErrNotFound)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", fmt.Errorf("parse: %w", err)
	}
	if len(cert.DNSNames) != 1 {
		return "", fmt.Errorf("%d DNS names %w: the account is exactly one",
			len(cert.DNSNames), errkind.ErrNotValid)
	}
	return cert.DNSNames[0], nil
}

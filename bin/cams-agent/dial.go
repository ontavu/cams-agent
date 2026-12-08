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
// upstreams share: TLS with the agent's certificate, or cleartext when asked for
// by name.
//
// The dial is shared, never a connection: each call returns a connection of its
// own, and the control stream and every upload keep theirs. Every stream on a
// connection shares its flow-control window, so a few uploads stalled by the
// hub's back pressure would otherwise freeze the control stream with them.
//
// The files are read here, once, so that a key that cannot be read stops the
// agent when it starts rather than failing every reconnection after it. Rotating
// the certificate takes a restart.
func newDialer(cfg TLSConfig, insecure bool) (upagent.Dialer, error) {
	if insecure {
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
	return func(ctx context.Context, endpoint string) (*grpc.ClientConn, error) {
		return utils.DialTLS(ctx, endpoint, creds, wire.DialOptions()...)
	}, nil
}

// resolveAccount settles which account the cameras are registered under, and
// refuses a transport that cannot carry it.
//
// Over TLS the hub knows the agent by its certificate and by nothing else: the
// proxy in front of the hub writes the certificate's account into every call,
// over whatever the agent sent, and the hub refuses a registration whose body
// names another. So the account is read from the certificate, and a user
// configured otherwise is refused here, at start-up, rather than by every
// registration afterwards.
func (cfg *AgentConfig) resolveAccount(insecure bool) error {
	if insecure {
		if cfg.TLS != (TLSConfig{}) {
			return fmt.Errorf("--insecure beside TLS settings %w: it dials in cleartext, "+
				"so choose one", errkind.ErrNotValid)
		}
		if cfg.User == "" {
			cfg.User = InsecureUser
		}
		return nil
	}

	if cfg.TLS.Cert == "" || cfg.TLS.Key == "" {
		return fmt.Errorf("a client certificate %w: the hub requires one; give --tls-cert and "+
			"--tls-key, or --insecure for a hub with no proxy in front of it", errkind.ErrNotFound)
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

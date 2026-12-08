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
	"crypto/tls"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ontavu/cams-agent/errkind"
	"github.com/ontavu/cams-go-utils/tlstest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/peer"
)

// agentPKI is the two authorities a hub's proxy has: one for the servers, one
// for the agents.
type agentPKI struct {
	dir              string
	servers, clients *tlstest.CA
}

func newAgentPKI(t *testing.T) agentPKI {
	t.Helper()
	return agentPKI{
		dir:     t.TempDir(),
		servers: tlstest.NewCA(t, "servers"),
		clients: tlstest.NewCA(t, "agents"),
	}
}

// agentFiles writes the authority of the servers and an agent certificate with
// the given DNS names, and returns the TLS settings that name them.
func (p agentPKI) agentFiles(t *testing.T, dnsNames ...string) TLSConfig {
	t.Helper()
	crt, key := tlstest.WriteKeyPair(t, p.dir, "agent", p.clients.Client(t, "device-1", dnsNames...))
	return TLSConfig{CA: p.servers.WriteCA(t, p.dir), Cert: crt, Key: key}
}

func TestLoadConfig_TheAccountIsTheCertificates(t *testing.T) {
	p := newAgentPKI(t)
	files := p.agentFiles(t, "sandbox")

	for _, tc := range []struct {
		name, user string
		wantErr    error
	}{
		{"no user given", "", nil},
		{"the same user given", "sandbox", nil},
		{"another user given", "plop", errkind.ErrNotValid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadConfig(agentFlags{user: tc.user, tls: files})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("loadConfig() = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				// Both accounts are named, so that the mistake can be seen.
				if !strings.Contains(err.Error(), `"plop"`) || !strings.Contains(err.Error(), `"sandbox"`) {
					t.Fatalf("the refusal names neither account: %v", err)
				}
				return
			}
			if cfg.User != "sandbox" {
				t.Fatalf("the account is %q, want the certificate's, sandbox", cfg.User)
			}
		})
	}
}

// The configuration file's tls section is read, and each flag replaces only its
// own field of it.
func TestLoadConfig_TLSFromTheFileAndTheFlags(t *testing.T) {
	p := newAgentPKI(t)
	files := p.agentFiles(t, "sandbox")
	path := filepath.Join(p.dir, "agent.json")
	body := `{"tls": {"ca": "` + files.CA + `", "cert": "` + files.Cert + `", "key": "` + files.Key +
		`", "server_name": "from-file"}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(agentFlags{config: path, tls: TLSConfig{ServerName: "from-flag"}})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	want := files
	want.ServerName = "from-flag"
	if cfg.TLS != want {
		t.Fatalf("tls = %+v, want %+v", cfg.TLS, want)
	}
}

// Without a certificate the agent does not start, and cleartext is only ever
// what --insecure asks for.
func TestLoadConfig_RefusesWhatCannotCarryTheAccount(t *testing.T) {
	p := newAgentPKI(t)
	files := p.agentFiles(t, "sandbox")

	for _, tc := range []struct {
		name  string
		flags agentFlags
		want  error
	}{
		{"nothing", agentFlags{}, errkind.ErrNotFound},
		{"a certificate with no key", agentFlags{tls: TLSConfig{Cert: files.Cert}}, errkind.ErrNotFound},
		{"a key with no certificate", agentFlags{tls: TLSConfig{Key: files.Key}}, errkind.ErrNotFound},
		{"--insecure beside a certificate", agentFlags{tls: files, insecure: true}, errkind.ErrNotValid},
		{"--insecure beside an authority", agentFlags{tls: TLSConfig{CA: files.CA}, insecure: true},
			errkind.ErrNotValid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadConfig(tc.flags); !errors.Is(err, tc.want) {
				t.Fatalf("loadConfig() = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestLoadConfig_InsecureKeepsItsDefaultUser(t *testing.T) {
	cfg, err := loadConfig(agentFlags{insecure: true})
	if err != nil || cfg.User != InsecureUser {
		t.Fatalf("loadConfig() = %q, %v, want %q", cfg.User, err, InsecureUser)
	}
	cfg, err = loadConfig(agentFlags{user: "someone", insecure: true})
	if err != nil || cfg.User != "someone" {
		t.Fatalf("loadConfig() = %q, %v, want someone", cfg.User, err)
	}
}

func TestAccountOf_RefusesAnAmbiguousCertificate(t *testing.T) {
	p := newAgentPKI(t)
	notPEM := filepath.Join(p.dir, "not.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	keyFirst := filepath.Join(p.dir, "key-first.pem")
	files := p.agentFiles(t, "sandbox")
	key, err := os.ReadFile(files.Key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFirst, key, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		path string
		want error
	}{
		{"no DNS name", p.agentFiles(t).Cert, errkind.ErrNotValid},
		{"two DNS names", p.agentFiles(t, "sandbox", "other").Cert, errkind.ErrNotValid},
		{"not PEM", notPEM, errkind.ErrNotFound},
		{"a key where the certificate is", keyFirst, errkind.ErrNotFound},
		{"no file", filepath.Join(p.dir, "absent.pem"), fs.ErrNotExist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if account, err := accountOf(tc.path); !errors.Is(err, tc.want) {
				t.Fatalf("accountOf() = %q, %v, want %v", account, err, tc.want)
			}
		})
	}
}

// The files are read when the dialer is built, so that a key that cannot be
// used stops the agent when it starts.
func TestNewDialer_ReadsTheFilesOnce(t *testing.T) {
	p := newAgentPKI(t)
	files := p.agentFiles(t, "sandbox")
	files.Key = filepath.Join(p.dir, "absent.key")
	if _, err := newDialer(files, false); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("newDialer() = %v, want the missing key reported", err)
	}
}

// The dial the two upstreams share presents the agent's certificate to a server
// that requires one, and checks the server's.
func TestNewDialer_PresentsTheAgentsCertificate(t *testing.T) {
	p := newAgentPKI(t)
	files := p.agentFiles(t, "sandbox")

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	seen := make(chan []string, 1)
	srv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(&tls.Config{
			Certificates: []tls.Certificate{p.servers.Server(t, "127.0.0.1")},
			ClientCAs:    p.clients.Pool(),
			ClientAuth:   tls.RequireAndVerifyClientCert,
			MinVersion:   tls.VersionTLS13,
		})),
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo,
			handler grpc.UnaryHandler) (any, error) {
			if pr, ok := peer.FromContext(ctx); ok {
				if info, ok := pr.AuthInfo.(credentials.TLSInfo); ok && len(info.State.VerifiedChains) > 0 {
					seen <- info.State.VerifiedChains[0][0].DNSNames
				}
			}
			return handler(ctx, req)
		}))
	healthpb.RegisterHealthServer(srv, health.NewServer())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		if err := <-served; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})

	dial, err := newDialer(files, false)
	if err != nil {
		t.Fatalf("newDialer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cnx, err := dial(ctx, lis.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() {
		if err := cnx.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	if _, err := healthpb.NewHealthClient(cnx).Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatalf("the call failed: %v", err)
	}
	select {
	case names := <-seen:
		if len(names) != 1 || names[0] != "sandbox" {
			t.Fatalf("the server saw DNS names %v, want [sandbox]", names)
		}
	default:
		t.Fatal("the server saw no client certificate")
	}
}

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
	"sync"
	"testing"
	"time"

	"github.com/ontavu/cams-api/pb"
	"github.com/ontavu/cams-go-utils/tlstest"
	"github.com/ontavu/cams-go-utils/utils"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const sampleToken = "eyJhbGciOiJFUzI1NiJ9.eyJzdWIiOiJvcGVyYXRvciJ9.c2ln"

// viewer is a hub's Viewer service that records what reached it, and answers
// with refuse when it is set.
type viewer struct {
	pb.UnimplementedViewerServer

	refuse error

	mu    sync.Mutex
	plays []*pb.PlayRequest
	auth  [][]string
}

func (v *viewer) Play(ctx context.Context, req *pb.PlayRequest) (*pb.None, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	md, _ := metadata.FromIncomingContext(ctx)
	v.plays = append(v.plays, req)
	v.auth = append(v.auth, md.Get("authorization"))
	if v.refuse != nil {
		return nil, v.refuse
	}
	return &pb.None{}, nil
}

func (v *viewer) seen() ([]*pb.PlayRequest, [][]string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.plays, v.auth
}

// hub serves v on a loopback port, over creds, and returns its address.
func hub(t *testing.T, creds credentials.TransportCredentials, v *viewer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(creds))
	pb.RegisterViewerServer(srv, v)
	served := make(chan error, 1)
	go func() { served <- srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		// A hub stopped before Serve began, since nothing dialled it, says so.
		if err := <-served; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("Serve: %v", err)
		}
	})
	return lis.Addr().String()
}

// tlsHub serves v over TLS with a certificate for 127.0.0.1, and returns its
// address and the path of the authority that signed it.
func tlsHub(t *testing.T, v *viewer) (addr, ca string) {
	t.Helper()
	authority := tlstest.NewCA(t, "hub")
	creds := credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{authority.Server(t, "127.0.0.1")},
		MinVersion:   tls.VersionTLS13,
	})
	return hub(t, creds, v), authority.WriteCA(t, t.TempDir())
}

func writeToken(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func play(t *testing.T, f hubFlags) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return hubPlay(ctx, f, "sandbox", "garage")
}

func TestHubPlay_SendsTheTokenOverTLS(t *testing.T) {
	for _, tc := range []struct {
		name  string
		file  string // the content of --token-file, when there is one
		env   string
		wants string
	}{
		{"from the file, as a login writes it", sampleToken + "\n", "", sampleToken},
		{"from the environment", "", sampleToken, sampleToken},
		{"the file before the environment", sampleToken, "other.token", sampleToken},
		{"none", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &viewer{}
			addr, ca := tlsHub(t, v)
			t.Setenv(envHubToken, tc.env)
			f := hubFlags{control: addr, tlsCA: ca}
			if tc.file != "" {
				f.tokenFile = writeToken(t, tc.file)
			}

			if err := play(t, f); err != nil {
				t.Fatalf("hubPlay: %v", err)
			}
			plays, auth := v.seen()
			if len(plays) != 1 || plays[0].GetId().GetUser() != "sandbox" ||
				plays[0].GetId().GetStream() != "garage" {
				t.Fatalf("the hub saw %v", plays)
			}
			switch {
			case tc.wants == "" && len(auth[0]) != 0:
				t.Fatalf("the hub saw authorization %q, and there was no token", auth[0])
			case tc.wants != "" && (len(auth[0]) != 1 || auth[0][0] != "Bearer "+tc.wants):
				t.Fatalf("the hub saw authorization %q, want the token", auth[0])
			}
		})
	}
}

// Every one of these fails before anything reaches the hub.
func TestHubPlay_RefusesBeforeDialling(t *testing.T) {
	v := &viewer{}
	addr := hub(t, insecure.NewCredentials(), v)
	_, ca := tlsHub(t, &viewer{})

	for _, tc := range []struct {
		name  string
		env   string
		flags hubFlags
		want  error
	}{
		{"a token from the environment with --insecure", sampleToken,
			hubFlags{control: addr, insecure: true}, errTokenOverCleartext},
		{"a token file with --insecure", "",
			hubFlags{control: addr, insecure: true, tokenFile: writeToken(t, sampleToken)},
			errTokenOverCleartext},
		{"an authority with --insecure", "",
			hubFlags{control: addr, insecure: true, tlsCA: ca}, errTLSWithInsecure},
		{"a token file that is not there", "",
			hubFlags{control: addr, tokenFile: filepath.Join(t.TempDir(), "absent")}, fs.ErrNotExist},
		{"an empty token file", "",
			hubFlags{control: addr, tokenFile: writeToken(t, "\n")}, utils.ErrNoToken},
		{"a token that is not one", "abc def",
			hubFlags{control: addr}, utils.ErrBadToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envHubToken, tc.env)
			err := play(t, tc.flags)
			if !errors.Is(err, tc.want) {
				t.Fatalf("hubPlay() = %v, want %v", err, tc.want)
			}
			if strings.Contains(err.Error(), sampleToken) {
				t.Fatalf("the error carries the token: %v", err)
			}
		})
	}
	if plays, _ := v.seen(); len(plays) != 0 {
		t.Fatalf("%d call(s) reached the hub", len(plays))
	}
}

// Cleartext works when asked for by name, against a hub with no proxy.
func TestHubPlay_Insecure(t *testing.T) {
	v := &viewer{}
	addr := hub(t, insecure.NewCredentials(), v)
	t.Setenv(envHubToken, "")
	if err := play(t, hubFlags{control: addr, insecure: true}); err != nil {
		t.Fatalf("hubPlay: %v", err)
	}
	if plays, _ := v.seen(); len(plays) != 1 {
		t.Fatalf("the hub saw %d call(s)", len(plays))
	}
}

// A hub whose certificate the given authority did not sign is never sent the
// token.
func TestHubPlay_RefusesAnotherHub(t *testing.T) {
	v := &viewer{}
	addr, _ := tlsHub(t, v)
	_, otherCA := tlsHub(t, &viewer{})
	t.Setenv(envHubToken, sampleToken)

	if err := play(t, hubFlags{control: addr, tlsCA: otherCA}); status.Code(err) != codes.Unavailable {
		t.Fatalf("hubPlay() = %v, want codes.Unavailable", err)
	}
	if plays, _ := v.seen(); len(plays) != 0 {
		t.Fatalf("%d call(s) reached the hub", len(plays))
	}
}

// The proxy's two refusals say which credential they are about.
func TestHubPlay_HintsAtWhatTheProxyRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		refuse error
		token  string
		want   string
	}{
		{"no token", status.Error(codes.Unauthenticated, "Jwt is missing"), "", envHubToken},
		{"a token refused", status.Error(codes.Unauthenticated, "Jwt is expired"), sampleToken, "expired"},
		{"a token without the role", status.Error(codes.PermissionDenied, "RBAC: access denied"),
			sampleToken, "roles"},
		{"the hub's own answer", status.Error(codes.NotFound, "agents not found"), sampleToken, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, ca := tlsHub(t, &viewer{refuse: tc.refuse})
			t.Setenv(envHubToken, tc.token)

			err := play(t, hubFlags{control: addr, tlsCA: ca})
			if status.Code(err) != status.Code(tc.refuse) {
				t.Fatalf("hubPlay() = %v, want the hub's code kept", err)
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("hubPlay() = %v, want a hint containing %q", err, tc.want)
			}
			if tc.want == "" && strings.Contains(err.Error(), "(the") {
				t.Fatalf("hubPlay() = %v, hints where it has nothing to say", err)
			}
		})
	}
}

// The default endpoint is the proxy's operator port, and the control plane's own
// under --insecure, where there is no proxy to route Viewer.
func TestHubFlags_Endpoint(t *testing.T) {
	for _, tc := range []struct {
		flags hubFlags
		want  string
	}{
		{hubFlags{}, defaultControlAddr},
		{hubFlags{insecure: true}, defaultInsecureControlAddr},
		{hubFlags{control: "hub.example:7001", insecure: true}, "hub.example:7001"},
	} {
		if got := tc.flags.endpoint(); got != tc.want {
			t.Errorf("endpoint() of %+v = %q, want %q", tc.flags, got, tc.want)
		}
	}
	if defaultControlAddr == defaultInsecureControlAddr {
		t.Fatal("the proxy's operator port is the agents' port")
	}
}

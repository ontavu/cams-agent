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
	"github.com/ontavu/cams-agent/mediabus"
	"github.com/ontavu/cams-api/pb"
	"github.com/ontavu/cams-api/wire"
	"github.com/ontavu/cams-go-utils/tlstest"
	"github.com/ontavu/cams-go-utils/utils"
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
	if _, err := newDialer(files, nil, false); !errors.Is(err, fs.ErrNotExist) {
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

	dial, err := newDialer(files, nil, false)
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

// sampleToken is shaped like what the hub issues an agent: opaque, and made of
// the characters RFC 6750 allows a bearer token.
const sampleToken = "cams-agent.4f9d2c1b7e3a.Zm9vYmFy_YmF6~/+"

// writeToken writes content as a token file and returns its path.
func writeToken(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The token is the default credential, and where it comes from follows the
// order every setting does: the file, then the environment, then the flags.
// With it the agent names no account.
func TestLoadConfig_TheTokenFromAFileOrTheEnvironment(t *testing.T) {
	fromFile := writeToken(t, sampleToken)
	fromFlag := writeToken(t, sampleToken)
	config := filepath.Join(t.TempDir(), "agent.json")
	if err := os.WriteFile(config, []byte(`{"token_file": "`+fromFile+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		env   string
		flags agentFlags
		want  string
	}{
		{"the configuration file", "", agentFlags{config: config}, fromFile},
		{"the environment", sampleToken, agentFlags{}, EnvAgentToken},
		{"the flag", "", agentFlags{tokenFile: fromFlag}, fromFlag},
		{"the environment over the file", sampleToken, agentFlags{config: config}, EnvAgentToken},
		{"the flag over the environment", sampleToken, agentFlags{tokenFile: fromFlag}, fromFlag},
		{"the flag over the file", "", agentFlags{config: config, tokenFile: fromFlag}, fromFlag},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvAgentToken, tc.env)
			cfg, err := loadConfig(tc.flags)
			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			if cfg.token == nil || cfg.tokenFrom != tc.want {
				t.Fatalf("the token came from %q (read: %v), want %q", cfg.tokenFrom, cfg.token != nil, tc.want)
			}
			if cfg.User != "" {
				t.Fatalf("the agent names account %q beside a token", cfg.User)
			}
		})
	}
}

// An empty variable is no token, as an empty CAMS_ONVIF_PASSWORD is no
// password: a compose file that passes the variable through, unset, leaves the
// agent to its other credential.
func TestLoadConfig_AnEmptyVariableIsNoToken(t *testing.T) {
	t.Setenv(EnvAgentToken, "")
	cfg, err := loadConfig(agentFlags{insecure: true})
	if err != nil || cfg.token != nil {
		t.Fatalf("loadConfig() read a token: %v, %v", cfg.token != nil, err)
	}
}

// A token that is empty once trimmed, or is not one, stops the agent at start,
// and the refusal does not repeat it.
func TestLoadConfig_RefusesWhatIsNoToken(t *testing.T) {
	for _, tc := range []struct {
		name        string
		file, env   string
		noFile      bool
		want        error
		mustNotSay  string
		wantInError string
	}{
		{name: "an empty file", file: "", want: utils.ErrNoToken},
		{name: "a file of whitespace", file: " \n\t\n", want: utils.ErrNoToken},
		{name: "a variable of whitespace", env: " \t", want: utils.ErrNoToken, wantInError: EnvAgentToken},
		{name: "not a token, in a file", file: "not a token\n", want: utils.ErrBadToken,
			mustNotSay: "not a token"},
		{name: "not a token, in the environment", env: "secret value", want: utils.ErrBadToken,
			mustNotSay: "secret"},
		{name: "a file too large to be one", file: strings.Repeat("a", maxTokenSize+1),
			want: errkind.ErrNotValid},
		{name: "no file", noFile: true, want: fs.ErrNotExist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvAgentToken, tc.env)
			var flags agentFlags
			switch {
			case tc.noFile:
				flags.tokenFile = filepath.Join(t.TempDir(), "absent")
			case tc.env == "":
				flags.tokenFile = writeToken(t, tc.file)
			}
			_, err := loadConfig(flags)
			if !errors.Is(err, tc.want) {
				t.Fatalf("loadConfig() = %v, want %v", err, tc.want)
			}
			if tc.mustNotSay != "" && strings.Contains(err.Error(), tc.mustNotSay) {
				t.Fatalf("the refusal repeats the token: %v", err)
			}
			if tc.wantInError != "" && !strings.Contains(err.Error(), tc.wantInError) {
				t.Fatalf("the refusal does not say where the token came from: %v", err)
			}
		})
	}
}

// A token goes with nothing that would contradict it or expose it: the hub
// knows an agent by one credential, and whose cameras they are by it.
func TestLoadConfig_RefusesATokenBesideAnythingElse(t *testing.T) {
	p := newAgentPKI(t)
	files := p.agentFiles(t, "sandbox")
	token := writeToken(t, sampleToken)
	config := filepath.Join(p.dir, "agent.json")
	if err := os.WriteFile(config, []byte(`{"user": "from-file"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		env   string
		flags agentFlags
		say   string
	}{
		{"a certificate", "", agentFlags{tokenFile: token, tls: files}, "choose one"},
		{"a certificate alone", "", agentFlags{tokenFile: token, tls: TLSConfig{Cert: files.Cert}}, "choose one"},
		{"a key alone", sampleToken, agentFlags{tls: TLSConfig{Key: files.Key}}, "choose one"},
		{"--insecure, from a file", "", agentFlags{tokenFile: token, insecure: true}, "cleartext"},
		{"--insecure, from the environment", sampleToken, agentFlags{insecure: true}, "cleartext"},
		{"a user given", "", agentFlags{tokenFile: token, user: "someone"}, `"someone"`},
		{"a user configured", sampleToken, agentFlags{config: config}, `"from-file"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvAgentToken, tc.env)
			_, err := loadConfig(tc.flags)
			if !errors.Is(err, errkind.ErrNotValid) {
				t.Fatalf("loadConfig() = %v, want %v", err, errkind.ErrNotValid)
			}
			if !strings.Contains(err.Error(), tc.say) {
				t.Fatalf("the refusal does not say %s: %v", tc.say, err)
			}
		})
	}

	// The authority and the name the hub is checked by are not a credential, and
	// go with a token.
	cfg, err := loadConfig(agentFlags{tokenFile: token, tls: TLSConfig{CA: files.CA, ServerName: "hub"}})
	if err != nil || cfg.token == nil {
		t.Fatalf("a token beside the hub's authority: %v", err)
	}
}

// Somebody installing an agent who gave it nothing is told how to get a token.
func TestLoadConfig_WithNoCredentialSaysHowToGetOne(t *testing.T) {
	_, err := loadConfig(agentFlags{})
	if !errors.Is(err, errkind.ErrNotFound) {
		t.Fatalf("loadConfig() = %v, want %v", err, errkind.ErrNotFound)
	}
	for _, want := range []string{"My agents", "cams-hub-cli agents add", "--token-file", EnvAgentToken} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q: %v", want, err)
		}
	}
}

// A token would travel in cleartext under --insecure; the dial refuses it as
// loadConfig does, whoever builds it.
func TestNewDialer_RefusesATokenInCleartext(t *testing.T) {
	token, err := utils.NewBearerToken(sampleToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newDialer(TLSConfig{}, token, true); !errors.Is(err, errkind.ErrNotValid) {
		t.Fatalf("newDialer() = %v, want %v", err, errkind.ErrNotValid)
	}
}

// The token goes as a bearer token on every call of the three services, each
// on a connection of its own as the agent makes them, over TLS that checks the
// hub, and with no certificate. The calls name no account.
func TestNewDialer_SendsTheTokenOnEveryCall(t *testing.T) {
	p := newAgentPKI(t)
	hub := &testHub{}
	addr := serveHub(t, hub, credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{p.servers.Server(t, "127.0.0.1")},
		// Asked for and not required, so that a certificate sent would be seen.
		ClientCAs:  p.clients.Pool(),
		ClientAuth: tls.VerifyClientCertIfGiven,
		MinVersion: tls.VersionTLS13,
	}))

	// As a file has it: the whitespace around the token is not sent.
	cfg, err := loadConfig(agentFlags{control: addr, tokenFile: writeToken(t, " "+sampleToken+"\n"),
		tls: TLSConfig{CA: p.servers.WriteCA(t, p.dir)}})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	dial, err := newDialer(cfg.TLS, cfg.token, false)
	if err != nil {
		t.Fatalf("newDialer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	connect := func() *grpc.ClientConn {
		t.Helper()
		cnx, err := dial(ctx, addr)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() {
			if err := cnx.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})
		return cnx
	}

	if _, err := pb.NewRegistrarClient(connect()).Register(ctx,
		&pb.RegisterRequest{Id: &pb.StreamId{Stream: "cam"}}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	control, err := pb.NewControllerClient(connect()).Control(ctx)
	if err != nil {
		t.Fatalf("Control: %v", err)
	}
	if _, err := control.Recv(); err != nil {
		t.Fatalf("Control, Recv: %v", err)
	}
	// The upload as the media sink opens it.
	sink := &grpcMediaSink{userID: cfg.User, camID: "cam", endpoint: addr, dial: dial}
	if err := sink.onFrame(ctx, mediabus.Frame{Type: mediabus.FrameSDP, Payload: []byte("v=0\r\n")}); err != nil {
		t.Fatalf("upload: %v", err)
	}
	if _, err := sink.upload.CloseAndRecv(); err != nil {
		t.Fatalf("upload, CloseAndRecv: %v", err)
	}
	sink.closeStream()

	calls, _ := hub.seen()
	if len(calls) != 3 {
		t.Fatalf("the hub saw %d calls, want 3", len(calls))
	}
	for _, call := range calls {
		if got := call.md.Get("authorization"); len(got) != 1 || got[0] != "Bearer "+sampleToken {
			t.Errorf("%s carried authorization %q", call.method, got)
		}
		if call.certificate {
			t.Errorf("%s came with a certificate beside the token", call.method)
		}
		if got, named := call.md[wire.KeyUser]; named {
			t.Errorf("%s named account %q", call.method, got)
		}
	}
}

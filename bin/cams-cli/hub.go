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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/ontavu/cams-api/pb"
	"github.com/ontavu/cams-api/wire"
	"github.com/ontavu/cams-go-utils/utils"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// envHubToken is where the operator's access token comes from when no
// --token-file names one. Never a flag value: a token on a command line is
// visible in ps to every user of the machine, and lands in the shell history.
const envHubToken = "CAMS_HUB_TOKEN"

// What hubPlay refuses before it dials.
var (
	errTokenOverCleartext = errors.New("--insecure dials in cleartext, and a token would be sent in it")
	errTLSWithInsecure    = errors.New("--insecure beside TLS settings: it dials in cleartext, " +
		"so choose one")
	errTwoTokens = errors.New("--token-file beside --login-file: choose one")
)

// hubFlags is how cams-cli reaches the hub's control endpoint, and who it says
// it is there.
type hubFlags struct {
	control string

	// tlsCA and tlsServerName check the hub's certificate. The operator proves
	// who they are with a token, not with a certificate.
	tlsCA         string
	tlsServerName string

	// tokenFile holds a bare access token, and loginFile what `hub login`
	// kept. With neither, the token is envHubToken's, and with no such
	// variable the login kept where `hub login` keeps one by default.
	tokenFile string
	loginFile string

	insecure bool
}

// token is the operator's access token: --token-file's or --login-file's, else
// envHubToken's, else that of the login `hub login` kept, if there is one. A
// login is refreshed first when its token is about to expire. Nil, with no
// error, means there is none. refused is what to say if the hub refuses it.
//
// Under --insecure no token is read, and one given is refused by its name; the
// login kept by default is for a hub behind a proxy, and is not looked at.
func (f *hubFlags) token(ctx context.Context, getenv func(string) string) (token *utils.BearerToken, refused string, err error) {
	if f.tokenFile != "" && f.loginFile != "" {
		return nil, "", errTwoTokens
	}
	if f.insecure {
		switch {
		case f.tokenFile != "":
			return nil, "", fmt.Errorf("--token-file beside --insecure: %w", errTokenOverCleartext)
		case f.loginFile != "":
			return nil, "", fmt.Errorf("--login-file beside --insecure: %w", errTokenOverCleartext)
		case getenv(envHubToken) != "":
			return nil, "", fmt.Errorf("%s is set beside --insecure: %w; unset it", envHubToken, errTokenOverCleartext)
		}
		return nil, "", nil
	}

	switch {
	case f.tokenFile != "":
		encoded, err := os.ReadFile(f.tokenFile)
		if err != nil {
			return nil, "", fmt.Errorf("token file: %w", err)
		}
		token, err := utils.NewBearerToken(string(encoded))
		if err != nil {
			if strings.HasPrefix(strings.TrimSpace(string(encoded)), "{") {
				return nil, "", fmt.Errorf("token file %s: a login, not a token: give it as --login-file", f.tokenFile)
			}
			return nil, "", fmt.Errorf("token file %s: %w", f.tokenFile, err)
		}
		return token, "the token in --token-file may have expired", nil
	case f.loginFile != "":
		token, refused, err := loginToken(ctx, f.loginFile, getenv)
		if errors.Is(err, errNotALogin) {
			return nil, "", fmt.Errorf("%w: a bare token is given as --token-file", err)
		}
		return token, refused, err
	case getenv(envHubToken) != "":
		token, err := utils.NewBearerToken(getenv(envHubToken))
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", envHubToken, err)
		}
		return token, fmt.Sprintf("the token in %s may have expired; unset it to send the login "+
			"cams-cli hub login keeps", envHubToken), nil
	}
	path := defaultLoginFile(getenv)
	if path == "" {
		return nil, "", nil
	}
	// No login kept is no token; a login that fails is an error, whatever it
	// failed on.
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, "", nil
	}
	return loginToken(ctx, path, getenv)
}

// loginToken is the token of the login kept in path, refreshed if need be.
func loginToken(ctx context.Context, path string, getenv func(string) string) (*utils.BearerToken, string, error) {
	again := relogin(path, getenv)
	token, err := refreshedLogin(ctx, path, again, time.Now)
	if err != nil {
		return nil, "", err
	}
	return token, fmt.Sprintf("the token of the login in %s may have been revoked; %s logs in again",
		path, again), nil
}

// endpoint is where the operator reaches the hub: --control, else the default of
// the transport.
func (f *hubFlags) endpoint() string {
	switch {
	case f.control != "":
		return f.control
	case f.insecure:
		return defaultInsecureControlAddr
	default:
		return defaultControlAddr
	}
}

// dial reaches the hub over TLS, with the token on every call when there is one,
// or in cleartext when --insecure asks for it by name.
func (f *hubFlags) dial(ctx context.Context, token *utils.BearerToken) (*grpc.ClientConn, error) {
	if f.insecure {
		if f.tlsCA != "" || f.tlsServerName != "" {
			return nil, errTLSWithInsecure
		}
		if token != nil {
			return nil, errTokenOverCleartext
		}
		return utils.DialInsecure(ctx, f.endpoint(), wire.DialOptions()...)
	}

	client := utils.ClientConfig{PathCA: f.tlsCA, ServerName: f.tlsServerName}
	creds, err := client.Credentials()
	if err != nil {
		return nil, fmt.Errorf("TLS: %w", err)
	}
	opts := wire.DialOptions()
	if token != nil {
		opts = append(opts, grpc.WithPerRPCCredentials(token))
	}
	return utils.DialTLS(ctx, f.endpoint(), creds, opts...)
}

func hubPlay(ctx context.Context, f hubFlags, userID, streamID string) error {
	token, refused, err := f.token(ctx, os.Getenv)
	if err != nil {
		return err
	}
	cnx, err := f.dial(ctx, token)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer cnx.Close()

	client := pb.NewViewerClient(cnx)
	_, err = client.Play(ctx, &pb.PlayRequest{
		Id: &pb.StreamId{User: userID, Stream: streamID},
	})
	if err != nil {
		return fmt.Errorf("play: %w%s", err, refusalHint(err, refused))
	}
	return nil
}

// refusalHint says what the two refusals of the proxy in front of the hub mean,
// since neither status says which credential it is about. refused is what to
// say of the token sent, and empty when none was.
func refusalHint(err error, refused string) string {
	switch status.Code(err) {
	case codes.Unauthenticated:
		if refused != "" {
			return " (the hub refused it: " + refused + ")"
		}
		return fmt.Sprintf(" (the hub requires a token: log in with cams-cli hub login, "+
			"or give --token-file or %s)", envHubToken)
	case codes.PermissionDenied:
		return " (the token's roles do not allow asking for a stream: " +
			"operator, user, moderator and admin do)"
	default:
		return ""
	}
}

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
	"os"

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
	errTokenOverCleartext = errors.New("a token with --insecure would be sent in cleartext: " +
		"--insecure takes no token")
	errTLSWithInsecure = errors.New("--insecure beside TLS settings: it dials in cleartext, " +
		"so choose one")
)

// hubFlags is how cams-cli reaches the hub's control endpoint, and who it says
// it is there.
type hubFlags struct {
	control string

	// tlsCA and tlsServerName check the hub's certificate. The operator proves
	// who they are with a token, not with a certificate.
	tlsCA         string
	tlsServerName string

	// tokenFile holds the access token; empty means envHubToken, and an empty
	// variable means no token at all.
	tokenFile string

	insecure bool
}

// token reads the operator's token, from the file the flags name or else from
// the environment. Nil, with no error, means there is none.
func (f *hubFlags) token(getenv func(string) string) (*utils.BearerToken, error) {
	raw, from := getenv(envHubToken), envHubToken
	if f.tokenFile != "" {
		encoded, err := os.ReadFile(f.tokenFile)
		if err != nil {
			return nil, fmt.Errorf("token file: %w", err)
		}
		raw, from = string(encoded), "the token file"
	} else if raw == "" {
		return nil, nil
	}
	token, err := utils.NewBearerToken(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", from, err)
	}
	return token, nil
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
	token, err := f.token(os.Getenv)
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
		return fmt.Errorf("play: %w%s", err, refusalHint(err, token != nil))
	}
	return nil
}

// refusalHint says what the two refusals of the proxy in front of the hub mean,
// since neither status says which credential it is about.
func refusalHint(err error, hadToken bool) string {
	switch status.Code(err) {
	case codes.Unauthenticated:
		if hadToken {
			return " (the hub refused the token: it may have expired)"
		}
		return fmt.Sprintf(" (the hub requires a token: give --token-file, or %s)", envHubToken)
	case codes.PermissionDenied:
		return " (the token's roles do not allow asking for a stream)"
	default:
		return ""
	}
}

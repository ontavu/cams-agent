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

package upagent

import (
	"context"
	"time"

	"github.com/ontavu/cams-api/wire"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// Dialer opens a connection to the hub. It is the binary's to build, because it
// carries the credential -- the agent's token or its certificate, the authority
// the hub's must chain to -- and this package knows nothing of any of them.
type Dialer func(ctx context.Context, endpoint string) (*grpc.ClientConn, error)

// WithAccount tags an outgoing call with the account the agent names, when it
// names one: with a certificate, or under --insecure.
//
// With a token it names none, and the call carries no user at all, not an empty
// one: the proxy in front of the hub writes the person the agent acts for into
// every call, and an empty value would be a claim of the agent's own.
func WithAccount(ctx context.Context, account string) context.Context {
	if account == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, wire.KeyUser, account)
}

// Defaults applied when a period is left at zero.
const (
	DefaultRegisterPeriod = 30 * time.Second

	// DefaultRetryPeriod is how long to wait between two attempts at the hub.
	// It exists to keep a refused connection from becoming a busy loop.
	DefaultRetryPeriod = time.Second

	// DefaultRequestTimeout bounds one unary call to the hub.
	DefaultRequestTimeout = 30 * time.Second

	// MaxRefusedRetry bounds the wait after the hub refused the agent's
	// credential. Each refusal in a row doubles the retry period up to it, so
	// that an agent whose token was revoked asks every few minutes rather than
	// every second.
	MaxRefusedRetry = 5 * time.Minute
)

// Config is what the upstream agent needs to run. It carries no serialisation
// tags on purpose: the on-disk format belongs to the binary, which maps its own
// configuration onto this.
type Config struct {
	// User identifies the account the local streams belong to, when the agent
	// names one: the DNS name of its certificate, or what --insecure was given.
	// It then travels as gRPC metadata on every call, and inside each
	// registration, where the hub requires it to agree with the account it knows
	// the agent by.
	//
	// With a token it is empty, and the agent names no account anywhere: the
	// hub knows whose cameras they are by the token.
	User string

	// ControlAddress is the hub's control plane, as host:port.
	ControlAddress string

	// Dial reaches ControlAddress. Required: New refuses a Config without one,
	// so that no zero value means cleartext.
	Dial Dialer

	// RegisterPeriod is how often the local streams are announced again.
	RegisterPeriod time.Duration

	// RetryPeriod is how long to pause between two connection attempts.
	RetryPeriod time.Duration

	// RequestTimeout bounds one unary call to the hub, so that a hub which
	// accepts TCP and then says nothing cannot park the registration loop.
	//
	// It deliberately does not apply to the control stream or to a media
	// upload: those are long-lived by design, and a deadline on them would cut
	// a healthy connection. Their liveness comes from the gRPC keepalive
	// wire.DialOptions gives the dial.
	RequestTimeout time.Duration
}

func (cfg *Config) registerPeriod() time.Duration {
	if cfg.RegisterPeriod > 0 {
		return cfg.RegisterPeriod
	}
	return DefaultRegisterPeriod
}

func (cfg *Config) retryPeriod() time.Duration {
	if cfg.RetryPeriod > 0 {
		return cfg.RetryPeriod
	}
	return DefaultRetryPeriod
}

// refusedRetry is the wait after the hub refused the agent's credential
// refusals times in a row: the retry period, doubled at each refusal after the
// first, up to MaxRefusedRetry.
func (cfg *Config) refusedRetry(refusals uint32) time.Duration {
	base := cfg.retryPeriod()
	if base >= MaxRefusedRetry {
		return base
	}
	wait := base
	for i := uint32(1); i < refusals && wait < MaxRefusedRetry; i++ {
		wait *= 2
	}
	return min(wait, MaxRefusedRetry)
}

func (cfg *Config) requestTimeout() time.Duration {
	if cfg.RequestTimeout > 0 {
		return cfg.RequestTimeout
	}
	return DefaultRequestTimeout
}

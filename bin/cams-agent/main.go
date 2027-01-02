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
	"fmt"
	"os/signal"
	"syscall"

	"github.com/ontavu/cams-agent/camagent"
	"github.com/ontavu/cams-agent/camctrl"
	"github.com/ontavu/cams-agent/lanagent"
	"github.com/ontavu/cams-agent/lanctrl"
	"github.com/ontavu/cams-agent/upagent"
	"github.com/ontavu/cams-agent/upctrl"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/go-swarm"
	"github.com/ontavu/onvif/v2/networking"
	"github.com/ontavu/onvif/v2/sdk"
	"github.com/rs/zerolog"
	"github.com/spf13/cobra"
)

func main() {
	var flagSpeed bool
	var flags agentFlags

	cmd := &cobra.Command{
		Use:   "cams-agent",
		Short: "Cams Agent",
		Long:  "LAN agent for OnVif cameras",
		//Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			zerolog.SetGlobalLevel(zerolog.TraceLevel)

			cfg, err := loadConfig(flags)
			if err != nil {
				return err
			}
			dial, err := newDialer(cfg.TLS, cfg.token, flags.insecure)
			if err != nil {
				return err
			}
			if flagSpeed {
				cfg.RegisterPeriod = 1
				cfg.CheckPeriod = 1
			}
			if flags.insecure {
				utils.Logger.Warn().Str("account", cfg.User).
					Msg("cleartext to the hub: any account can be claimed, and every packet read on the way")
			}
			ctx, cancel := signal.NotifyContext(
				context.Background(), syscall.SIGTERM, syscall.SIGINT)
			defer cancel()

			return runAgent(ctx, cfg, dial)
		},
	}

	// Not the LAN rescan: this used to set ScanPeriod to zero as well, which
	// reads as "as fast as possible" and means the opposite -- lanagent treats
	// a period of zero as unset and puts its own default back. The first scan
	// runs at start-up either way, so what makes a camera appear quickly is the
	// one-second registration and not the rescan.
	cmd.Flags().BoolVarP(&flagSpeed, "speed", "s", false,
		"TEST: one-second registration and check loops; the LAN rescan is unaffected")

	// The settings a deployment cannot avoid varying. Everything else the agent
	// has -- the interface patterns, the statically configured cameras, the
	// three periods -- is a line in the configuration file, because a flag per
	// field is a command line nobody can read and this process has fifteen.
	cmd.Flags().StringVarP(&flags.config, "config", "f", "",
		"JSON configuration file; every field it omits keeps its default")
	cmd.Flags().StringVarP(&flags.user, "user", "u", "",
		"the account these cameras are registered under, with --insecure; with a certificate "+
			"it can only repeat the certificate's, and with a token it is refused")
	cmd.Flags().StringVar(&flags.control, "control", "",
		"the hub's endpoint for agents, host:port: the registrations, the Play/Stop commands, "+
			"and the uploads unless --media names another (default "+DefaultControlAddr+")")
	cmd.Flags().StringVar(&flags.media, "media", "",
		"the hub's endpoint for the uploads, host:port (default the --control address; "+
			DefaultInsecureMediaAddr+" with --insecure, where the hub has no proxy)")

	// Paths, never the content: a token or a key on a command line is visible
	// in ps.
	cmd.Flags().StringVar(&flags.tokenFile, "token-file", "",
		"file holding the token the hub issued this agent, which you get by adding it on the "+
			"hub's page, under My agents, or with 'cams-hub-cli agents add'; "+
			EnvAgentToken+" gives the token itself instead")
	cmd.Flags().StringVar(&flags.tls.CA, "tls-ca", "",
		"PEM file of the authority the hub's certificate must chain to; the system's when empty")
	cmd.Flags().StringVar(&flags.tls.Cert, "tls-cert", "",
		"PEM file of this agent's certificate, in place of a token: one the hub signed, "+
			"from a request made with the agent's own key")
	cmd.Flags().StringVar(&flags.tls.Key, "tls-key", "",
		"PEM file of the private key of --tls-cert")
	cmd.Flags().StringVar(&flags.tls.ServerName, "tls-server-name", "",
		"the name the hub's certificate must carry, when it is not the endpoints' host")
	cmd.Flags().BoolVar(&flags.insecure, "insecure", false,
		"dial the hub in cleartext, with no token and no certificate: only for a hub with no "+
			"proxy in front of it, on a network you trust")

	if err := cmd.Execute(); err != nil {
		utils.Logger.Fatal().Err(err).Str("action", "aborting").Msg("agent")
	} else {
		utils.Logger.Info().Str("action", "Exiting").Msg("agent")
	}
}

// agentFlags is what the command line says. An empty string is a flag that was
// not given, and changes nothing.
type agentFlags struct {
	config, user, control, media, tokenFile string
	tls                                     TLSConfig
	insecure                                bool
}

// loadConfig resolves the configuration from the four places it can come from,
// in the order a deployment expects: the compiled-in defaults, then the file,
// then the environment, then the flags. Later wins, and the two that carry a
// credential -- the environment and the file -- are the two a command line does
// not expose.
//
// The credential is settled last, once every source has spoken: see
// resolveCredential, which reads the token and settles the account.
// --insecure is a flag and nothing else, so that cleartext is always asked for
// on the command line, where it can be seen.
func loadConfig(flags agentFlags) (AgentConfig, error) {
	cfg := DefaultConfig()

	if flags.config != "" {
		if err := cfg.LoadFile(flags.config); err != nil {
			return cfg, fmt.Errorf("config %q: %w", flags.config, err)
		}
	}

	cfg.LoadEnv()

	if flags.user != "" {
		cfg.User = flags.user
	}
	if flags.control != "" {
		cfg.UpstreamControl.Address = flags.control
	}
	if flags.media != "" {
		cfg.UpstreamMedia.Address = flags.media
	}
	if flags.tokenFile != "" {
		cfg.TokenFile, cfg.tokenInEnv = flags.tokenFile, false
	}
	for _, f := range []struct {
		to   *string
		from string
	}{
		{&cfg.TLS.CA, flags.tls.CA},
		{&cfg.TLS.Cert, flags.tls.Cert},
		{&cfg.TLS.Key, flags.tls.Key},
		{&cfg.TLS.ServerName, flags.tls.ServerName},
	} {
		if f.from != "" {
			*f.to = f.from
		}
	}

	// Through the proxy the two upstreams are one address, which routes each call
	// by its service. Without it they are two processes, and not
	// interchangeable -- the control plane answers MediaUpload with
	// Unimplemented -- so an agent pointed at one address for both would upload
	// nothing and say nothing about why.
	switch {
	case cfg.UpstreamMedia.Address != "":
	case flags.insecure:
		cfg.UpstreamMedia.Address = DefaultInsecureMediaAddr
	default:
		cfg.UpstreamMedia.Address = cfg.UpstreamControl.Address
	}
	if flags.insecure && cfg.UpstreamControl.Address == cfg.UpstreamMedia.Address {
		return cfg, fmt.Errorf(
			"control and media are the same address (%s); with --insecure there is no proxy, "+
				"and they are two processes",
			cfg.UpstreamControl.Address)
	}

	if err := cfg.resolveListener(); err != nil {
		return cfg, err
	}
	if err := cfg.resolveCredential(flags.insecure); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// camBusURL and camMediaURL are the bus endpoints of one camera: the first
// carries its commands, the second its media. The inproc registry is
// process-global and matched on exact equality, so the names are kept under a
// prefix of ours.
func camBusURL(camID string) string   { return "inproc://cams/control/" + camID }
func camMediaURL(camID string) string { return "inproc://cams/media/" + camID }

// cameraBundle is one camera as the LAN agent sees it: the agent that captures
// the media and the upstream that forwards it, started and stopped together.
//
// The two halves are paired here because the LAN agent owns cameras, not media
// upstreams, and neither half is useful without the other.
type cameraBundle struct {
	agent *camagent.Agent
	sink  *grpcMediaSink

	// upstream is what the agent tells the hub of a motion, and of what is
	// heard, through. Nil unless the configuration has either.
	upstream *upctrl.Client
}

// Run serves both halves and returns when either is done. An ensemble rather
// than a swarm: a camera whose upstream has stopped has nowhere to push, and an
// upstream whose camera has exited has nothing to forward.
func (b *cameraBundle) Run(ctx context.Context) {
	defer func() {
		if err := b.closeUpstream(); err != nil {
			utils.Logger.Warn().Err(err).Str("cam", b.agent.ID()).Msg("camera close")
		}
	}()
	swarm.EnsembleRun(ctx, b.sink.Run, b.agent.Run)
}

func (b *cameraBundle) closeUpstream() error {
	if b.upstream == nil {
		return nil
	}
	if err := b.upstream.Close(); err != nil {
		return fmt.Errorf("upstream controller: %w", err)
	}
	return nil
}

// Close releases all of it. It is what the LAN agent calls for a camera it
// built and then decided not to start.
func (b *cameraBundle) Close() error {
	// Each is attempted whatever the one before says, since each holds an
	// endpoint that would otherwise leak.
	agentErr := b.agent.Close()
	sinkErr := b.sink.Close()
	upstreamErr := b.closeUpstream()
	if agentErr != nil {
		return fmt.Errorf("camera agent: %w", agentErr)
	}
	if sinkErr != nil {
		return fmt.Errorf("media sink: %w", sinkErr)
	}
	return upstreamErr
}

// newCameraFactory is the only place in the process that knows how a camera is
// assembled. Handing this closure to the LAN agent is what keeps camagent out
// of every other package.
func newCameraFactory(cfg AgentConfig, dial upagent.Dialer) lanagent.CameraFactory {
	return func(camID string, appliance sdk.Appliance, auth networking.ClientAuth) (camctrl.CameraController, lanagent.CameraAgent, error) {
		busURL := camBusURL(camID)
		mediaURL := camMediaURL(camID)

		// The media upstream binds first: it is the passive side, and the
		// camera dials it once it has a stream to push.
		sink, err := NewGrpcMediaSink(cfg.User, camID, cfg.UpstreamMedia.Address, dial, mediaURL)
		if err != nil {
			return nil, nil, fmt.Errorf("media sink: %w", err)
		}

		options := []camagent.Option{
			camagent.WithKey(camID), camagent.WithCredentials(auth.Username, auth.Password),
		}

		// Dialled here and not handed in: the upstream agent is built after the
		// LAN agent this factory is given to, and is bound by the time a camera
		// is learned.
		var upstream *upctrl.Client
		if cfg.RecordMotion || cfg.hearing != nil {
			if upstream, err = upctrl.New(upBusURL); err != nil {
				if cerr := sink.Close(); cerr != nil {
					utils.Logger.Warn().Err(cerr).Str("cam", camID).Msg("media sink close")
				}
				return nil, nil, fmt.Errorf("upstream controller: %w", err)
			}
			if cfg.RecordMotion {
				options = append(options, camagent.WithMotion(camagent.EventsFromSDK(appliance), upstream))
			}
			if cfg.hearing != nil {
				options = append(options, camagent.WithSound(cfg.hearing, cfg.Language, upstream))
			}
		}

		// The agent binds too, so the controller below can dial right away. The
		// credentials are the device's, which for a configured camera may not be
		// the agent's.
		agent, err := camagent.New(camagent.FromSDK(appliance), busURL, mediaURL, options...)
		if err != nil {
			if cerr := sink.Close(); cerr != nil {
				utils.Logger.Warn().Err(cerr).Str("cam", camID).Msg("media sink close")
			}
			if upstream != nil {
				if cerr := upstream.Close(); cerr != nil {
					utils.Logger.Warn().Err(cerr).Str("cam", camID).Msg("upstream controller close")
				}
			}
			return nil, nil, fmt.Errorf("camera agent: %w", err)
		}

		bundle := &cameraBundle{agent: agent, sink: sink, upstream: upstream}

		ctl, err := camctrl.New(camID, busURL)
		if err != nil {
			if cerr := bundle.Close(); cerr != nil {
				utils.Logger.Warn().Err(cerr).Str("cam", camID).Msg("camera close")
			}
			return nil, nil, fmt.Errorf("camera controller: %w", err)
		}

		return ctl, bundle, nil
	}
}

// lanBusURL is the bus endpoint of the LAN agent. The inproc registry is
// process-global and matched on exact equality, so the names are kept under a
// prefix of ours.
const (
	lanBusURL = "inproc://cams/lan"
	upBusURL  = "inproc://cams/upstream"
)

func runAgent(ctx context.Context, cfg AgentConfig, dial upagent.Dialer) error {
	// The LAN agent binds its endpoint here, so the controller below can dial
	// it before anything is scheduled.
	lan, err := lanagent.New(cfg.lan(), newCameraFactory(cfg, dial), lanBusURL)
	if err != nil {
		return fmt.Errorf("lan agent: %w", err)
	}

	lanCli, err := lanctrl.New(lanBusURL)
	if err != nil {
		if cerr := lan.Close(); cerr != nil {
			utils.Logger.Warn().Err(cerr).Msg("lan agent close")
		}
		return fmt.Errorf("lan controller: %w", err)
	}
	defer func() {
		if cerr := lanCli.Close(); cerr != nil {
			utils.Logger.Warn().Err(cerr).Msg("lan controller close")
		}
	}()

	// The upstream agent reaches the LAN through its controller and knows
	// nothing else about it.
	upstream, err := upagent.New(cfg.upstream(dial), lanCli, upBusURL)
	if err != nil {
		return fmt.Errorf("upstream agent: %w", err)
	}

	// Which credential, and where the token came from when it is one: the
	// environment beats the configuration file, and a flag beats both. Never
	// the token itself.
	start := utils.Logger.Info().Str("action", "starting")
	if cfg.token != nil {
		start = start.Str("credential", "token").Str("token_from", cfg.tokenFrom)
	} else {
		start = start.Str("account", cfg.User)
	}
	start.Msg("agent")

	swarm.EnsembleRun(ctx, upstream.Run, lan.Run)

	return nil
}

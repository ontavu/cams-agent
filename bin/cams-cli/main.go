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
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

// The hub's endpoint for an operator when --control is not given, on this
// machine: the operator's port of the proxy in front of the hub, which serves
// Viewer and nothing else. Under --insecure the hub has no proxy, and Viewer is
// served by the control plane itself, on the port the agents use.
const (
	defaultControlAddr         = "127.0.0.1:6001"
	defaultInsecureControlAddr = "127.0.0.1:6000"
)

// loginFileHelp is where a login is kept by default, as the help says it: the
// path itself when it can be known.
func loginFileHelp() string {
	if path := defaultLoginFile(os.Getenv); path != "" {
		return path
	}
	return "$" + envStateHome + "/cams/hub-login.json"
}

func main() {
	ctx, cancel := signal.NotifyContext(
		context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	cmd := &cobra.Command{
		Use:   "cams-cli",
		Short: "Cams command Line Interface",
		Long:  "CLI Client for Cams services",
	}

	cmdHub := &cobra.Command{
		Use:   "hub",
		Short: "Commands targeting the hub",
		// Runnable, so that a word that is no subcommand is refused rather than
		// answered with the help and a success.
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}

	var hub hubFlags
	cmdHubPlay := &cobra.Command{
		Use:   "play <user> <camera>",
		Short: "Ask the hub to have an agent upload a camera's stream",
		Long: "Ask the hub, through its Viewer service, to have the agent of <user> upload the " +
			"stream of <camera>: the identifier the camera is registered under, which " +
			"cams-agent logs as the key of each device it adds. Nothing is downloaded here.\n\n" +
			"The hub is reached over TLS, and the operator's access token is sent with the call: " +
			"--token-file's or --login-file's, which cannot be given together; else " +
			envHubToken + "'s; else that of the login cams-cli hub login kept, in " +
			loginFileHelp() + ". A login is refreshed when its token is about to expire.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			// The command line was good: what fails now is not its usage.
			cmd.SilenceUsage = true
			return hubPlay(ctx, hub, args[0], args[1])
		},
	}
	cmdHubPlay.Flags().StringVar(&hub.control, "control", "",
		"the hub's endpoint for an operator, host:port (default "+defaultControlAddr+
			"; "+defaultInsecureControlAddr+" with --insecure, where the hub has no proxy)")
	cmdHubPlay.Flags().StringVar(&hub.tlsCA, "tls-ca", "",
		"PEM file of the authority the hub's certificate must chain to; the system's when empty")
	cmdHubPlay.Flags().StringVar(&hub.tlsServerName, "tls-server-name", "",
		"the name the hub's certificate must carry, when it is not the endpoint's host")
	cmdHubPlay.Flags().StringVar(&hub.tokenFile, "token-file", "",
		"file holding a bare access token")
	cmdHubPlay.Flags().StringVar(&hub.loginFile, "login-file", "",
		"file holding a login that cams-cli hub login kept; without it, "+envHubToken+
			" when it is set, else "+loginFileHelp())
	cmdHubPlay.Flags().BoolVar(&hub.insecure, "insecure", false,
		"dial the hub in cleartext, with no token: only for a hub with no proxy in front of it")

	var login loginFlags
	cmdHubLogin := &cobra.Command{
		Use:   "login",
		Short: "Log in at the identity provider, and keep the login for hub play",
		Long: "Log the operator in at the identity provider whose tokens the hub's proxy " +
			"accepts, by the device flow of RFC 8628: it shows a page to open, in any browser " +
			"on any machine, and a code to check there, and waits until the login is " +
			"confirmed. The login is kept in --login-file, readable by its owner alone, with " +
			"the authority --tls-ca held, and hub play sends its access token, refreshing it " +
			"when it is about to expire; no token is ever printed. Where the login is to be " +
			"kept is checked before any code is shown.\n\n" +
			"Given neither --issuer nor --client-id, it logs in again where the login it " +
			"kept did.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return hubLogin(ctx, login)
		},
	}
	cmdHubLogin.Flags().StringVar(&login.issuer, "issuer", "",
		"the identity provider's issuer, an https URL")
	cmdHubLogin.Flags().StringVar(&login.clientID, "client-id", "",
		"the id of cams-cli's client at the identity provider")
	cmdHubLogin.Flags().StringVar(&login.tlsCA, "tls-ca", "",
		"PEM file of the authority the identity provider's certificate must chain to; the system's when empty")
	cmdHubLogin.Flags().StringVar(&login.loginFile, "login-file", "",
		"file to keep the login in (default "+loginFileHelp()+")")

	cmdCam := &cobra.Command{
		Use:   "cam",
		Short: "Commands targeting a camera",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}

	var camInterface string
	cmdCamPlay := &cobra.Command{
		Use:   "play <host[:port]>",
		Short: fmt.Sprintf("Record %v of a camera into a capture archive, with no hub", captureDuration),
		Long: fmt.Sprintf("Find the camera at <host[:port]> by WS-Discovery and record %v of its "+
			"stream into a capture archive in the temporary directory, whose path is logged. "+
			"The address is the one the camera advertises, exactly: cams-agent logs it as the "+
			"endpoint of each device it adds. The ONVIF credentials come from %s, admin by "+
			"default, and %s, which is required.",
			captureDuration, envCamUser, envCamPassword),
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			return camPlay(ctx, args[0], camInterface)
		},
	}
	cmdCamPlay.Flags().StringVar(&camInterface, "interface", "",
		"which network interface to send the discovery probe on; empty probes them all")

	cmdCam.AddCommand(cmdCamPlay)
	cmdHub.AddCommand(cmdHubLogin, cmdHubPlay)
	cmd.AddCommand(cmdHub, cmdCam)

	// cobra prints the error, once, as text: with the usage when the command
	// line is wrong, and alone when what it asked for failed.
	if err := cmd.Execute(); err != nil {
		cancel()
		os.Exit(1)
	}
}

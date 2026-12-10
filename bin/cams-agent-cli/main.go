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

func main() {
	ctx, cancel := signal.NotifyContext(
		context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	cmd := &cobra.Command{
		Use:   "cams-agent-cli",
		Short: "The agent's client: what runs beside the cameras, with no hub",
		Long: "The agent's client, for one-off work beside the cameras. It talks to a camera " +
			"on the LAN itself, as cams-agent does, and to no hub: the hub's client is " +
			"cams-hub-cli.",
	}

	cmdCam := &cobra.Command{
		Use:   "cam",
		Short: "Commands targeting a camera",
		// Runnable, so that a word that is no subcommand is refused rather than
		// answered with the help and a success.
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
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
			// The command line was good: what fails now is not its usage.
			cmd.SilenceUsage = true
			return camPlay(ctx, args[0], camInterface)
		},
	}
	cmdCamPlay.Flags().StringVar(&camInterface, "interface", "",
		"which network interface to send the discovery probe on; empty probes them all")

	cmdCam.AddCommand(cmdCamPlay)
	cmd.AddCommand(cmdCam)

	// cobra prints the error, once, as text: with the usage when the command
	// line is wrong, and alone when what it asked for failed.
	if err := cmd.Execute(); err != nil {
		cancel()
		os.Exit(1)
	}
}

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

// Package upagent is the agent in charge of the link to the hub: it registers
// the local streams with the hub's control plane and turns the orders that come
// back into commands for the LAN.
//
// It depends on no other agent. What it needs from the LAN is declared here, as
// an interface, so that nothing of the LAN agent is linked in and the whole
// thing can be tested without a socket. Nothing but the process entry point
// should import this package: everything else holds a upctrl.Client.
package upagent

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ontavu/cams-agent/agentbus"
	"github.com/ontavu/cams-agent/camctrl"
	"github.com/ontavu/cams-agent/errkind"
	"github.com/ontavu/cams-agent/lanctrl"
	"github.com/ontavu/cams-agent/upctrl"
	"github.com/ontavu/cams-api/pb"
	"github.com/ontavu/cams-api/wire"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/go-swarm"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// controlStream is the receiving half of the hub's command stream.
// pb.Controller_ControlClient satisfies it; narrowing it here is what makes the
// dispatch loop testable without a gRPC server.
type controlStream interface {
	Recv() (*pb.DownstreamControlRequest, error)
}

// registrar is the hub's registration RPC, the part of pb.RegistrarClient that
// the registration loop calls.
type registrar interface {
	Register(ctx context.Context, in *pb.RegisterRequest, opts ...grpc.CallOption) (*pb.None, error)
}

// reporter is the hub's report of what happens near a camera, the other part of
// pb.RegistrarClient.
type reporter interface {
	Report(ctx context.Context, in *pb.ReportRequest, opts ...grpc.CallOption) (*pb.ReportAnswer, error)
	Hear(ctx context.Context, in *pb.HearRequest, opts ...grpc.CallOption) (*pb.HearAnswer, error)
}

// Agent keeps the connection to the hub's control plane.
type Agent struct {
	cfg Config
	lan lanctrl.LanController

	bus *agentbus.Server

	singletonLock sync.Mutex

	// up is the link state. Unlike the camera agent, whose state belongs to its
	// single serving goroutine, this is written by the reconnect loop and read
	// by the bus handler, so it is atomic rather than plain.
	up atomic.Bool

	// refusals counts the connections in a row that the hub ended by refusing
	// the agent's credential, which sets how long the next attempt waits. A
	// registration the hub accepts sets it back to zero. Written by the
	// registration loop and the reconnect loop, hence atomic.
	refusals atomic.Uint32

	// reports is where the reports of the connection under way go, and nil
	// while there is none. Written by the reconnect loop and read by the bus
	// handler.
	reports atomic.Pointer[reports]
}

// reports is the reports of one connection.
type reports struct {
	hub reporter

	// unsupported says that this hub takes none: it is older than the method,
	// and is not asked again before the next connection, which may reach
	// another. deaf says the same of what is heard. Both are touched by the bus
	// handler alone.
	unsupported, deaf bool
}

// New builds the agent and binds its bus endpoint at bindURL.
//
// Binding here rather than in Run lets a controller be created straight away: a
// mangos dial is synchronous and an unbound endpoint refuses it.
func New(cfg Config, lan lanctrl.LanController, bindURL string) (*Agent, error) {
	if cfg.Dial == nil {
		return nil, fmt.Errorf("upstream config: a dialer %w", errkind.ErrNotValid)
	}
	us := &Agent{cfg: cfg, lan: lan}

	bus, err := agentbus.Listen("upstream", bindURL)
	if err != nil {
		return nil, err
	}
	us.bus = bus

	return us, nil
}

// Close releases the bus endpoint of an agent that will never Run. Run closes
// it on its way out, so this is only for the construction paths that give up
// before starting; calling it twice is harmless.
func (us *Agent) Close() error {
	return us.bus.Close()
}

// State reports whether the link to the hub is up.
func (us *Agent) State() upctrl.State {
	if us.up.Load() {
		return upctrl.StateUp
	}
	return upctrl.StateDown
}

// Run keeps the link to the hub until the context is cancelled. It is a
// singleton: one agent, one Run.
func (us *Agent) Run(ctx context.Context) {
	if !us.singletonLock.TryLock() {
		panic("BUG the upstream agent is already running")
	}
	defer us.singletonLock.Unlock()

	utils.Logger.Debug().Str("action", "start").Msg("up")

	// The bus is served beside the connection attempts, so that STATE is
	// answerable while the link is down -- which is when it is worth asking.
	swarm.EnsembleRun(ctx,
		func(c context.Context) { us.bus.Serve(c, us.dispatch) },
		us.runConnections,
	)
}

// runConnections retries the hub for as long as it is asked to.
//
// It pauses between attempts, not before the first one: there is no reason to
// start a second late. The pause is the retry period, unless the hub ended the
// connection by refusing the agent's credential: a revoked or mistyped token
// stays refused however often it is sent, so each refusal in a row doubles the
// pause, up to MaxRefusedRetry.
func (us *Agent) runConnections(ctx context.Context) {
	for ctx.Err() == nil {
		wait := us.cfg.retryPeriod()
		if refusal := us.connectAndServe(ctx); refusal != nil {
			wait = us.cfg.refusedRetry(us.refusals.Add(1))
			// The one line an attempt refused this way logs: the calls that
			// met the refusal leave it to this one.
			utils.Logger.Error().Err(refusal).Dur("retry_in", wait).
				Msg("the hub refused this agent's credential: most likely revoked, or mistyped")
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// refused says whether an error is the hub refusing the agent's credential,
// rather than anything about one call or one camera.
func refused(err error) bool {
	return status.Code(err) == codes.Unauthenticated
}

// dispatch answers one request from the bus.
func (us *Agent) dispatch(ctx context.Context, verb, arg string) (reply []byte, exit bool) {
	cmd, err := upctrl.ParseCommand(verb)
	if err != nil {
		utils.Logger.Warn().Err(err).Str("verb", verb).Msg("up bus command")
		return agentbus.EncodeErr(err), false
	}
	if takes := cmd == upctrl.CommandMotion || cmd == upctrl.CommandHear; (arg != "") != takes {
		return agentbus.EncodeErr(fmt.Errorf("argument of %d bytes to %s %w", len(arg), verb, errkind.ErrNotValid)), false
	}

	switch cmd {
	case upctrl.CommandPing:
		return agentbus.EncodeOK(""), false
	case upctrl.CommandState:
		return agentbus.EncodeOK(string(us.State())), false
	case upctrl.CommandMotion:
		// This one and the next wait on the hub, and so hold the others back,
		// for upctrl.ReportTimeout at most.
		lease, err := us.reportMotion(ctx, arg)
		if err != nil {
			return agentbus.EncodeErr(err), false
		}
		return agentbus.EncodeOK(upctrl.EncodeLease(lease)), false
	case upctrl.CommandHear:
		wanted, err := us.tellHeard(ctx, arg)
		if err != nil {
			return agentbus.EncodeErr(err), false
		}
		return agentbus.EncodeOK(wanted), false
	default:
		// ParseCommand accepted it, so this package is missing a case.
		err := fmt.Errorf("command %q %w", string(cmd), errkind.ErrNotSupported)
		utils.Logger.Warn().Err(err).Msg("up bus command")
		return agentbus.EncodeErr(err), false
	}
}

// reportMotion tells the hub that something moves in front of a camera, and
// returns how long the hub wants the camera for.
//
// A refusal is the caller's to log, and ends nothing: the registrations, which
// go to the same service with the same credential, are what tell a connection
// that has to be dialled again.
func (us *Agent) reportMotion(ctx context.Context, camID string) (time.Duration, error) {
	link := us.reports.Load()
	if link == nil {
		return 0, fmt.Errorf("a link to the hub %w", errkind.ErrNotFound)
	}
	if link.unsupported {
		return 0, fmt.Errorf("a report to this hub %w", errkind.ErrNotSupported)
	}

	ctx = wire.WithSession(WithAccount(metadata.NewOutgoingContext(ctx, metadata.MD{}), us.cfg.User))
	ctx, cancel := context.WithTimeout(ctx, upctrl.ReportTimeout)
	defer cancel()
	answer, err := link.hub.Report(ctx, &pb.ReportRequest{
		Id:   &pb.StreamId{User: us.cfg.User, Stream: camID},
		Kind: pb.EventKind_EVENT_KIND_MOTION,
	})
	if status.Code(err) == codes.Unimplemented {
		link.unsupported = true
		utils.Logger.Warn().Msg("the hub takes no reports of motion: it is older than this agent, and records what is watched")
	}
	if err != nil {
		return 0, fmt.Errorf("report: %w", err)
	}
	return time.Duration(answer.GetLeaseSeconds()) * time.Second, nil
}

// tellHeard tells the hub what was heard near a camera, and returns what its
// owner wants listened to, as the bus carries it.
//
// What was heard is in no log and in no error, here as everywhere.
func (us *Agent) tellHeard(ctx context.Context, arg string) (string, error) {
	camID, sounds, err := upctrl.ParseHear(arg)
	if err != nil {
		return "", err
	}
	link := us.reports.Load()
	if link == nil {
		return "", fmt.Errorf("a link to the hub %w", errkind.ErrNotFound)
	}
	if link.deaf {
		return "", fmt.Errorf("what is heard, to this hub %w", errkind.ErrNotSupported)
	}

	request := &pb.HearRequest{Id: &pb.StreamId{User: us.cfg.User, Stream: camID}}
	for _, s := range sounds {
		if sound, ok := soundToPB(s); ok {
			request.Sounds = append(request.Sounds, sound)
		}
	}
	ctx = wire.WithSession(WithAccount(metadata.NewOutgoingContext(ctx, metadata.MD{}), us.cfg.User))
	ctx, cancel := context.WithTimeout(ctx, upctrl.ReportTimeout)
	defer cancel()
	answer, err := link.hub.Hear(ctx, request)
	if status.Code(err) == codes.Unimplemented {
		link.deaf = true
		utils.Logger.Warn().Msg("the hub is told nothing of what is heard: it is older than this agent, and nothing is listened to")
	}
	if err != nil {
		return "", fmt.Errorf("hear: %w", err)
	}
	return upctrl.EncodeWanted(upctrl.Wanted{
		Listening: listeningOf(answer.GetListening()),
		Ask:       max(time.Duration(answer.GetAskSeconds()), 1) * time.Second,
	})
}

// listeningOf reads what the hub wants. What this revision does not know is
// nothing: it would not be what the owner agreed to.
func listeningOf(l pb.Listening) upctrl.Listening {
	switch l {
	case pb.Listening_LISTENING_NOISES:
		return upctrl.ListeningNoises
	case pb.Listening_LISTENING_ALL:
		return upctrl.ListeningAll
	default:
		return upctrl.ListeningOff
	}
}

// soundToPB is a sound on the wire, if the contract has a name for it.
func soundToPB(s upctrl.Heard) (*pb.HeardSound, bool) {
	out := &pb.HeardSound{
		Id:         s.ID,
		AtUnixMs:   s.At.UnixMilli(),
		DurationMs: uint32(min(max(s.Lasted, 0), time.Hour) / time.Millisecond),
		Confidence: uint32(max(s.Confidence, 0)),
		Quality:    uint32(max(s.Quality, 0)),
	}
	if s.Text != "" {
		out.What = &pb.HeardSound_Speech{Speech: &pb.Speech{Text: s.Text, Language: s.Language}}
		return out, true
	}
	noise, ok := pb.Noise_value["NOISE_"+s.Noise]
	out.What = &pb.HeardSound_Noise{Noise: pb.Noise(noise)}
	return out, ok && noise != 0
}

// connectAndServe holds one connection to the hub for as long as it lasts.
//
// It returns the hub's refusal of the agent's credential when that is what
// ended the connection, from whichever call met it first, and nil whatever else
// did: the caller paces the next attempt by it, and logs it.
func (us *Agent) connectAndServe(ctx context.Context) error {
	utils.Logger.Trace().
		Str("action", "restart").
		Str("endpoint", us.cfg.ControlAddress).
		Msg("up")

	cnx, err := us.cfg.Dial(ctx, us.cfg.ControlAddress)
	if err != nil {
		utils.Logger.Error().Err(err).Str("action", "dial").Msg("up")
		return nil
	}
	defer func() {
		if cerr := cnx.Close(); cerr != nil {
			utils.Logger.Warn().Err(cerr).Str("action", "close").Msg("up")
		}
	}()

	// The stream is built from a context this function owns and every member
	// below cancels, because cancelling a gRPC client stream is the only thing
	// that releases a reader parked in Recv.
	//
	// It used to be built from the outer context while the members ran under
	// the ensemble's child. A registrar failure then cancelled the child, which
	// could not reach the stream, so the reader stayed parked on a healthy
	// connection: this function never returned, the connection was never
	// closed, no reconnect was ever attempted, and STATE went on answering UP
	// for the lifetime of the process.
	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()

	stream, err := us.openControl(streamCtx, pb.NewControllerClient(cnx))
	if err != nil {
		if refused(err) {
			return err
		}
		utils.Logger.Warn().Err(err).Msg("upstream control open")
		return nil
	}

	// The hub has accepted the stream. Note that gRPC dials and opens streams
	// lazily, so nothing has round-tripped yet: until the first Recv or the
	// first registration, this is optimism rather than evidence.
	us.up.Store(true)
	defer us.up.Store(false)

	registrar := pb.NewRegistrarClient(cnx)
	us.reports.Store(&reports{hub: registrar})
	defer us.reports.Store(nil)

	// Two independent goroutines, and no channel between them. The command
	// reader used to hand its work to the registrar's goroutine through an
	// unbuffered channel, which only meant that a slow command stalled the
	// registrations as well.
	//
	// Each keeps a refusal of the credential rather than logging it, so that the
	// attempt is logged once however many calls met it. Both are written before
	// EnsembleRun returns, which joins the two, and read after.
	var controlRefusal, registerRefusal error
	swarm.EnsembleRun(ctx,
		func(c context.Context) {
			defer stopStream()
			if err := us.readControl(c, stream); refused(err) {
				controlRefusal = err
			} else if err != nil {
				utils.Logger.Warn().Err(err).Msg("upstream control error")
			}
		},
		func(c context.Context) {
			defer stopStream()
			if err := us.runRegistrar(c, registrar); refused(err) {
				registerRefusal = err
			} else if err != nil {
				utils.Logger.Warn().Err(err).Msg("upstream error")
			}
		})

	if registerRefusal != nil {
		return registerRefusal
	}
	return controlRefusal
}

// openControl asks the hub for the stream of commands.
func (us *Agent) openControl(ctx context.Context, client pb.ControllerClient) (controlStream, error) {
	ctx = wire.WithSession(WithAccount(ctx, us.cfg.User))

	stream, err := client.Control(ctx)
	if err != nil {
		return nil, fmt.Errorf("control open: %w", err)
	}
	return stream, nil
}

// readControl turns the hub's orders into commands for the LAN.
//
// Only a failure of the stream itself ends the connection. A camera that
// refuses is logged and skipped: one unhealthy camera has no business costing
// every other camera its control channel.
//
// The context is deliberately unused. Recv is the only blocking call here and
// no context check can interrupt it; cancellation arrives instead through the
// context the stream was opened with, which surfaces as an error from Recv.
func (us *Agent) readControl(_ context.Context, stream controlStream) error {
	utils.Logger.Trace().Str("action", "start").Msg("up ctrl")

	for {
		request, err := stream.Recv()
		if err != nil {
			return fmt.Errorf("control recv: %w", err)
		}

		if err := us.onCommand(request); err != nil {
			utils.Logger.Warn().
				Err(err).
				Str("cam", request.StreamID).
				Msg("upstream command refused")
		}
	}
}

// onCommand carries out one order from the hub.
func (us *Agent) onCommand(request *pb.DownstreamControlRequest) error {
	camID := request.StreamID

	switch request.Command {
	case pb.DownstreamCommandType_DOWNSTREAM_COMMAND_TYPE_PLAY:
		if err := us.lan.Play(camID); err != nil {
			return fmt.Errorf("play: %w", err)
		}
	case pb.DownstreamCommandType_DOWNSTREAM_COMMAND_TYPE_STOP:
		if err := us.lan.Pause(camID); err != nil {
			return fmt.Errorf("pause: %w", err)
		}
	default:
		return fmt.Errorf("hub command %v %w", request.Command, errkind.ErrNotSupported)
	}
	return nil
}

// runRegistrar tells the hub about the local streams, over and over.
func (us *Agent) runRegistrar(ctx context.Context, client registrar) error {
	utils.Logger.Trace().Str("action", "start").Msg("up")

	next := time.After(0)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case <-next:
			next = time.After(us.cfg.registerPeriod())
			if err := us.registerAll(ctx, client); err != nil {
				return err
			}
		}
	}
}

// encodingToPB maps what a camera reports onto the wire enum.
//
// An encoding this revision does not know becomes UNSPECIFIED rather than
// failing the registration: the hub reads that as "not known yet", which is
// what it is.
func encodingToPB(enc camctrl.Encoding) pb.VideoEncoding {
	switch enc {
	case camctrl.EncodingH264:
		return pb.VideoEncoding_VIDEO_ENCODING_H264
	case camctrl.EncodingH265:
		return pb.VideoEncoding_VIDEO_ENCODING_H265
	case camctrl.EncodingJPEG:
		return pb.VideoEncoding_VIDEO_ENCODING_JPEG
	default:
		return pb.VideoEncoding_VIDEO_ENCODING_UNSPECIFIED
	}
}

// registerAll registers every camera the LAN agent knows about.
//
// A LAN that cannot be asked costs this round and nothing more: the answer is
// expected to be there again by the next one, and dropping the hub connection
// over it would help nobody. So does a camera the hub refuses for reasons of
// its own -- see cameraRefusal -- which is skipped until the next round while
// the others are registered. Any other refusal is the connection's, and ends it
// so that it is dialled afresh.
func (us *Agent) registerAll(ctx context.Context, client registrar) error {
	camIDs, err := us.lan.List()
	if err != nil {
		utils.Logger.Warn().Err(err).Msg("upstream registration skipped")
		return nil
	}

	// A block of its own, whatever the context carried: NewOutgoingContext
	// replaces it, and WithAccount and WithSession append to the new one.
	ctx = wire.WithSession(WithAccount(metadata.NewOutgoingContext(ctx, metadata.MD{}), us.cfg.User))

	for _, camID := range camIDs {
		inReq := pb.RegisterRequest{
			Id: &pb.StreamId{
				User:   us.cfg.User,
				Stream: camID,
			},
		}

		// What the camera produces, when that is known. A camera nobody has
		// asked to play has never described a stream, and a LAN agent of an
		// older revision does not understand the question; both leave the
		// fields unset, which the hub reads as "not known yet" and never as
		// "no video". Neither is a reason to skip the registration, which is
		// the part the hub cannot do without.
		if media, err := us.lan.Media(camID); err != nil {
			utils.Logger.Debug().Err(err).Str("cam", camID).Msg("camera media unknown")
		} else {
			inReq.Encoding = encodingToPB(media.Encoding)
			inReq.Width = uint32(media.Width)
			inReq.Height = uint32(media.Height)
			inReq.GopLength = uint32(media.GopLength)
		}

		// What the camera calls itself. None sent leaves the hub the one it
		// had, so a failure costs nothing but this round's name.
		if name, err := us.lan.Name(camID); err != nil {
			utils.Logger.Debug().Err(err).Str("cam", camID).Msg("camera name unknown")
		} else {
			inReq.Name = name
		}

		// One deadline per call. Without it a hub that accepts the connection
		// and then answers nothing parks this loop for good, and since the
		// reader is parked on its own stream at the same time, the whole
		// connection never returns and the agent reports its link as up
		// forever. The configured timeout used to be dropped on the way in.
		err := func() error {
			callCtx, cancel := context.WithTimeout(ctx, us.cfg.requestTimeout())
			defer cancel()
			_, err := client.Register(callCtx, &inReq)
			return err
		}()
		if err == nil {
			us.refusals.Store(0)
			continue
		}
		if hint, ok := cameraRefusal(err, us.cfg.User); ok {
			utils.Logger.Warn().Err(err).Str("cam", camID).Str("hint", hint).
				Msg("the hub refused this camera; skipped until the next round")
			continue
		}
		return fmt.Errorf("register: %w", err)
	}
	return nil
}

// cameraRefusal says what a registration the hub refused for that one camera
// means, and whether the refusal is that camera's: the hub's answer about one
// camera says nothing of the others, nor of the connection.
//
// Any other refusal is the connection's. Unauthenticated above all: the hub
// refused the agent's credential, which no camera can be registered without.
func cameraRefusal(err error, account string) (hint string, ok bool) {
	switch status.Code(err) {
	case codes.FailedPrecondition:
		return "the camera is bound to another agent of the same person: " +
			"release it on the hub to move it to this one", true
	case codes.ResourceExhausted:
		return "the person this agent acts for has as many cameras as they may", true
	case codes.InvalidArgument:
		return "the hub cannot accept the camera's identifier, or what it says the camera emits", true
	case codes.PermissionDenied:
		// A hub before v0.6, which knows an agent by the account of its
		// certificate, written by the proxy into every call, and requires each
		// registration's body to name the same one. The agent takes its account
		// from that same certificate, so the two disagree only when something
		// between them was changed by hand.
		if account != "" {
			return fmt.Sprintf("the hub knows this agent by another account than %q: "+
				"the account is the DNS name of its certificate", account), true
		}
		return "the hub does not let this agent register this camera", true
	default:
		return "", false
	}
}

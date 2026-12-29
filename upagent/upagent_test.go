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
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ontavu/cams-agent/agentbus"
	"github.com/ontavu/cams-agent/camctrl"
	"github.com/ontavu/cams-agent/lanctrl"
	"github.com/ontavu/cams-agent/upctrl"
	"github.com/ontavu/cams-api/pb"
	"github.com/ontavu/cams-api/wire"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// errNoHub is what refuseDial answers.
var errNoHub = errors.New("no hub in this test")

// refuseDial is the dialer of the tests that never reach a hub.
func refuseDial(context.Context, string) (*grpc.ClientConn, error) { return nil, errNoHub }

// fakeLan stands in for lanctrl.Client. Standing it in is the point of the
// LanController interface: no socket to the LAN agent is involved here.
type fakeLan struct {
	mutex  sync.Mutex
	ids    []string
	calls  []string
	failOn string
	media  map[string]camctrl.Media
	names  map[string]string
}

func (f *fakeLan) record(name string) error {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.calls = append(f.calls, name)
	if f.failOn == name {
		return errors.New("fake failure on " + name)
	}
	return nil
}

func (f *fakeLan) seen() []string {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeLan) Media(camID string) (camctrl.Media, error) {
	if err := f.record("Media"); err != nil {
		return camctrl.Media{}, err
	}
	f.mutex.Lock()
	defer f.mutex.Unlock()
	m, known := f.media[camID]
	if !known {
		// What a camera nobody has played reports.
		return camctrl.Media{}, nil
	}
	return m, nil
}

func (f *fakeLan) Name(camID string) (string, error) {
	if err := f.record("Name"); err != nil {
		return "", err
	}
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return f.names[camID], nil
}

func (f *fakeLan) List() ([]string, error) {
	if err := f.record("List"); err != nil {
		return nil, err
	}
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return append([]string(nil), f.ids...), nil
}

func (f *fakeLan) Play(camID string) error  { return f.record("Play " + camID) }
func (f *fakeLan) Pause(camID string) error { return f.record("Pause " + camID) }

// fakeStream replays a canned sequence of hub orders and then fails, the way a
// real stream does when the connection ends.
type fakeStream struct {
	requests []*pb.DownstreamControlRequest
	pos      int
	err      error
}

func (f *fakeStream) Recv() (*pb.DownstreamControlRequest, error) {
	if f.pos >= len(f.requests) {
		if f.err != nil {
			return nil, f.err
		}
		return nil, io.EOF
	}
	req := f.requests[f.pos]
	f.pos++
	return req, nil
}

// fakeRegistrar records what was announced to the hub.
type fakeRegistrar struct {
	registered []string
	users      []string
	sessions   []string
	requests   []*pb.RegisterRequest

	// accounts is the user metadata of each call, nil where it had none.
	accounts [][]string

	// err answers every call, and errFor the call for one camera.
	err    error
	errFor map[string]error
}

func (f *fakeRegistrar) Register(ctx context.Context, in *pb.RegisterRequest, _ ...grpc.CallOption) (*pb.None, error) {
	// The metadata is read even on the failing path: what the hub receives is
	// a property of the call, not of its outcome.
	if md, ok := metadata.FromOutgoingContext(ctx); ok {
		f.sessions = append(f.sessions, strings.Join(md.Get(wire.KeySession), ","))
		f.accounts = append(f.accounts, md[wire.KeyUser])
	} else {
		f.sessions = append(f.sessions, "")
		f.accounts = append(f.accounts, nil)
	}
	if f.err != nil {
		return nil, f.err
	}
	if err := f.errFor[in.Id.Stream]; err != nil {
		return nil, err
	}
	f.registered = append(f.registered, in.Id.Stream)
	f.users = append(f.users, in.Id.User)
	f.requests = append(f.requests, in)
	return &pb.None{}, nil
}

func testURL(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("inproc://cams/test/up-%s-%d", t.Name(), time.Now().UnixNano())
}

// newAgent builds an agent whose endpoint nobody serves, for the tests that
// exercise the Go API directly.
func newAgent(t *testing.T, lan lanctrl.LanController) *Agent {
	t.Helper()

	us, err := New(Config{User: "someone", Dial: refuseDial}, lan, testURL(t))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := us.Close(); err != nil {
			t.Errorf("agent close: %v", err)
		}
	})
	return us
}

func play(camID string) *pb.DownstreamControlRequest {
	return &pb.DownstreamControlRequest{
		StreamID: camID,
		Command:  pb.DownstreamCommandType_DOWNSTREAM_COMMAND_TYPE_PLAY,
	}
}

func stop(camID string) *pb.DownstreamControlRequest {
	return &pb.DownstreamControlRequest{
		StreamID: camID,
		Command:  pb.DownstreamCommandType_DOWNSTREAM_COMMAND_TYPE_STOP,
	}
}

// ---------- the hub's orders ----------

func TestOnCommand_Forwarded(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request *pb.DownstreamControlRequest
		want    string
	}{
		{"play", play("cam-1"), "Play cam-1"},
		{"stop", stop("cam-1"), "Pause cam-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lan := &fakeLan{}
			us := newAgent(t, lan)

			if err := us.onCommand(tc.request); err != nil {
				t.Fatalf("onCommand: %v", err)
			}
			if got := lan.seen(); len(got) != 1 || got[0] != tc.want {
				t.Fatalf("LAN controller saw %v, want [%s]", got, tc.want)
			}
		})
	}
}

func TestOnCommand_UnknownType(t *testing.T) {
	lan := &fakeLan{}
	us := newAgent(t, lan)

	request := &pb.DownstreamControlRequest{
		StreamID: "cam-1",
		Command:  pb.DownstreamCommandType(42),
	}
	if err := us.onCommand(request); err == nil {
		t.Fatal("an unknown hub command was accepted")
	}
	if got := lan.seen(); len(got) != 0 {
		t.Fatalf("LAN controller saw %v, want nothing", got)
	}
}

func TestOnCommand_ReportsFailure(t *testing.T) {
	lan := &fakeLan{failOn: "Play cam-1"}
	us := newAgent(t, lan)

	if err := us.onCommand(play("cam-1")); err == nil {
		t.Fatal("a refused Play was reported as a success")
	}
}

// TestReadControl_DispatchesInOrder checks the loop as a whole: every order
// reaches the LAN, in the order the hub sent them, and the end of the stream is
// what ends the loop.
func TestReadControl_DispatchesInOrder(t *testing.T) {
	lan := &fakeLan{}
	us := newAgent(t, lan)

	stream := &fakeStream{requests: []*pb.DownstreamControlRequest{
		play("cam-1"), play("cam-2"), stop("cam-1"),
	}}

	err := us.readControl(context.Background(), stream)
	if err == nil {
		t.Fatal("readControl returned no error when the stream ended")
	}
	if !errors.Is(err, io.EOF) {
		t.Fatalf("readControl returned %v, want the stream error", err)
	}

	want := []string{"Play cam-1", "Play cam-2", "Pause cam-1"}
	got := lan.seen()
	if len(got) != len(want) {
		t.Fatalf("LAN controller saw %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("LAN controller saw %v, want %v", got, want)
		}
	}
}

// TestReadControl_SurvivesARefusal is the behaviour change worth pinning: one
// camera refusing must not cost every other camera its control channel.
func TestReadControl_SurvivesARefusal(t *testing.T) {
	lan := &fakeLan{failOn: "Play cam-1"}
	us := newAgent(t, lan)

	stream := &fakeStream{requests: []*pb.DownstreamControlRequest{
		play("cam-1"), play("cam-2"),
	}}

	if err := us.readControl(context.Background(), stream); !errors.Is(err, io.EOF) {
		t.Fatalf("readControl returned %v, want the stream error", err)
	}

	// The second order has to have been attempted despite the first failing.
	got := lan.seen()
	if len(got) != 2 || got[1] != "Play cam-2" {
		t.Fatalf("LAN controller saw %v, want the second order attempted", got)
	}
}

// TestReadControl_UnknownTypeSurvives covers a hub of a newer revision sending
// a command this build does not know.
func TestReadControl_UnknownTypeSurvives(t *testing.T) {
	lan := &fakeLan{}
	us := newAgent(t, lan)

	stream := &fakeStream{requests: []*pb.DownstreamControlRequest{
		{StreamID: "cam-1", Command: pb.DownstreamCommandType(99)},
		play("cam-2"),
	}}

	if err := us.readControl(context.Background(), stream); !errors.Is(err, io.EOF) {
		t.Fatalf("readControl returned %v, want the stream error", err)
	}
	if got := lan.seen(); len(got) != 1 || got[0] != "Play cam-2" {
		t.Fatalf("LAN controller saw %v, want only the known order", got)
	}
}

// ---------- registration ----------

func TestRegisterAll_EveryCamera(t *testing.T) {
	lan := &fakeLan{ids: []string{"cam-a", "cam-b"}}
	us := newAgent(t, lan)

	reg := &fakeRegistrar{}
	if err := us.registerAll(context.Background(), reg); err != nil {
		t.Fatalf("registerAll: %v", err)
	}

	if len(reg.registered) != 2 || reg.registered[0] != "cam-a" || reg.registered[1] != "cam-b" {
		t.Fatalf("registered %v, want [cam-a cam-b]", reg.registered)
	}
	for i, user := range reg.users {
		if user != "someone" {
			t.Fatalf("registration %d carried user %q, want %q", i, user, "someone")
		}
	}
}

// TestRegisterAll_CarriesTheSession is the join column between this agent's
// logs and the hub's. registerAll builds its metadata with NewOutgoingContext,
// which replaces the block, so the tag is the one thing there that a plausible
// reordering would silently drop.
func TestRegisterAll_CarriesTheSession(t *testing.T) {
	lan := &fakeLan{ids: []string{"cam-a"}}
	us := newAgent(t, lan)

	reg := &fakeRegistrar{}
	if err := us.registerAll(context.Background(), reg); err != nil {
		t.Fatalf("registerAll: %v", err)
	}

	if len(reg.sessions) != 1 {
		t.Fatalf("%d registrations, want 1", len(reg.sessions))
	}
	if reg.sessions[0] != wire.SessionID {
		t.Fatalf("registration carried session %q, want %q", reg.sessions[0], wire.SessionID)
	}
	if len(reg.users) != 1 || reg.users[0] != "someone" {
		t.Fatalf("the user was lost alongside it: %v", reg.users)
	}
}

func TestRegisterAll_NoCamera(t *testing.T) {
	us := newAgent(t, &fakeLan{})

	reg := &fakeRegistrar{}
	if err := us.registerAll(context.Background(), reg); err != nil {
		t.Fatalf("registerAll: %v", err)
	}
	if len(reg.registered) != 0 {
		t.Fatalf("registered %v with no camera known", reg.registered)
	}
}

// TestRegisterAll_LanFailureSkipsTheRound is the second behaviour change: a LAN
// that cannot be asked costs one round, not the hub connection.
func TestRegisterAll_LanFailureSkipsTheRound(t *testing.T) {
	us := newAgent(t, &fakeLan{failOn: "List"})

	reg := &fakeRegistrar{}
	if err := us.registerAll(context.Background(), reg); err != nil {
		t.Fatalf("a LAN failure ended the connection: %v", err)
	}
	if len(reg.registered) != 0 {
		t.Fatalf("registered %v after a LAN failure", reg.registered)
	}
}

// TestRegisterAll_HubFailureIsFatal is the half that stays fatal: a hub
// refusing a registration is evidence the link is bad.
func TestRegisterAll_HubFailureIsFatal(t *testing.T) {
	us := newAgent(t, &fakeLan{ids: []string{"cam-a"}})

	reg := &fakeRegistrar{err: errors.New("hub is unwell")}
	if err := us.registerAll(context.Background(), reg); err == nil {
		t.Fatal("a hub refusing a registration was reported as a success")
	}
}

// ---------- over the bus ----------

// serveAgent starts the bus loop of an agent and returns a controller for it.
func serveAgent(t *testing.T) (*Agent, upctrl.UpstreamController) {
	t.Helper()

	url := testURL(t)
	us, err := New(Config{User: "someone", Dial: refuseDial}, &fakeLan{}, url)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() {
		defer close(served)
		us.bus.Serve(ctx, us.dispatch)
	}()

	cli, err := upctrl.New(url, upctrl.WithTimeout(2*time.Second))
	if err != nil {
		cancel()
		<-served
		t.Fatalf("upctrl.New: %v", err)
	}

	t.Cleanup(func() {
		if err := cli.Close(); err != nil {
			t.Errorf("controller close: %v", err)
		}
		cancel()
		<-served
	})

	return us, cli
}

func TestBus_Ping(t *testing.T) {
	_, cli := serveAgent(t)

	if err := cli.Ping(); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

// TestBus_StateDownBeforeConnecting is why the bus is served beside the
// connection attempts rather than inside one: the state is worth asking for
// precisely when the hub is unreachable.
func TestBus_StateDownBeforeConnecting(t *testing.T) {
	_, cli := serveAgent(t)

	got, err := cli.State()
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if got != upctrl.StateDown {
		t.Fatalf("State = %q, want DOWN", string(got))
	}
}

func TestBus_StateFollowsTheLink(t *testing.T) {
	us, cli := serveAgent(t)

	us.up.Store(true)
	got, err := cli.State()
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if got != upctrl.StateUp {
		t.Fatalf("State = %q, want UP", string(got))
	}

	us.up.Store(false)
	got, err = cli.State()
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if got != upctrl.StateDown {
		t.Fatalf("State = %q, want DOWN", string(got))
	}
}

func TestBus_UnknownVerbRefused(t *testing.T) {
	us, cli := serveAgent(t)

	reply, exit := us.dispatch(context.Background(), "PIROUETTE", "")
	if exit {
		t.Fatal("an unknown verb asked the agent to stop")
	}
	if _, err := decodeForTest(reply); err == nil {
		t.Fatalf("an unknown verb was accepted, reply %q", string(reply))
	}

	if err := cli.Ping(); err != nil {
		t.Fatalf("the agent stopped serving: %v", err)
	}
}

// fakeReporter is a hub's Report, which answers every camera the same.
type fakeReporter struct {
	lease uint32
	err   error

	// wants is what it answers to what is heard.
	wants pb.Listening

	got      []*pb.ReportRequest
	heard    []*pb.HearRequest
	accounts [][]string
	bounded  bool
}

func (f *fakeReporter) Hear(ctx context.Context, in *pb.HearRequest, _ ...grpc.CallOption) (*pb.HearAnswer, error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	f.heard = append(f.heard, in)
	f.accounts = append(f.accounts, md[wire.KeyUser])
	_, f.bounded = ctx.Deadline()
	if f.err != nil {
		return nil, f.err
	}
	return &pb.HearAnswer{Listening: f.wants, AskSeconds: 20}, nil
}

func (f *fakeReporter) Report(ctx context.Context, in *pb.ReportRequest, _ ...grpc.CallOption) (*pb.ReportAnswer, error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	f.got = append(f.got, in)
	f.accounts = append(f.accounts, md[wire.KeyUser])
	_, f.bounded = ctx.Deadline()
	if f.err != nil {
		return nil, f.err
	}
	return &pb.ReportAnswer{LeaseSeconds: f.lease}, nil
}

// A motion told over the bus is the hub's to answer, under the account every
// other call names, and in a time that leaves the bus to the others.
func TestBus_Motion(t *testing.T) {
	us, cli := serveAgent(t)
	hub := &fakeReporter{lease: 60}
	us.reports.Store(&reports{hub: hub})

	lease, err := cli.Motion("front-door")
	if err != nil || lease != time.Minute {
		t.Fatalf("Motion = %v, %v; want the hub's minute", lease, err)
	}
	if len(hub.got) != 1 || hub.got[0].GetId().GetStream() != "front-door" ||
		hub.got[0].GetKind() != pb.EventKind_EVENT_KIND_MOTION {
		t.Errorf("the hub was told %v, want one motion of front-door", hub.got)
	}
	if !slices.Equal(hub.accounts[0], []string{"someone"}) {
		t.Errorf("the report names the account %q", hub.accounts[0])
	}
	if !hub.bounded {
		t.Error("a hub that never answers would hold the bus for good")
	}
}

func TestBus_MotionWithNoLink(t *testing.T) {
	_, cli := serveAgent(t)
	if lease, err := cli.Motion("cam"); err == nil {
		t.Fatalf("a motion was told to nobody, for %v", lease)
	}
	if err := cli.Ping(); err != nil {
		t.Fatalf("the agent stopped serving: %v", err)
	}
}

// A hub older than the call is asked once a connection, and one that refuses a
// camera is asked again: only the first says something of the hub.
func TestBus_MotionTheHubRefuses(t *testing.T) {
	for _, tc := range []struct {
		code codes.Code
		want int
	}{
		{codes.Unimplemented, 1},
		{codes.FailedPrecondition, 3},
	} {
		t.Run(tc.code.String(), func(t *testing.T) {
			us, cli := serveAgent(t)
			hub := &fakeReporter{err: status.Error(tc.code, "no")}
			us.reports.Store(&reports{hub: hub})
			for range 3 {
				if _, err := cli.Motion("cam"); err == nil {
					t.Fatal("a refusal was taken for a lease")
				}
			}
			if len(hub.got) != tc.want {
				t.Errorf("the hub was asked %d times, want %d", len(hub.got), tc.want)
			}
		})
	}
}

// What is heard reaches the hub as it was, under the account every other call
// names, and what the hub wants comes back. A noise the contract does not name
// is left out, and a level it does not either listens to nothing.
func TestBus_Hear(t *testing.T) {
	us, cli := serveAgent(t)
	hub := &fakeReporter{wants: pb.Listening_LISTENING_ALL}
	us.reports.Store(&reports{hub: hub})

	at := time.UnixMilli(1_700_000_000_123)
	wanted, err := cli.Hear("front-door", []upctrl.Heard{
		{ID: "a-1", At: at, Lasted: 1200 * time.Millisecond, Noise: "GLASS_BREAK", Confidence: 91, Quality: 64},
		{ID: "a-2", At: at, Noise: "TRUMPET"},
		{ID: "a-3", At: at, Noise: "UNSPECIFIED"},
		{ID: "a-4", At: at.Add(time.Second), Lasted: 2 * time.Second, Text: "Qui est là ?\nMoi", Language: "fr", Confidence: 80, Quality: 70},
	})
	if err != nil || wanted != (upctrl.Wanted{Listening: upctrl.ListeningAll, Ask: 20 * time.Second}) {
		t.Fatalf("Hear = %+v, %v", wanted, err)
	}
	if len(hub.heard) != 1 || hub.heard[0].GetId().GetStream() != "front-door" || len(hub.heard[0].GetSounds()) != 2 {
		t.Fatalf("the hub was told %v", hub.heard)
	}
	glass, words := hub.heard[0].GetSounds()[0], hub.heard[0].GetSounds()[1]
	if glass.GetId() != "a-1" || glass.GetNoise() != pb.Noise_NOISE_GLASS_BREAK || glass.GetAtUnixMs() != 1_700_000_000_123 ||
		glass.GetDurationMs() != 1200 || glass.GetConfidence() != 91 || glass.GetQuality() != 64 {
		t.Errorf("the noise: %v", glass)
	}
	if words.GetId() != "a-4" || words.GetSpeech().GetText() != "Qui est là ?\nMoi" || words.GetSpeech().GetLanguage() != "fr" {
		t.Errorf("the words: %v", words)
	}
	if !slices.Equal(hub.accounts[0], []string{"someone"}) || !hub.bounded {
		t.Errorf("account %q, bounded %v", hub.accounts[0], hub.bounded)
	}

	for level, want := range map[pb.Listening]upctrl.Listening{
		pb.Listening_LISTENING_OFF: upctrl.ListeningOff, pb.Listening_LISTENING_NOISES: upctrl.ListeningNoises, 9: upctrl.ListeningOff,
	} {
		hub.wants = level
		if wanted, err := cli.Hear("front-door", nil); err != nil || wanted.Listening != want {
			t.Errorf("%v came back as %+v, %v", level, wanted, err)
		}
	}
}

// A hub older than the call is asked once a connection, and motion is reported
// to it all the same.
func TestBus_HearTheHubRefuses(t *testing.T) {
	us, cli := serveAgent(t)
	if _, err := cli.Hear("cam", nil); err == nil {
		t.Fatal("with no link, something is wanted")
	}
	hub := &fakeReporter{lease: 60, err: status.Error(codes.Unimplemented, "no")}
	us.reports.Store(&reports{hub: hub})
	for range 3 {
		if _, err := cli.Hear("cam", nil); err == nil {
			t.Fatal("a refusal was taken for an answer")
		}
	}
	if len(hub.heard) != 1 {
		t.Errorf("the hub was asked %d times, want once", len(hub.heard))
	}
	hub.err = nil
	if _, err := cli.Motion("cam"); err != nil {
		t.Errorf("Motion: %v", err)
	}
	if reply, _ := us.dispatch(context.Background(), string(upctrl.CommandHear), "secret"); strings.Contains(string(reply), "secret") {
		t.Errorf("the refusal repeats what was heard: %s", reply)
	}
}

// The way to the hub is there for as long as the connection, and no longer.
func TestConnectAndServe_CarriesTheReports(t *testing.T) {
	hub := &refusingHub{}
	dial, _ := serveRefusing(t, hub)
	us := newDialingAgent(t, dial, time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- us.connectAndServe(ctx) }()

	for deadline := time.Now().Add(10 * time.Second); us.reports.Load() == nil; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a connection that is up carries no report")
		}
	}
	if lease, err := us.reportMotion(ctx, "cam"); err != nil || lease != 7*time.Second {
		t.Errorf("reportMotion = %v, %v; want the hub's 7s", lease, err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("connectAndServe: %v", err)
	}
	if us.reports.Load() != nil {
		t.Error("a report could still go to a connection that is closed")
	}
}

// TestBus_ArgumentRefused pins that neither verb takes one, rather than
// quietly ignoring whatever arrives; and that a motion without a camera is one
// of none.
func TestBus_ArgumentRefused(t *testing.T) {
	us, _ := serveAgent(t)
	us.reports.Store(&reports{hub: &fakeReporter{}})
	if reply, _ := us.dispatch(context.Background(), string(upctrl.CommandMotion), ""); string(reply) == "OK 0" {
		t.Error("a motion in front of no camera was told to the hub")
	}

	for _, verb := range []string{string(upctrl.CommandPing), string(upctrl.CommandState)} {
		reply, _ := us.dispatch(context.Background(), verb, "unexpected")
		if _, err := decodeForTest(reply); err == nil {
			t.Fatalf("%s accepted an argument", verb)
		}
	}
}

// decodeForTest reads a reply the way a controller would, so that a test can
// assert on what dispatch produced without going through a socket.
func decodeForTest(reply []byte) (string, error) {
	return agentbus.DecodeReply(reply)
}

// blockingStream never yields an order and never fails, the way a healthy hub
// behaves when no viewer is asking for anything. It unblocks only when its
// context is cancelled, which is what a real gRPC client stream does.
type blockingStream struct {
	ctx      context.Context
	recvs    atomic.Uint32
	released chan struct{}
}

func newBlockingStream(ctx context.Context) *blockingStream {
	return &blockingStream{ctx: ctx, released: make(chan struct{})}
}

func (b *blockingStream) Recv() (*pb.DownstreamControlRequest, error) {
	b.recvs.Add(1)
	<-b.ctx.Done()
	close(b.released)
	return nil, b.ctx.Err()
}

// TestReadControl_ReleasedByTheStreamContext is the regression test for the
// wedge: the reader parks on a healthy stream, and the only thing that can free
// it is the context the stream was opened with. Before the fix the members ran
// under a context that could not reach the stream, so a registrar failure left
// this goroutine parked for the lifetime of the process -- no reconnect, and
// STATE answering UP forever.
func TestReadControl_ReleasedByTheStreamContext(t *testing.T) {
	us := newAgent(t, &fakeLan{})

	streamCtx, stopStream := context.WithCancel(context.Background())
	stream := newBlockingStream(streamCtx)

	done := make(chan error, 1)
	go func() {
		// The context passed here is deliberately a different one, to prove it
		// is not what releases the reader.
		done <- us.readControl(context.Background(), stream)
	}()

	// Let the reader reach Recv.
	deadline := time.Now().Add(5 * time.Second)
	for stream.recvs.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if stream.recvs.Load() == 0 {
		stopStream()
		t.Fatal("the reader never reached Recv")
	}

	select {
	case err := <-done:
		stopStream()
		t.Fatalf("readControl returned %v before anything cancelled the stream", err)
	case <-time.After(50 * time.Millisecond):
	}

	// Cancelling the stream's own context is what has to free it.
	stopStream()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("readControl returned no error after the stream was cancelled")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelling the stream context did not release the reader")
	}

	select {
	case <-stream.released:
	case <-time.After(5 * time.Second):
		t.Fatal("Recv never returned")
	}
}

// TestRun_IsASingleton pins the guard the doc comment promises. It had none:
// the comment claimed "one agent, one Run" while nothing enforced it, so two
// Runs would have put two serving loops on one REP socket, each receiving and
// each replying, and either could close the socket under the other.
func TestRun_IsASingleton(t *testing.T) {
	us := newAgent(t, &fakeLan{})

	// Standing in for a Run already in progress, deterministically.
	if !us.singletonLock.TryLock() {
		t.Fatal("a fresh agent already holds its singleton lock")
	}
	defer us.singletonLock.Unlock()

	defer func() {
		if recover() == nil {
			t.Error("a second Run was allowed")
		}
	}()
	us.Run(context.Background())
}

// What the hub needs before it commits a pipeline to a camera.
func TestRegisterAll_CarriesTheMedia(t *testing.T) {
	lan := &fakeLan{
		ids: []string{"cam-h264", "cam-h265", "cam-idle"},
		media: map[string]camctrl.Media{
			"cam-h264": {Encoding: camctrl.EncodingH264, Width: 640, Height: 480, GopLength: 30},
			"cam-h265": {Encoding: camctrl.EncodingH265, Width: 2560, Height: 1920},
			// cam-idle is absent: a camera nobody has asked to play.
		},
	}
	us := newAgent(t, lan)

	reg := &fakeRegistrar{}
	if err := us.registerAll(context.Background(), reg); err != nil {
		t.Fatalf("registerAll: %v", err)
	}
	if len(reg.requests) != 3 {
		t.Fatalf("registered %d cameras, want 3", len(reg.requests))
	}

	for _, tc := range []struct {
		at       int
		encoding pb.VideoEncoding
		width    uint32
		height   uint32
		gop      uint32
	}{
		{0, pb.VideoEncoding_VIDEO_ENCODING_H264, 640, 480, 30},
		{1, pb.VideoEncoding_VIDEO_ENCODING_H265, 2560, 1920, 0},
		// Never played, so nothing is known -- and never "no video".
		{2, pb.VideoEncoding_VIDEO_ENCODING_UNSPECIFIED, 0, 0, 0},
	} {
		got := reg.requests[tc.at]
		if got.Encoding != tc.encoding {
			t.Fatalf("%s carried encoding %v, want %v", got.Id.Stream, got.Encoding, tc.encoding)
		}
		if got.Width != tc.width || got.Height != tc.height {
			t.Fatalf("%s carried %dx%d, want %dx%d", got.Id.Stream,
				got.Width, got.Height, tc.width, tc.height)
		}
		if got.GopLength != tc.gop {
			t.Fatalf("%s carried a GOP of %d, want %d", got.Id.Stream, got.GopLength, tc.gop)
		}
	}
}

// A LAN agent of an older revision does not understand the question. Losing the
// registration over it would cost the hub the camera altogether, which is worse
// than not knowing what the camera produces.
func TestRegisterAll_MediaFailureStillRegisters(t *testing.T) {
	lan := &fakeLan{ids: []string{"cam-a"}, failOn: "Media"}
	us := newAgent(t, lan)

	reg := &fakeRegistrar{}
	if err := us.registerAll(context.Background(), reg); err != nil {
		t.Fatalf("registerAll: %v", err)
	}
	if len(reg.requests) != 1 {
		t.Fatalf("registered %d cameras, want 1", len(reg.requests))
	}
	if got := reg.requests[0].Encoding; got != pb.VideoEncoding_VIDEO_ENCODING_UNSPECIFIED {
		t.Fatalf("carried encoding %v, want UNSPECIFIED", got)
	}
}

func TestRegisterAll_CarriesTheName(t *testing.T) {
	lan := &fakeLan{
		ids:   []string{"cam-named", "cam-silent"},
		names: map[string]string{"cam-named": "Front door"},
	}
	us := newAgent(t, lan)

	reg := &fakeRegistrar{}
	if err := us.registerAll(context.Background(), reg); err != nil {
		t.Fatalf("registerAll: %v", err)
	}
	if len(reg.requests) != 2 {
		t.Fatalf("registered %d cameras, want 2", len(reg.requests))
	}
	for i, want := range []string{"Front door", ""} {
		if got := reg.requests[i].Name; got != want {
			t.Errorf("%s carried the name %q, want %q", reg.requests[i].Id.Stream, got, want)
		}
	}
}

// The hub keeps the name it had when none is sent, so a name that cannot be
// read costs nothing but itself.
func TestRegisterAll_NameFailureStillRegisters(t *testing.T) {
	lan := &fakeLan{
		ids:    []string{"cam-a"},
		media:  map[string]camctrl.Media{"cam-a": {Encoding: camctrl.EncodingH264}},
		names:  map[string]string{"cam-a": "Front door"},
		failOn: "Name",
	}
	us := newAgent(t, lan)

	reg := &fakeRegistrar{}
	if err := us.registerAll(context.Background(), reg); err != nil {
		t.Fatalf("registerAll: %v", err)
	}
	if len(reg.requests) != 1 {
		t.Fatalf("registered %d cameras, want 1", len(reg.requests))
	}
	got := reg.requests[0]
	if got.Name != "" {
		t.Fatalf("carried the name %q, want none", got.Name)
	}
	if got.Encoding != pb.VideoEncoding_VIDEO_ENCODING_H264 {
		t.Fatalf("carried encoding %v, want H264", got.Encoding)
	}
}

func TestEncodingToPB(t *testing.T) {
	for _, tc := range []struct {
		in   camctrl.Encoding
		want pb.VideoEncoding
	}{
		{camctrl.EncodingH264, pb.VideoEncoding_VIDEO_ENCODING_H264},
		{camctrl.EncodingH265, pb.VideoEncoding_VIDEO_ENCODING_H265},
		{camctrl.EncodingJPEG, pb.VideoEncoding_VIDEO_ENCODING_JPEG},
		{camctrl.EncodingUnspecified, pb.VideoEncoding_VIDEO_ENCODING_UNSPECIFIED},
		{"", pb.VideoEncoding_VIDEO_ENCODING_UNSPECIFIED},
		// Something a newer agent reports.
		{camctrl.Encoding("AV1"), pb.VideoEncoding_VIDEO_ENCODING_UNSPECIFIED},
	} {
		if got := encodingToPB(tc.in); got != tc.want {
			t.Fatalf("encodingToPB(%q) = %v, want %v", string(tc.in), got, tc.want)
		}
	}
}

// No zero value means cleartext: an agent with no dialer is refused rather than
// given a default one.
func TestNew_RefusesAConfigWithoutADialer(t *testing.T) {
	us, err := New(Config{User: "someone"}, &fakeLan{}, testURL(t))
	if err == nil {
		if cerr := us.Close(); cerr != nil {
			t.Errorf("agent close: %v", cerr)
		}
		t.Fatal("an agent with no dialer was built")
	}
}

// ---------- refusals ----------

// What each refusal of one camera means, and that it is that camera's; any
// other refusal is the connection's.
func TestCameraRefusal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		account string
		want    string
	}{
		{"bound to another agent", status.Error(codes.FailedPrecondition, "bound"), "",
			"release it on the hub"},
		{"the cap reached", status.Error(codes.ResourceExhausted, "cap"), "", "as many cameras"},
		{"an identifier refused", status.Error(codes.InvalidArgument, "bad id"), "", "identifier"},
		{"another account, before v0.6", status.Error(codes.PermissionDenied, `for "a" from "b"`),
			"someone", `"someone": the account is the DNS name of its certificate`},
		{"refused, with a token", status.Error(codes.PermissionDenied, "no"), "", "this camera"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hint, ok := cameraRefusal(tc.err, tc.account)
			if !ok || !strings.Contains(hint, tc.want) {
				t.Fatalf("cameraRefusal() = %q, %v, want a hint containing %q", hint, ok, tc.want)
			}
		})
	}

	for _, err := range []error{
		status.Error(codes.Unauthenticated, "revoked"),
		status.Error(codes.Unavailable, "down"),
		status.Error(codes.DeadlineExceeded, "slow"),
		errors.New("not a status"),
	} {
		if hint, ok := cameraRefusal(err, "someone"); ok {
			t.Fatalf("cameraRefusal(%v) = %q, true: one camera's", err, hint)
		}
	}
}

// One camera's refusal costs that camera this round, and nothing else: the
// others are registered, and the connection stays up.
func TestRegisterAll_ARefusedCameraIsSkipped(t *testing.T) {
	us := newAgent(t, &fakeLan{ids: []string{"bound", "ok-1", "capped", "invalid", "denied", "ok-2"}})

	reg := &fakeRegistrar{errFor: map[string]error{
		"bound":   status.Error(codes.FailedPrecondition, "bound to another agent"),
		"capped":  status.Error(codes.ResourceExhausted, "cap reached"),
		"invalid": status.Error(codes.InvalidArgument, "bad identifier"),
		"denied":  status.Error(codes.PermissionDenied, "another account"),
	}}
	if err := us.registerAll(context.Background(), reg); err != nil {
		t.Fatalf("registerAll() = %v, want the connection kept", err)
	}
	if !slices.Equal(reg.registered, []string{"ok-1", "ok-2"}) {
		t.Fatalf("registered %v, want [ok-1 ok-2]", reg.registered)
	}
}

// Any other refusal ends the connection, at the camera it came with.
func TestRegisterAll_OtherRefusalsEndTheConnection(t *testing.T) {
	for _, refusal := range []error{
		status.Error(codes.Unauthenticated, "revoked"),
		status.Error(codes.Unavailable, "down"),
		errors.New("hub is unwell"),
	} {
		t.Run(status.Code(refusal).String(), func(t *testing.T) {
			us := newAgent(t, &fakeLan{ids: []string{"ok-1", "refused", "ok-2"}})
			reg := &fakeRegistrar{errFor: map[string]error{"refused": refusal}}

			err := us.registerAll(context.Background(), reg)
			if status.Code(err) != status.Code(refusal) {
				t.Fatalf("registerAll() = %v, want the hub's code %v kept", err, status.Code(refusal))
			}
			if !slices.Equal(reg.registered, []string{"ok-1"}) {
				t.Fatalf("registered %v, want [ok-1] and nothing after the refusal", reg.registered)
			}
		})
	}
}

// The backoff after a refused credential ends once a registration succeeds, and
// only then.
func TestRegisterAll_AnAcceptedRegistrationEndsTheBackoff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reg     *fakeRegistrar
		wantErr bool
		want    uint32
	}{
		{"accepted", &fakeRegistrar{}, false, 0},
		{"refused for the camera", &fakeRegistrar{err: status.Error(codes.ResourceExhausted, "cap")}, false, 3},
		{"refused for the connection", &fakeRegistrar{err: status.Error(codes.Unavailable, "down")}, true, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			us := newAgent(t, &fakeLan{ids: []string{"cam"}})
			us.refusals.Store(3)
			if err := us.registerAll(context.Background(), tc.reg); (err != nil) != tc.wantErr {
				t.Fatalf("registerAll() = %v, want an error: %v", err, tc.wantErr)
			}
			if got := us.refusals.Load(); got != tc.want {
				t.Fatalf("%d refusals in a row after the round, want %d", got, tc.want)
			}
		})
	}
}

// ---------- the account ----------

// With a token the agent names no account: no user metadata, not even an empty
// one, and no account in the registration's body.
func TestRegisterAll_WithATokenNamesNoAccount(t *testing.T) {
	us, err := New(Config{Dial: refuseDial}, &fakeLan{ids: []string{"cam-a"}}, testURL(t))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := us.Close(); err != nil {
			t.Errorf("agent close: %v", err)
		}
	})

	reg := &fakeRegistrar{}
	if err := us.registerAll(context.Background(), reg); err != nil {
		t.Fatalf("registerAll: %v", err)
	}
	if len(reg.accounts) != 1 || reg.accounts[0] != nil {
		t.Fatalf("the registration carried user metadata %q", reg.accounts)
	}
	if len(reg.users) != 1 || reg.users[0] != "" {
		t.Fatalf("the registration's body named account %q", reg.users)
	}
	if reg.sessions[0] != wire.SessionID {
		t.Fatalf("the registration lost its session: %q", reg.sessions[0])
	}
}

// recordingController is the hub's Controller, as far as openControl uses it.
type recordingController struct{ md metadata.MD }

func (c *recordingController) Control(ctx context.Context, _ ...grpc.CallOption) (pb.Controller_ControlClient, error) {
	c.md, _ = metadata.FromOutgoingContext(ctx)
	return nil, errors.New("recorded")
}

// The control stream names the account where the agent has one, and none
// with a token.
func TestOpenControl_NamesTheAccountOnlyWhenThereIsOne(t *testing.T) {
	for _, account := range []string{"", "someone"} {
		us := &Agent{cfg: Config{User: account}}
		client := &recordingController{}
		if _, err := us.openControl(context.Background(), client); err == nil {
			t.Fatal("openControl hid the call's failure")
		}
		got, named := client.md[wire.KeyUser]
		if account == "" && named {
			t.Fatalf("with no account, the control stream named %q", got)
		}
		if account != "" && !slices.Equal(got, []string{account}) {
			t.Fatalf("the control stream named %q, want %q", got, account)
		}
		if len(client.md.Get(wire.KeySession)) != 1 {
			t.Fatalf("the control stream carried no session: %v", client.md)
		}
	}
}

// ---------- a refused credential, through a real call ----------

// refusingHub is a hub that answers each call as a test says.
type refusingHub struct {
	pb.UnimplementedRegistrarServer
	pb.UnimplementedControllerServer

	register error // nil accepts
	control  error // nil holds the stream until the caller ends it
}

func (h *refusingHub) Register(context.Context, *pb.RegisterRequest) (*pb.None, error) {
	if h.register != nil {
		return nil, h.register
	}
	return &pb.None{}, nil
}

func (h *refusingHub) Report(context.Context, *pb.ReportRequest) (*pb.ReportAnswer, error) {
	return &pb.ReportAnswer{LeaseSeconds: 7}, nil
}

func (h *refusingHub) Control(stream pb.Controller_ControlServer) error {
	if h.control != nil {
		return h.control
	}
	<-stream.Context().Done()
	return nil
}

// serveRefusing serves hub in cleartext on a loopback port, and returns a
// dialer that reaches it whatever the endpoint, counting its dials.
func serveRefusing(t *testing.T, hub *refusingHub) (Dialer, *atomic.Int32) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	pb.RegisterRegistrarServer(srv, hub)
	pb.RegisterControllerServer(srv, hub)
	served := make(chan error, 1)
	go func() { served <- srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		if err := <-served; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})

	var dials atomic.Int32
	return func(ctx context.Context, _ string) (*grpc.ClientConn, error) {
		dials.Add(1)
		return grpc.DialContext(ctx, lis.Addr().String(),
			grpc.WithTransportCredentials(insecure.NewCredentials()))
	}, &dials
}

func newDialingAgent(t *testing.T, dial Dialer, retry time.Duration) *Agent {
	t.Helper()
	us, err := New(Config{Dial: dial, RetryPeriod: retry, RegisterPeriod: time.Hour},
		&fakeLan{ids: []string{"cam"}}, testURL(t))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := us.Close(); err != nil {
			t.Errorf("agent close: %v", err)
		}
	})
	return us
}

// Unauthenticated, from whichever call meets it, ends the connection, and is
// what connectAndServe reports; nothing else is.
func TestConnectAndServe_ReportsARefusedCredential(t *testing.T) {
	revoked := status.Error(codes.Unauthenticated, "revoked")
	for _, tc := range []struct {
		name    string
		hub     *refusingHub
		refused bool
	}{
		{"the registration refused", &refusingHub{register: revoked}, true},
		{"the control stream refused", &refusingHub{control: revoked}, true},
		{"the hub unavailable", &refusingHub{register: status.Error(codes.Unavailable, "down")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dial, _ := serveRefusing(t, tc.hub)
			us := newDialingAgent(t, dial, time.Second)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			refusal := us.connectAndServe(ctx)
			if ctx.Err() != nil {
				t.Fatal("the connection outlived what ended it")
			}
			if got := status.Code(refusal) == codes.Unauthenticated; got != tc.refused || (refusal != nil) != tc.refused {
				t.Fatalf("connectAndServe() = %v, want a refusal: %v", refusal, tc.refused)
			}
		})
	}
}

// Refused again and again, the agent dials less and less often: each refusal
// doubles the pause, where a hub that is merely down is dialled every retry
// period.
func TestRunConnections_BacksOffWhileRefused(t *testing.T) {
	dial, dials := serveRefusing(t, &refusingHub{register: status.Error(codes.Unauthenticated, "revoked")})
	us := newDialingAgent(t, dial, 10*time.Millisecond)

	// Pauses of 10, 20, 40, 80 and 160ms fit in 400: six dials. Without the
	// backoff, forty would.
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	us.runConnections(ctx)

	if got := dials.Load(); got < 2 || got > 7 {
		t.Fatalf("%d dials in 400ms, want about six", got)
	}
	if us.refusals.Load() == 0 {
		t.Fatal("no refusal was counted")
	}
}

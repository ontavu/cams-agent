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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ontavu/cams-agent/mediabus"
	"github.com/ontavu/cams-api/pb"
	"github.com/ontavu/cams-api/wire"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestFrameTypeToPB checks the one place where the internal bus meets the gRPC
// contract. The mapping is deliberately a switch rather than a cast, so this is
// what would catch it drifting.
func TestFrameTypeToPB(t *testing.T) {
	for _, tc := range []struct {
		from mediabus.FrameType
		want pb.DownstreamMediaFrameType
	}{
		{mediabus.FrameSDP, pb.DownstreamMediaFrameType_DOWNSTREAM_MEDIA_FRAME_TYPE_SDP},
		{mediabus.FrameRTP, pb.DownstreamMediaFrameType_DOWNSTREAM_MEDIA_FRAME_TYPE_RTP},
		{mediabus.FrameRTCP, pb.DownstreamMediaFrameType_DOWNSTREAM_MEDIA_FRAME_TYPE_RTCP},
	} {
		t.Run(tc.from.String(), func(t *testing.T) {
			got, err := frameTypeToPB(tc.from)
			if err != nil {
				t.Fatalf("frameTypeToPB(%v): %v", tc.from, err)
			}
			if got != tc.want {
				t.Fatalf("frameTypeToPB(%v) = %v, want %v", tc.from, got, tc.want)
			}
		})
	}
}

// TestFrameTypeToPB_EveryTypeIsMapped guards against a frame type being added
// to the bus and quietly failing to reach the hub.
func TestFrameTypeToPB_EveryTypeIsMapped(t *testing.T) {
	for b := 0; b <= 255; b++ {
		ft := mediabus.FrameType(b)
		_, err := frameTypeToPB(ft)
		if ft.Valid() && err != nil {
			t.Fatalf("frame type %d is valid on the bus but has no gRPC mapping", b)
		}
		if !ft.Valid() && err == nil {
			t.Fatalf("frame type %d is invalid on the bus but was mapped anyway", b)
		}
	}
}

// TestFrameTypeToPB_Rejected pins that an unknown type is refused rather than
// sent as UNSPECIFIED, which the hub could only discard.
func TestFrameTypeToPB_Rejected(t *testing.T) {
	for _, b := range []byte{0, 4, 99, 255} {
		got, err := frameTypeToPB(mediabus.FrameType(b))
		if err == nil {
			t.Fatalf("frame type %d was mapped to %v", b, got)
		}
		if got != pb.DownstreamMediaFrameType_DOWNSTREAM_MEDIA_FRAME_TYPE_UNSPECIFIED {
			t.Fatalf("a refused mapping returned %v, want UNSPECIFIED", got)
		}
	}
}

// TestConfig_ProjectsOntoUpstreamAgent checks the mapping that keeps the
// on-disk format out of the upstream agent. A field silently lost here would
// disable a feature with no error anywhere.
func TestConfig_ProjectsOntoUpstreamAgent(t *testing.T) {
	cfg := AgentConfig{
		User:            "someone",
		RegisterPeriod:  7,
		UpstreamControl: UpstreamConfig{Address: "hub.example:6000"},
		// The media endpoint belongs to the per-camera sink, not to this agent,
		// so it must not leak into the projection.
		UpstreamMedia: MediaConfig{Address: "media.example:6001"},
	}

	dial, err := newDialer(TLSConfig{}, nil, true)
	if err != nil {
		t.Fatalf("newDialer: %v", err)
	}
	got := cfg.upstream(dial)

	if got.Dial == nil {
		t.Fatal("the dialer did not come through")
	}
	if got.User != "someone" {
		t.Fatalf("user came through as %q", got.User)
	}
	if got.ControlAddress != "hub.example:6000" {
		t.Fatalf("control address came through as %q", got.ControlAddress)
	}
	if got.RegisterPeriod != 7*time.Second {
		t.Fatalf("register period came through as %v, want 7s", got.RegisterPeriod)
	}
}

// TestConfig_UpstreamLeavesZeroAlone pins the contract with the agent: an
// unset period is passed through as zero rather than turned into some number
// here, because zero is what the agent reads as "use your default".
func TestConfig_UpstreamLeavesZeroAlone(t *testing.T) {
	cfg := AgentConfig{}
	got := cfg.upstream(nil)
	if got.RegisterPeriod != 0 {
		t.Fatalf("an unset period was mapped to %v, want zero", got.RegisterPeriod)
	}
}

// fakeUpload is the client half of an upload, as far as the sink uses it. The
// embedded interface stays nil.
type fakeUpload struct {
	pb.Uploader_MediaUploadClient

	// sent is a copy of each frame sent, since the sink's buffers are not its.
	sent []*pb.DownstreamMediaFrame

	// After ok sends, every Send fails with sendErr, if it is set; and
	// CloseAndRecv then answers the hub's reason, nil for a success.
	ok      int
	sendErr error
	reason  error

	closed bool
}

func (u *fakeUpload) Send(f *pb.DownstreamMediaFrame) error {
	if u.sendErr != nil && len(u.sent) >= u.ok {
		return u.sendErr
	}
	u.sent = append(u.sent, &pb.DownstreamMediaFrame{
		Type: f.Type, Track: f.Track, Payload: bytes.Clone(f.Payload),
	})
	return nil
}

func (u *fakeUpload) CloseAndRecv() (*pb.None, error) {
	u.closed = true
	if u.reason != nil {
		return nil, u.reason
	}
	return &pb.None{}, nil
}

func (u *fakeUpload) CloseSend() error {
	u.closed = true
	return nil
}

// endsAfter is an upload that takes ok frames, then ends as the hub ends one:
// Send says io.EOF, and CloseAndRecv gives the reason.
func endsAfter(ok int, reason error) *fakeUpload {
	return &fakeUpload{ok: ok, sendErr: io.EOF, reason: reason}
}

// fakeHub opens the uploads of a test: the n-th open, from zero, is whatever
// next says.
type fakeHub struct {
	next  func(n int) (*fakeUpload, error)
	opens int
}

func (h *fakeHub) open(context.Context) (pb.Uploader_MediaUploadClient, io.Closer, error) {
	n := h.opens
	h.opens++
	upload, err := h.next(n)
	if err != nil {
		return nil, nil, err
	}
	return upload, io.NopCloser(nil), nil
}

// these is a fakeHub's next for a fixed list of uploads.
func these(uploads ...*fakeUpload) func(int) (*fakeUpload, error) {
	return func(n int) (*fakeUpload, error) {
		if n >= len(uploads) {
			return nil, errors.New("no more uploads in this test")
		}
		return uploads[n], nil
	}
}

// fakeClock is the clock a sink paces its reopens by, moved by the test.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestSink(hub *fakeHub, clock *fakeClock) *grpcMediaSink {
	return &grpcMediaSink{camID: "cam", open: hub.open, now: clock.now}
}

var (
	sdpFrame = mediabus.Frame{Type: mediabus.FrameSDP, Payload: []byte("v=0\r\n")}
	rtpFrame = func(seq byte) mediabus.Frame {
		return mediabus.Frame{Type: mediabus.FrameRTP, Track: 1, Payload: []byte{0x80, seq}}
	}
)

// sentFrames is what an upload was sent, as type and payload.
func sentFrames(u *fakeUpload) []string {
	var out []string
	for _, f := range u.sent {
		out = append(out, fmt.Sprintf("%v %x", f.Type, f.Payload))
	}
	return out
}

func wantFrames(frames ...mediabus.Frame) []string {
	var out []string
	for _, f := range frames {
		kind, err := frameTypeToPB(f.Type)
		if err != nil {
			panic(err)
		}
		out = append(out, fmt.Sprintf("%v %x", kind, f.Payload))
	}
	return out
}

func mustForward(t *testing.T, sink *grpcMediaSink, frames ...mediabus.Frame) {
	t.Helper()
	for _, f := range frames {
		if err := sink.onFrame(context.Background(), f); err != nil {
			t.Fatalf("onFrame(%v): %v", f.Type, err)
		}
	}
}

// Every frame of a stream goes through onFrame, so a successful Send has to
// come back as nil: wrapped with %w, it would be an error, and the upload would
// end on its first packet.
func TestOnFrame_ASuccessfulSendIsNoError(t *testing.T) {
	upload := &fakeUpload{}
	sink := newTestSink(&fakeHub{next: these(upload)}, &fakeClock{})

	mustForward(t, sink, sdpFrame, rtpFrame(1))

	if got, want := sentFrames(upload), wantFrames(sdpFrame, rtpFrame(1)); !slices.Equal(got, want) {
		t.Fatalf("sent %v, want %v", got, want)
	}
}

// Media with no session description before it could not be read by the hub,
// so it is counted and opens nothing.
func TestOnFrame_MediaBeforeAnySessionDescriptionIsDropped(t *testing.T) {
	hub := &fakeHub{next: these()}
	sink := newTestSink(hub, &fakeClock{})

	mustForward(t, sink, rtpFrame(1))

	if hub.opens != 0 || sink.droppedNoStream.Load() != 1 {
		t.Fatalf("%d uploads opened and %d frames dropped, want none and one",
			hub.opens, sink.droppedNoStream.Load())
	}
}

// An upload that ends under a camera that still streams is reopened at once:
// the session description first, then the frame the old one could not take.
// The proxy ends every upload after an hour, and the hub may end one, with
// whatever reason; none of them is the camera's.
func TestOnFrame_ReopensAnUploadThatEnded(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ended *fakeUpload
	}{
		{"ended by the hub", endsAfter(2, nil)},
		{"cut by the proxy", endsAfter(2, status.Error(codes.Unavailable, "max stream duration"))},
		{"its connection lost", &fakeUpload{ok: 2, sendErr: status.Error(codes.Unavailable, "reset")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := &fakeUpload{}
			hub := &fakeHub{next: these(tc.ended, next)}
			clock := &fakeClock{}
			sink := newTestSink(hub, clock)

			mustForward(t, sink, sdpFrame, rtpFrame(1))
			clock.advance(time.Hour)
			mustForward(t, sink, rtpFrame(2), rtpFrame(3))

			if hub.opens != 2 || !tc.ended.closed {
				t.Fatalf("%d uploads opened, the first closed: %v; want two, and closed",
					hub.opens, tc.ended.closed)
			}
			if got, want := sentFrames(next), wantFrames(sdpFrame, rtpFrame(2), rtpFrame(3)); !slices.Equal(got, want) {
				t.Fatalf("the new upload was sent %v, want %v", got, want)
			}
		})
	}
}

// An upload the hub ends as soon as it opens is not reopened as fast as the
// camera sends: one attempt a second at most, and the frames in between are
// dropped and counted.
func TestOnFrame_ReopensAtMostOnceASecond(t *testing.T) {
	hub := &fakeHub{next: func(int) (*fakeUpload, error) {
		return endsAfter(0, status.Error(codes.Unavailable, "no")), nil
	}}
	clock := &fakeClock{}
	sink := newTestSink(hub, clock)

	mustForward(t, sink, sdpFrame)
	for seq := 1; seq <= 30; seq++ {
		clock.advance(100 * time.Millisecond)
		mustForward(t, sink, rtpFrame(byte(seq)))
		if seq == 9 && hub.opens != 1 {
			t.Fatalf("%d uploads opened within the first second, want one", hub.opens)
		}
	}
	// The first, then one at each of the three seconds that followed.
	if hub.opens != 4 {
		t.Fatalf("%d uploads opened in three seconds, want 4", hub.opens)
	}
}

// A reopen that fails costs the frame, and the next attempt waits its second.
func TestOnFrame_AFailedReopenIsTriedAgain(t *testing.T) {
	last := &fakeUpload{}
	hub := &fakeHub{next: func(n int) (*fakeUpload, error) {
		switch n {
		case 0:
			return endsAfter(1, status.Error(codes.Unavailable, "restarting")), nil
		case 1:
			return nil, status.Error(codes.Unavailable, "connection refused")
		default:
			return last, nil
		}
	}}
	clock := &fakeClock{}
	sink := newTestSink(hub, clock)

	mustForward(t, sink, sdpFrame)
	clock.advance(time.Hour)
	mustForward(t, sink, rtpFrame(1))
	clock.advance(500 * time.Millisecond)
	mustForward(t, sink, rtpFrame(2))
	if hub.opens != 2 {
		t.Fatalf("%d uploads opened, want the first and one failed attempt", hub.opens)
	}
	clock.advance(600 * time.Millisecond)
	mustForward(t, sink, rtpFrame(3))

	if got, want := sentFrames(last), wantFrames(sdpFrame, rtpFrame(3)); !slices.Equal(got, want) {
		t.Fatalf("the new upload was sent %v, want %v", got, want)
	}
}

// The session description is kept beyond the frame it came in, whose buffer
// the bus reuses, so it is a copy.
func TestOnFrame_KeepsACopyOfTheSessionDescription(t *testing.T) {
	next := &fakeUpload{}
	hub := &fakeHub{next: these(endsAfter(1, nil), next)}
	clock := &fakeClock{}
	sink := newTestSink(hub, clock)

	buffer := []byte("v=0\r\n")
	mustForward(t, sink, mediabus.Frame{Type: mediabus.FrameSDP, Payload: buffer})
	copy(buffer, "XXXXX")
	clock.advance(time.Hour)
	mustForward(t, sink, rtpFrame(1))

	if got, want := sentFrames(next), wantFrames(sdpFrame, rtpFrame(1)); !slices.Equal(got, want) {
		t.Fatalf("the new upload was sent %v, want %v", got, want)
	}
}

// A credential the hub refused would only be refused again: the upload is not
// reopened, and the sink ends, saying why.
func TestOnFrame_ARefusedCredentialEndsTheSink(t *testing.T) {
	refused := status.Error(codes.Unauthenticated, "revoked")
	for _, tc := range []struct {
		name string
		next func(int) (*fakeUpload, error)
	}{
		{"the upload ended", these(endsAfter(1, refused))},
		{"the reopen refused", func(n int) (*fakeUpload, error) {
			if n == 0 {
				return endsAfter(1, status.Error(codes.Unavailable, "restarting")), nil
			}
			return nil, refused
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := &fakeHub{next: tc.next}
			clock := &fakeClock{}
			sink := newTestSink(hub, clock)

			mustForward(t, sink, sdpFrame)
			clock.advance(time.Hour)
			err := sink.onFrame(context.Background(), rtpFrame(1))
			if status.Code(err) != codes.Unauthenticated {
				t.Fatalf("onFrame() = %v, want the refusal", err)
			}
			if !strings.Contains(err.Error(), "revoked or mistyped") {
				t.Fatalf("onFrame() = %v, want it said what the refusal means", err)
			}
		})
	}
}

// A sink that is stopping opens nothing more.
func TestOnFrame_NoReopenOnceStopping(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	hub := &fakeHub{next: these(&fakeUpload{ok: 1, sendErr: status.Error(codes.Canceled, "stopping")})}
	clock := &fakeClock{}
	sink := newTestSink(hub, clock)

	if err := sink.onFrame(ctx, sdpFrame); err != nil {
		t.Fatalf("onFrame: %v", err)
	}
	cancel()
	clock.advance(time.Hour)
	if err := sink.onFrame(ctx, rtpFrame(1)); err == nil {
		t.Fatal("onFrame() = nil once the sink was stopping")
	}
	if hub.opens != 1 {
		t.Fatalf("%d uploads opened, want one", hub.opens)
	}
}

// A camera that stops has its upload ended, once; and its next stream opens
// another, with a session description of its own.
func TestOnIdle_EndsTheUploadOfAStoppedCamera(t *testing.T) {
	first, second := &fakeUpload{}, &fakeUpload{}
	hub := &fakeHub{next: these(first, second)}
	sink := newTestSink(hub, &fakeClock{})

	sink.onIdle(context.Background())
	if hub.opens != 0 {
		t.Fatal("a camera that never streamed had an upload")
	}
	mustForward(t, sink, sdpFrame, rtpFrame(1))
	sink.onIdle(context.Background())
	sink.onIdle(context.Background())
	if !first.closed || sink.upload != nil || sink.cnx != nil {
		t.Fatalf("the upload outlived its stream: ended %v, held %v", first.closed, sink.upload != nil)
	}

	mustForward(t, sink, sdpFrame, rtpFrame(2))
	if got, want := sentFrames(second), wantFrames(sdpFrame, rtpFrame(2)); !slices.Equal(got, want) {
		t.Fatalf("the next stream sent %v, want %v", got, want)
	}
	if second.closed {
		t.Fatal("the next stream's upload was ended with the first")
	}
}

// A stream that was only slow goes on: the frame that comes after its upload
// was ended opens another, as after any other end.
func TestOnIdle_ASlowStreamGoesOn(t *testing.T) {
	first, second := &fakeUpload{}, &fakeUpload{}
	clock := &fakeClock{}
	sink := newTestSink(&fakeHub{next: these(first, second)}, clock)

	mustForward(t, sink, sdpFrame)
	clock.advance(streamIdle)
	sink.onIdle(context.Background())
	mustForward(t, sink, rtpFrame(1))
	if got, want := sentFrames(second), wantFrames(sdpFrame, rtpFrame(1)); !slices.Equal(got, want) {
		t.Fatalf("the stream went on with %v, want %v", got, want)
	}
}

// Through a real call: the hub sees the call end as one its agent finished, and
// not as one that was cut, which is what lets it close the recording.
func TestOnIdle_TheHubSeesACleanEnd(t *testing.T) {
	hub := &testHub{ended: make(chan error, 1)}
	dial, err := newDialer(TLSConfig{}, nil, true)
	if err != nil {
		t.Fatalf("newDialer: %v", err)
	}
	sink := &grpcMediaSink{camID: "cam-1", endpoint: serveHub(t, hub, nil), dial: dial}
	mustForward(t, sink, sdpFrame, rtpFrame(1))
	sink.onIdle(context.Background())

	select {
	case err := <-hub.ended:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("the hub saw the upload end with %v, want io.EOF", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the hub never saw the end of the upload")
	}
	if _, uploads := hub.seen(); len(uploads) != 1 || len(uploads[0]) != 2 {
		t.Fatalf("the hub took %v, want one upload of two frames", uploads)
	}
}

// What the proxy in front of the hub reads on an upload: the stream, which it
// checks is bound to this agent, and the account only where the agent names one.
func TestMediaUpload_CarriesTheStream(t *testing.T) {
	hub := &testHub{}
	addr := serveHub(t, hub, nil)
	dial, err := newDialer(TLSConfig{}, nil, true)
	if err != nil {
		t.Fatalf("newDialer: %v", err)
	}

	for _, account := range []string{"", "sandbox"} {
		sink := &grpcMediaSink{userID: account, camID: "cam-1", endpoint: addr, dial: dial}
		mustForward(t, sink, sdpFrame)
		if _, err := sink.upload.CloseAndRecv(); err != nil {
			t.Fatalf("CloseAndRecv: %v", err)
		}
		sink.closeStream()
	}

	calls, _ := hub.seen()
	if len(calls) != 2 {
		t.Fatalf("the hub saw %d uploads, want 2", len(calls))
	}
	for i, account := range []string{"", "sandbox"} {
		md := calls[i].md
		if got := md.Get(wire.KeyStream); !slices.Equal(got, []string{"cam-1"}) {
			t.Errorf("an upload for %q carried stream %q", account, got)
		}
		if got := md.Get(wire.KeySession); len(got) != 1 {
			t.Errorf("an upload for %q carried session %q", account, got)
		}
		got, named := md[wire.KeyUser]
		switch {
		case account == "" && named:
			t.Errorf("an upload with no account named %q", got)
		case account != "" && !slices.Equal(got, []string{account}):
			t.Errorf("an upload for %q named %q", account, got)
		}
	}
}

// Through a real call: the hub ends an upload, the camera streams on, and the
// next upload begins with the session description, which the hub needs to read
// anything after it.
func TestMediaUpload_ReopenedWhenTheHubEndsIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason error
	}{
		{"as a success", nil},
		{"with an error", status.Error(codes.Unavailable, "max stream duration")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := &testHub{endUpload: func(upload, frames int) (bool, error) {
				return upload == 0 && frames == 2, tc.reason
			}}
			uploads := forwardUntil(t, hub, func(_ []hubCall, uploads [][]*pb.DownstreamMediaFrame) bool {
				return len(uploads) == 2 && len(uploads[1]) >= 2
			})

			first, second := uploads[1][0], uploads[1][1]
			if first.Type != pb.DownstreamMediaFrameType_DOWNSTREAM_MEDIA_FRAME_TYPE_SDP ||
				!bytes.Equal(first.Payload, sdpFrame.Payload) {
				t.Fatalf("the second upload began with %v %q, want the session description", first.Type, first.Payload)
			}
			if second.Type != pb.DownstreamMediaFrameType_DOWNSTREAM_MEDIA_FRAME_TYPE_RTP {
				t.Fatalf("the second upload went on with %v, want RTP", second.Type)
			}
		})
	}
}

// Through a real call: a refused credential ends the sink, and is not sent again.
func TestMediaUpload_ARefusedCredentialIsNotSentAgain(t *testing.T) {
	hub := &testHub{endUpload: func(int, int) (bool, error) {
		return true, status.Error(codes.Unauthenticated, "revoked")
	}}
	dial, err := newDialer(TLSConfig{}, nil, true)
	if err != nil {
		t.Fatalf("newDialer: %v", err)
	}
	clock := &fakeClock{}
	sink := &grpcMediaSink{camID: "cam-1", endpoint: serveHub(t, hub, nil), dial: dial, now: clock.now}
	t.Cleanup(sink.closeStream)

	mustForward(t, sink, sdpFrame)
	clock.advance(time.Hour)
	deadline := time.Now().Add(5 * time.Second)
	for seq := 1; ; seq++ {
		err := sink.onFrame(context.Background(), rtpFrame(byte(seq)))
		if err != nil {
			if status.Code(err) != codes.Unauthenticated {
				t.Fatalf("onFrame() = %v, want the refusal", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the refusal never reached the sink")
		}
		time.Sleep(time.Millisecond)
	}
	if calls, _ := hub.seen(); len(calls) != 1 {
		t.Fatalf("the hub saw %d uploads, want one", len(calls))
	}
}

// forwardUntil sends a session description to a sink in front of hub, then
// frames, until done says what the hub has seen is enough, and returns it. The
// clock moves an hour past each upload, so every reopen is allowed.
func forwardUntil(t *testing.T, hub *testHub,
	done func([]hubCall, [][]*pb.DownstreamMediaFrame) bool) [][]*pb.DownstreamMediaFrame {
	t.Helper()
	dial, err := newDialer(TLSConfig{}, nil, true)
	if err != nil {
		t.Fatalf("newDialer: %v", err)
	}
	clock := &fakeClock{}
	sink := &grpcMediaSink{camID: "cam-1", endpoint: serveHub(t, hub, nil), dial: dial, now: clock.now}
	t.Cleanup(sink.closeStream)

	mustForward(t, sink, sdpFrame)
	deadline := time.Now().Add(5 * time.Second)
	for seq := 1; ; seq++ {
		clock.advance(time.Hour)
		mustForward(t, sink, rtpFrame(byte(seq)))
		calls, uploads := hub.seen()
		if done(calls, uploads) {
			return uploads
		}
		if time.Now().After(deadline) {
			t.Fatalf("the hub saw %d uploads: %v", len(uploads), uploads)
		}
		time.Sleep(time.Millisecond)
	}
}

// stuckUpload is an upload whose hub never answers its end: as of a real call,
// only its context or the close of its connection, which it also stands for,
// releases CloseAndRecv.
type stuckUpload struct {
	pb.Uploader_MediaUploadClient
	ctx    context.Context
	ending chan struct{} // closed when the agent ends the upload
	closed chan struct{} // closed with the connection
}

func newStuckUpload() *stuckUpload {
	return &stuckUpload{ending: make(chan struct{}), closed: make(chan struct{})}
}

func (u *stuckUpload) Send(*pb.DownstreamMediaFrame) error { return nil }
func (u *stuckUpload) CloseSend() error                    { return nil }
func (u *stuckUpload) Close() error                        { close(u.closed); return nil }
func (u *stuckUpload) CloseAndRecv() (*pb.None, error) {
	close(u.ending)
	select {
	case <-u.closed:
		return nil, io.ErrClosedPipe
	case <-u.ctx.Done():
		return nil, u.ctx.Err()
	}
}

func (u *stuckUpload) open(ctx context.Context) (pb.Uploader_MediaUploadClient, io.Closer, error) {
	u.ctx = ctx
	return u, u, nil
}

// The sink the agent makes ends its upload by itself, on the silence alone.
func TestNewGrpcMediaSink_EndsAnUploadOnSilence(t *testing.T) {
	t.Parallel()
	const url = "inproc://ends-an-upload-on-silence"
	sink, err := NewGrpcMediaSink("", "cam-1", "", nil, url)
	if err != nil {
		t.Fatalf("NewGrpcMediaSink: %v", err)
	}
	upload := newStuckUpload()
	sink.open = upload.open

	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() { defer close(served); sink.Run(ctx) }()
	defer func() { cancel(); <-served }()

	pusher, err := mediabus.DialPush("cam-1", url)
	if err != nil {
		t.Fatalf("DialPush: %v", err)
	}
	defer func() { _ = pusher.Close() }()
	if err := pusher.Send(mediabus.FrameSDP, 0, []byte("v=0")); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case <-upload.ending:
	case <-time.After(streamIdle + 5*time.Second):
		t.Fatal("the upload outlived its stream")
	}
}

// A hub that never answers holds the sink for endTimeout, and no longer.
func TestOnIdle_AHubThatNeverAnswers(t *testing.T) {
	t.Parallel()
	upload := newStuckUpload()
	sink := &grpcMediaSink{camID: "cam-1", open: upload.open}
	mustForward(t, sink, sdpFrame, rtpFrame(1))

	done := make(chan struct{})
	go func() { defer close(done); sink.onIdle(context.Background()) }()
	select {
	case <-done:
	// Not counted from endTimeout, which a wrong value would stretch as well.
	case <-time.After(10 * time.Second):
		t.Fatal("the sink still waits for the hub")
	}
	if sink.upload != nil || sink.cnx != nil {
		t.Fatal("the sink still holds the upload")
	}
}

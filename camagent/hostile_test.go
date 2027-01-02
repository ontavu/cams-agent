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

package camagent_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/ontavu/cams-agent/camagent"
	"github.com/ontavu/cams-agent/camctrl"
	"github.com/ontavu/cams-agent/errkind"
	"github.com/ontavu/cams-agent/mediabus"
	"github.com/pion/rtp"
)

// What a camera -- a faulty one, or whoever answers in its place -- may do to
// the attempt at its stream, once the agent has reached it.

// describingMedias answers DESCRIBE with n videos, and the rest as describing
// does.
func describingMedias(n int) func(*fakeRTSP, *base.Request) base.Response {
	return func(f *fakeRTSP, req *base.Request) base.Response {
		res := describing(f, req)
		if req.Method == base.Describe {
			var sdp strings.Builder
			sdp.WriteString("v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=fake\r\nc=IN IP4 0.0.0.0\r\nt=0 0\r\n")
			for i := range n {
				fmt.Fprintf(&sdp, "m=video 0 RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\na=control:trackID=%d\r\n", i)
			}
			res.Body = []byte(sdp.String())
		}
		return res
	}
}

// playing answers as describing does, and takes the session when its packets are
// to come over the connection itself: PLAY is then reached without a UDP port.
func playing(f *fakeRTSP, req *base.Request) base.Response {
	switch transport := strings.Join(req.Header["Transport"], ""); {
	case req.Method == base.Setup && strings.Contains(transport, "interleaved"):
		return base.Response{StatusCode: base.StatusOK, Header: base.Header{
			"Transport": base.HeaderValue{"RTP/AVP/TCP;unicast;interleaved=0-1"},
			"Session":   base.HeaderValue{"1"},
		}}
	case req.Method == base.Play:
		return base.Response{StatusCode: base.StatusOK, Header: base.Header{
			"Session": base.HeaderValue{"1"},
		}}
	default:
		return describing(f, req)
	}
}

// waitForMethod waits, within a bound, until the camera has been asked method.
func waitForMethod(t *testing.T, camera *fakeRTSP, method base.Method) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for {
		methods, _ := camera.seen()
		if contains(methods, string(method)) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the camera was never asked %s, only %v", method, methods)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestStream_APauseDoesNotWaitForTheCamera pins that an attempt is given up when
// the agent is told to, wherever the camera has stopped answering: gortsplib
// knows nothing of contexts, so each exchange that opens the session used to run
// to its own timeout first, and a camera could string them together.
func TestStream_APauseDoesNotWaitForTheCamera(t *testing.T) {
	// Well under rtspReadTimeout, which is what a PAUSE used to wait for.
	const bound = 2 * time.Second

	for _, silentOn := range []base.Method{base.Options, base.Describe, base.Setup, base.Play} {
		t.Run(string(silentOn), func(t *testing.T) {
			release := make(chan struct{})
			camera := newFakeRTSP(t, func(f *fakeRTSP, req *base.Request) base.Response {
				if req.Method == silentOn {
					<-release
				}
				return playing(f, req)
			})
			// Runs before the camera's own cleanup, which waits for the answer.
			t.Cleanup(func() { close(release) })

			ctl := playWithCredentials(t, "rtsp://"+camera.addr+"/stream")
			waitForMethod(t, camera, silentOn)

			asked := time.Now()
			if err := ctl.Pause(); err != nil {
				t.Fatalf("Pause: %v", err)
			}
			for {
				if err := ctl.Ping(); err != nil {
					t.Fatalf("Ping: %v", err)
				}
				state, err := ctl.State()
				if err != nil {
					t.Fatalf("State: %v", err)
				}
				if state == camctrl.StateIdle {
					return
				}
				if waited := time.Since(asked); waited > bound {
					t.Fatalf("still %s %v after the PAUSE", state, waited)
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}

// TestStream_ADescriptionOfTooManyMediasIsRefused pins the ceiling on what one
// description makes the agent do: every video in it is set up, which takes an
// exchange with the camera and two UDP ports, and a description within
// gortsplib's own limit names a couple of thousand.
func TestStream_ADescriptionOfTooManyMediasIsRefused(t *testing.T) {
	for _, tc := range []struct {
		medias  int
		refused bool
	}{
		{medias: 16, refused: false},
		{medias: 17, refused: true},
	} {
		t.Run(fmt.Sprint(tc.medias), func(t *testing.T) {
			logs := captureLogs(t)
			camera := newFakeRTSP(t, describingMedias(tc.medias))

			playWithCredentials(t, "rtsp://"+camera.addr+"/stream")
			waitForLog(t, logs, "cam stream aborted")

			methods, _ := camera.seen()
			if asked := contains(methods, string(base.Setup)); asked == tc.refused {
				t.Errorf("a description of %d medias: set up %v, want %v", tc.medias, asked, !tc.refused)
			}
			if said := strings.Contains(logs.String(), "description of 17 medias"); said != tc.refused {
				t.Errorf("the refusal said %v, want %v; the log:\n%s", said, tc.refused, logs)
			}
		})
	}
}

// TestStream_AFloodOfBadPacketsIsOneLogLine pins what a camera that sends
// nothing readable costs the log: the first packet says what is wrong, and the
// others are counted, as the ones dropped for a slow upstream are.
func TestStream_AFloodOfBadPacketsIsOneLogLine(t *testing.T) {
	const flood = 500

	logs := captureLogs(t)
	camera := newFakeRTSP(t, playing)
	camera.after = func(conn net.Conn, req *base.Request) {
		if req.Method != base.Play {
			return
		}
		// One byte is no RTP packet.
		bad, err := base.InterleavedFrame{Channel: 0, Payload: []byte{0}}.Marshal()
		if err != nil {
			t.Errorf("marshal: %v", err)
		}
		_, _ = conn.Write([]byte(strings.Repeat(string(bad), flood)))
		conn.Close()
	}

	playWithCredentials(t, "rtsp://"+camera.addr+"/stream")
	waitForLog(t, logs, "cam stream aborted")

	if n := strings.Count(logs.String(), "rtsp decode"); n != 1 {
		t.Errorf("%d bad packets made %d log lines, want 1", flood, n)
	}
	if want := fmt.Sprintf(`"undecodable":%d`, flood); !strings.Contains(logs.String(), want) {
		t.Errorf("%s is not in the log:\n%.2000s", want, logs)
	}
}

// TestStream_TheUpstreamEndsTheSession is the other end of the same session: a
// camera that streams on into an upstream that has gone is let go.
func TestStream_TheUpstreamEndsTheSession(t *testing.T) {
	logs := captureLogs(t)
	camera := newFakeRTSP(t, playing)
	camera.after = func(conn net.Conn, req *base.Request) {
		if req.Method != base.Play {
			return
		}
		// A packet every few milliseconds, until the agent hangs up. The bound
		// is what an agent that does not would have the test wait.
		for seq := range uint16(1000) {
			raw, err := (&rtp.Packet{
				Header:  rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: seq, SSRC: 1},
				Payload: []byte{0x65, 0x88},
			}).Marshal()
			if err != nil {
				t.Errorf("marshal: %v", err)
				return
			}
			frame, err := base.InterleavedFrame{Channel: 0, Payload: raw}.Marshal()
			if err != nil {
				t.Errorf("marshal: %v", err)
				return
			}
			if _, err := conn.Write(frame); err != nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	mediaURL := fmt.Sprintf("inproc://cams/test/upstream-%s-%d", t.Name(), time.Now().UnixNano())
	puller, err := mediabus.ListenPull("test", mediaURL)
	if err != nil {
		t.Fatalf("ListenPull: %v", err)
	}
	ctx, leave := context.WithCancel(context.Background())
	served := make(chan struct{})
	streaming := make(chan struct{}, 1)
	go func() {
		defer close(served)
		puller.Serve(ctx, func(_ context.Context, f mediabus.Frame) error {
			if f.Type == mediabus.FrameRTP {
				select {
				case streaming <- struct{}{}:
				default:
				}
			}
			return nil
		})
	}()
	t.Cleanup(func() { leave(); <-served })

	playInto(t, "rtsp://"+camera.addr+"/stream", mediaURL)
	select {
	case <-streaming:
	case <-time.After(10 * time.Second):
		t.Fatalf("no packet reached the upstream; the log:\n%.2000s", logs)
	}

	leave()
	<-served
	waitForLog(t, logs, "cam stream aborted")
	if !strings.Contains(logs.String(), `"upstream: `) {
		t.Errorf("the attempt ended without saying why; the log:\n%.3000s", logs)
	}
}

// microphoneAt is the microphone of the camera that answers there.
func microphoneAt(t *testing.T, addr string) camagent.Microphone {
	t.Helper()
	agent, err := camagent.New(&fakeAppliance{uuid: "cam", uri: "rtsp://" + addr + "/stream"},
		fmt.Sprintf("inproc://cams/test/%s-%d", addr, time.Now().UnixNano()), mediaEndpoint(t))
	if err != nil {
		t.Fatalf("camagent.New: %v", err)
	}
	return camagent.MicrophoneOf(agent)
}

// TestMicrophone_ADescriptionOfTooManyMediasIsRefused: a camera is held to the same limits whether it is its video or its sound that
// is asked for.
func TestMicrophone_ADescriptionOfTooManyMediasIsRefused(t *testing.T) {
	for _, tc := range []struct {
		medias int
		want   error
	}{
		{medias: 16, want: errkind.ErrNotFound}, // videos, and no sound
		{medias: 17, want: errkind.ErrNotValid},
	} {
		camera := newFakeRTSP(t, describingMedias(tc.medias))
		if _, err := microphoneAt(t, camera.addr).Check(t.Context()); !errors.Is(err, tc.want) {
			t.Errorf("a description of %d medias: %v, want %v", tc.medias, err, tc.want)
		}
	}
}

func TestMicrophone_AFloodOfBadPacketsIsOneLogLine(t *testing.T) {
	const flood = 500

	logs := captureLogs(t)
	camera := newFakeRTSP(t, func(f *fakeRTSP, req *base.Request) base.Response {
		res := playing(f, req)
		if req.Method == base.Describe {
			res.Body = []byte("v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=fake\r\nc=IN IP4 0.0.0.0\r\nt=0 0\r\n" +
				"m=audio 0 RTP/AVP 0\r\na=control:trackID=0\r\n")
		}
		return res
	})
	camera.after = func(conn net.Conn, req *base.Request) {
		if req.Method != base.Play {
			return
		}
		// One byte is no RTP packet.
		bad, err := base.InterleavedFrame{Channel: 0, Payload: []byte{0}}.Marshal()
		if err != nil {
			t.Errorf("marshal: %v", err)
		}
		_, _ = conn.Write([]byte(strings.Repeat(string(bad), flood)))
		conn.Close()
	}

	if err := microphoneAt(t, camera.addr).Follow(t.Context(), func(camagent.Samples) {}); err == nil {
		t.Error("the camera hung up, and nothing says so")
	}
	if n := strings.Count(logs.String(), "rtsp decode"); n != 1 {
		t.Errorf("%d bad packets made %d log lines, want 1", flood, n)
	}
	if want := fmt.Sprintf(`"undecodable":%d`, flood); !strings.Contains(logs.String(), want) {
		t.Errorf("%s is not in the log:\n%.2000s", want, logs)
	}
}

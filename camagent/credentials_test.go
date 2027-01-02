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
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/ontavu/cams-agent/camagent"
	"github.com/ontavu/cams-agent/camctrl"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/rs/zerolog"
)

// The camera's account in every test below. A password with characters that
// need escaping, searched for raw, escaped, and by a run of it that no escaping
// changes -- so that no encoding of it slips through.
const (
	camUser     = "admin"
	camPassword = "s3cr3t/p@ss:w%rd"
	camCore     = "s3cr3t"
)

// lockedBuffer is a log sink the agent's goroutines and the test can share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLogs sends everything the agent logs, at every level, to a buffer for
// the rest of the test. Every level, because the binary runs at trace
// (bin/cams-agent/main.go), so a line at trace is a line on the operator's
// screen and in whatever collects it.
func captureLogs(t *testing.T) *lockedBuffer {
	t.Helper()

	logs := &lockedBuffer{}
	savedLogger, savedLevel := utils.Logger, zerolog.GlobalLevel()
	utils.Logger = zerolog.New(logs)
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	t.Cleanup(func() {
		utils.Logger = savedLogger
		zerolog.SetGlobalLevel(savedLevel)
	})
	return logs
}

// waitForLog waits, within a bound, until the log holds want.
func waitForLog(t *testing.T, logs *lockedBuffer, want string) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("%q never logged; the log so far:\n%s", want, logs)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// fakeRTSP is an RTSP server on loopback that answers every request with what
// answer returns, and records what it was asked.
type fakeRTSP struct {
	addr     string
	accepted atomic.Int32 // connections opened to it

	// after, when set, is told of each request once it is answered, with the
	// connection it came by: a camera also sends what nobody asked for. Set
	// before the agent plays, and only read after.
	after func(conn net.Conn, req *base.Request)

	mu      sync.Mutex
	methods []string
	auths   []string // every Authorization header it was sent
}

func newFakeRTSP(t *testing.T, answer func(f *fakeRTSP, req *base.Request) base.Response) *fakeRTSP {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeRTSP{addr: ln.Addr().String()}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		ln.Close()
		wg.Wait()
	})

	serve := func(conn net.Conn) {
		defer conn.Close()
		br := bufio.NewReader(conn)
		for {
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			var req base.Request
			if err := req.Unmarshal(br); err != nil {
				return
			}
			f.mu.Lock()
			f.methods = append(f.methods, string(req.Method))
			f.auths = append(f.auths, req.Header["Authorization"]...)
			f.mu.Unlock()

			res := answer(f, &req)
			if res.Header == nil {
				res.Header = base.Header{}
			}
			res.Header["CSeq"] = req.Header["CSeq"]
			raw, err := res.Marshal()
			if err != nil {
				t.Errorf("marshal: %v", err)
				return
			}
			if _, err := conn.Write(raw); err != nil {
				return
			}
			if f.after != nil {
				f.after(conn, &req)
			}
		}
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			f.accepted.Add(1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				serve(conn)
			}()
		}
	}()

	return f
}

func (f *fakeRTSP) seen() (methods, auths []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.methods...), append([]string(nil), f.auths...)
}

// describing answers as a camera would: OPTIONS and DESCRIBE, and a refusal of
// every SETUP, which ends the attempt right after the description has been
// read -- all a test of what the agent does with a description needs.
func describing(_ *fakeRTSP, req *base.Request) base.Response {
	switch req.Method {
	case base.Options:
		return base.Response{StatusCode: base.StatusOK, Header: base.Header{
			"Public": base.HeaderValue{"DESCRIBE, SETUP, PLAY, TEARDOWN"},
		}}
	case base.Describe:
		return base.Response{
			StatusCode: base.StatusOK,
			Header:     base.Header{"Content-Type": base.HeaderValue{"application/sdp"}},
			Body: []byte("v=0\r\n" +
				"o=- 0 0 IN IP4 127.0.0.1\r\n" +
				"s=fake\r\n" +
				"c=IN IP4 0.0.0.0\r\n" +
				"t=0 0\r\n" +
				"m=video 0 RTP/AVP 96\r\n" +
				"a=rtpmap:96 H264/90000\r\n" +
				"a=fmtp:96 packetization-mode=1\r\n" +
				"a=control:trackID=0\r\n"),
		}
	default:
		return base.Response{StatusCode: base.StatusUnsupportedTransport}
	}
}

// redirectingTo answers DESCRIBE with a redirection to target, as a camera --
// or whoever answers in its place -- is free to.
func redirectingTo(target func() string) func(*fakeRTSP, *base.Request) base.Response {
	return func(f *fakeRTSP, req *base.Request) base.Response {
		if req.Method == base.Describe {
			return base.Response{StatusCode: base.StatusFound, Header: base.Header{
				"Location": base.HeaderValue{target()},
			}}
		}
		return describing(f, req)
	}
}

// playWithCredentials runs one camera agent, configured with the camera's
// account, against the stream URI uri, and asks it to PLAY. It makes a single
// attempt: the agent is built with NoRetry.
//
// The controller is returned for a test that has more to ask of the agent.
func playWithCredentials(t *testing.T, uri string) *camctrl.Client {
	t.Helper()
	return playInto(t, uri, mediaEndpoint(t))
}

// playInto is playWithCredentials with an upstream of the test's own.
func playInto(t *testing.T, uri, mediaURL string) *camctrl.Client {
	t.Helper()

	id := fmt.Sprintf("cam-%s-%d", t.Name(), time.Now().UnixNano())
	busURL := "inproc://cams/test/" + id
	appliance := &fakeAppliance{uuid: id, uri: uri}

	agent, err := camagent.New(appliance, busURL, mediaURL,
		camagent.NoRetry(), camagent.WithCredentials(camUser, camPassword))
	if err != nil {
		t.Fatalf("camagent.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	ctl, err := camctrl.New(id, busURL, camctrl.WithTimeout(2*time.Second))
	if err != nil {
		t.Fatalf("camctrl.New: %v", err)
	}
	t.Cleanup(func() { _ = ctl.Close() })

	if err := ctl.Play(); err != nil {
		t.Fatalf("Play: %v", err)
	}
	return ctl
}

// assertNoCredentials fails the test if s carries the camera's password in any
// encoding.
func assertNoCredentials(t *testing.T, where, s string) {
	t.Helper()

	for _, secret := range []string{camPassword, url.UserPassword(camUser, camPassword).String(), camCore} {
		if strings.Contains(s, secret) {
			t.Errorf("%s carries the camera's credentials (%q):\n%s", where, secret, s)
		}
	}
}

// TestStream_CredentialsNeverReachTheLog pins a leak: the camera's password,
// which the agent puts in the stream URL's userinfo because that is where
// gortsplib reads it, came back out in the log. gortsplib copies the userinfo
// into every URL it derives from that one -- the description's BaseURL among
// them -- and the agent logged BaseURL whole, at trace, which is the level the
// binary runs at.
func TestStream_CredentialsNeverReachTheLog(t *testing.T) {
	logs := captureLogs(t)
	camera := newFakeRTSP(t, describing)

	playWithCredentials(t, "rtsp://"+camera.addr+"/stream")

	// The attempt is over once it is reported aborted -- the camera refuses
	// every SETUP -- so every line this test is about has been written.
	waitForLog(t, logs, "cam stream aborted")
	if !strings.Contains(logs.String(), "streams described") {
		t.Fatalf("the description was never logged, so this test proves nothing; the log:\n%s", logs)
	}
	assertNoCredentials(t, "the log", logs.String())
}

// TestStream_ARedirectElsewhereIsNotFollowed pins a leak of the camera's
// credentials to a host of the camera's choosing.
//
// gortsplib follows a redirection in answer to DESCRIBE on its own: it copies
// the URL's userinfo -- the camera's account -- onto the Location, points the
// client at that host and starts again. The host it was sent to then answers
// 401 with a Basic challenge, and is sent the password, in clear. So whoever
// answers in the camera's place, or a camera that has been taken over, could
// collect the account of every camera on the LAN that shares it.
//
// The other host must not even be connected to.
func TestStream_ARedirectElsewhereIsNotFollowed(t *testing.T) {
	logs := captureLogs(t)
	elsewhere := newFakeRTSP(t, func(*fakeRTSP, *base.Request) base.Response {
		return base.Response{StatusCode: base.StatusUnauthorized, Header: base.Header{
			"WWW-Authenticate": base.HeaderValue{`Basic realm="anything"`},
		}}
	})
	camera := newFakeRTSP(t, redirectingTo(func() string {
		return "rtsp://" + elsewhere.addr + "/stream"
	}))

	playWithCredentials(t, "rtsp://"+camera.addr+"/stream")
	waitForLog(t, logs, "cam stream aborted")

	if methods, _ := camera.seen(); !contains(methods, string(base.Describe)) {
		t.Fatalf("the camera was never asked for a description, so this test proves nothing: %v", methods)
	}
	methods, auths := elsewhere.seen()
	if n := elsewhere.accepted.Load(); n != 0 {
		t.Errorf("the agent followed the camera to another host: %d connection(s), asked %v, credentials sent %q",
			n, methods, auths)
	}
	if !strings.Contains(logs.String(), "not followed") {
		t.Errorf("the refusal does not say what was refused; the log:\n%s", logs)
	}
	assertNoCredentials(t, "the log", logs.String())
}

// TestStream_ARedirectLoopIsBounded pins the other half of the same behaviour:
// gortsplib follows a redirection by calling itself, with no limit of its own,
// so a camera that redirects to itself held the attempt -- one connection, one
// more stack frame each -- for as long as it cared to.
//
// A redirection to the same address is still followed, since the credentials
// stay with the device that asked for them. What matters here is that the
// attempt ends, after a handful of connections and not thousands.
func TestStream_ARedirectLoopIsBounded(t *testing.T) {
	logs := captureLogs(t)
	var camera *fakeRTSP
	camera = newFakeRTSP(t, redirectingTo(func() string {
		return "rtsp://" + camera.addr + "/again"
	}))

	playWithCredentials(t, "rtsp://"+camera.addr+"/stream")
	waitForLog(t, logs, "cam stream aborted")

	n := camera.accepted.Load()
	if n < 2 {
		t.Errorf("a redirection to the same address was not followed at all (%d connection)", n)
	}
	if n > 16 {
		t.Errorf("the redirection loop ran %d connections before it was stopped", n)
	}
	if !strings.Contains(logs.String(), "keeps redirecting") {
		t.Errorf("the attempt ended without saying why; the log:\n%s", logs)
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

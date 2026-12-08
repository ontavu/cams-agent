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
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/ontavu/cams-agent/camagent"
	"github.com/ontavu/cams-agent/camctrl"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/rs/zerolog"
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

// fakeRTSPCamera answers OPTIONS and DESCRIBE as a camera would, refuses every
// SETUP, and reports each method it was asked. A refused SETUP ends the attempt
// right after the description has been read, which is all a test of what the
// agent does with a description needs.
func fakeRTSPCamera(t *testing.T) (addr string, methods <-chan string) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	seen := make(chan string, 64)
	var wg sync.WaitGroup
	t.Cleanup(func() {
		ln.Close()
		wg.Wait()
	})

	sdp := []byte("v=0\r\n" +
		"o=- 0 0 IN IP4 127.0.0.1\r\n" +
		"s=fake\r\n" +
		"c=IN IP4 0.0.0.0\r\n" +
		"t=0 0\r\n" +
		"m=video 0 RTP/AVP 96\r\n" +
		"a=rtpmap:96 H264/90000\r\n" +
		"a=fmtp:96 packetization-mode=1\r\n" +
		"a=control:trackID=0\r\n")

	serve := func(conn net.Conn) {
		defer conn.Close()
		br := bufio.NewReader(conn)
		for {
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			var req base.Request
			if err := req.Unmarshal(br); err != nil {
				return
			}
			select {
			case seen <- string(req.Method):
			default:
			}

			res := base.Response{
				StatusCode: base.StatusOK,
				Header:     base.Header{"CSeq": req.Header["CSeq"]},
			}
			switch req.Method {
			case base.Options:
				res.Header["Public"] = base.HeaderValue{"DESCRIBE, SETUP, PLAY, TEARDOWN"}
			case base.Describe:
				res.Header["Content-Type"] = base.HeaderValue{"application/sdp"}
				res.Body = sdp
			case base.Setup:
				res.StatusCode = base.StatusUnsupportedTransport
			}
			raw, err := res.Marshal()
			if err != nil {
				t.Errorf("marshal: %v", err)
				return
			}
			if _, err := conn.Write(raw); err != nil {
				return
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
			wg.Add(1)
			go func() {
				defer wg.Done()
				serve(conn)
			}()
		}
	}()

	return ln.Addr().String(), seen
}

// TestStream_CredentialsNeverReachTheLog pins a leak: the camera's password,
// which the agent puts in the stream URL's userinfo because that is where
// gortsplib reads it, came back out in the log. gortsplib copies the userinfo
// into every URL it derives from that one -- the description's BaseURL among
// them -- and the agent logged BaseURL whole, at trace, which is the level the
// binary runs at.
//
// A password with characters that need escaping, searched for raw, escaped, and
// by a run of it that no escaping changes -- so that no encoding of it slips
// through.
func TestStream_CredentialsNeverReachTheLog(t *testing.T) {
	logs := captureLogs(t)
	addr, methods := fakeRTSPCamera(t)

	const user, password, core = "admin", "s3cr3t/p@ss:w%rd", "s3cr3t"
	escaped := url.UserPassword(user, password).String()

	id := fmt.Sprintf("cam-%s-%d", t.Name(), time.Now().UnixNano())
	busURL := "inproc://cams/test/" + id
	appliance := &fakeAppliance{uuid: id, uri: "rtsp://" + addr + "/stream"}

	agent, err := camagent.New(appliance, busURL, mediaEndpoint(t),
		camagent.NoRetry(), camagent.WithCredentials(user, password))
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

	// SETUP comes after the description has been read and logged, so once the
	// camera has seen one, every line this test is about has been written.
	deadline := time.After(10 * time.Second)
	for setup := false; !setup; {
		select {
		case m := <-methods:
			setup = m == string(base.Setup)
		case <-deadline:
			t.Fatalf("the camera was never asked for a SETUP; the log so far:\n%s", logs)
		}
	}
	if !strings.Contains(logs.String(), "streams described") {
		t.Fatalf("the description was never logged, so this test proves nothing; the log:\n%s", logs)
	}

	for _, secret := range []string{password, escaped, core} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the log carries the camera's credentials (%q):\n%s", secret, logs)
		}
	}
}

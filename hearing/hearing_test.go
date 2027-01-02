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

package hearing

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ontavu/cams-agent/errkind"
)

// The sound of a place goes to its own machine, and an address that says
// otherwise is not one, whatever a name in it would resolve to.
func TestNew_ThisMachineAlone(t *testing.T) {
	for _, where := range []string{"unix:/run/cams/listener.sock", "127.0.0.1:7070", "127.9.8.7:1", "[::1]:7070"} {
		if _, err := New(where); err != nil {
			t.Errorf("New(%q): %v", where, err)
		}
	}
	for _, where := range []string{
		"", "unix:", "localhost:7070", "listener:7070", "127.0.0.1", "127.0.0.1:0", ":7070",
		"0.0.0.0:7070", "192.168.1.20:7070", "[::]:7070", "[2001:db8::1]:7070", "tcp:127.0.0.1:7070",
	} {
		if _, err := New(where); !errors.Is(err, errkind.ErrNotValid) {
			t.Errorf("New(%q) = %v, want a refusal", where, err)
		}
	}
}

// listen serves one session on a socket of the test's, and returns the way to it.
func listen(t *testing.T, serve func(net.Conn, *bufio.Reader)) *Client {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		serve(conn, bufio.NewReader(conn))
	}()
	t.Cleanup(func() { l.Close(); <-done })
	c, err := New(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func say(t *testing.T, conn net.Conn, line string) {
	t.Helper()
	if _, err := io.WriteString(conn, line+"\n"); err != nil {
		t.Errorf("listener: %v", err)
	}
}

func TestSession(t *testing.T) {
	samples := []int16{0, 1, -1, 32767, -32768, 1234}
	got := make(chan []int16, 1)
	c := listen(t, func(conn net.Conn, in *bufio.Reader) {
		hello, err := in.ReadString('\n')
		var said map[string]any
		if err != nil || json.Unmarshal([]byte(hello), &said) != nil ||
			said["version"] != 1.0 || said["rate"] != 8000.0 || said["words"] != true || said["language"] != "fr" {
			t.Errorf("greeted with %q, %v", hello, err)
		}
		say(t, conn, `{"ready":true,"models":"whatever comes later"}`)
		read := make([]int16, len(samples))
		if err := binary.Read(in, binary.LittleEndian, read); err != nil {
			t.Errorf("samples: %v", err)
		}
		got <- read
		say(t, conn, `{"at_ms":1500,"duration_ms":320,"noise":"GLASS_BREAK","confidence":91,"quality":64}`)
		say(t, conn, `{"at_ms":2000,"duration_ms":1800,"text":"Qui est là ?","language":"fr","confidence":80,"quality":70}`)
		_, _ = io.Copy(io.Discard, in)
	})
	s, err := c.Open(context.Background(), Spec{Rate: 8000, Words: true, Language: "fr"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Write(samples); err != nil {
		t.Fatal(err)
	}
	if read := <-got; !slices.Equal(read, samples) {
		t.Fatalf("samples %v, want %v", read, samples)
	}
	for _, want := range []Heard{
		{After: 1500 * time.Millisecond, Lasted: 320 * time.Millisecond, Noise: "GLASS_BREAK", Confidence: 91, Quality: 64},
		{After: 2 * time.Second, Lasted: 1800 * time.Millisecond, Text: "Qui est là ?", Language: "fr", Confidence: 80, Quality: 70},
	} {
		if heard, err := s.Next(); err != nil || heard != want {
			t.Fatalf("heard %+v, %v; want %+v", heard, err, want)
		}
	}

	ended := make(chan error, 1)
	go func() { _, err := s.Next(); ended <- err }()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-ended; err == nil {
		t.Fatal("something was heard on a closed session")
	}
}

func TestOpen_Refused(t *testing.T) {
	refusing := listen(t, func(conn net.Conn, in *bufio.Reader) {
		_, _ = in.ReadString('\n')
		say(t, conn, `{"error":"version 1 is no longer spoken"}`)
	})
	if _, err := refusing.Open(context.Background(), Spec{Rate: 8000}); !errors.Is(err, errkind.ErrNotSupported) || !strings.Contains(err.Error(), "no longer spoken") {
		t.Errorf("a listener that refuses: %v", err)
	}
	gone := listen(t, func(net.Conn, *bufio.Reader) {})
	if _, err := gone.Open(context.Background(), Spec{Rate: 8000}); err == nil {
		t.Error("a listener that hangs up took the session")
	}
	silent := listen(t, func(_ net.Conn, in *bufio.Reader) { _, _ = io.Copy(io.Discard, in) })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := silent.Open(ctx, Spec{Rate: 8000}); err == nil {
		t.Error("a listener that says nothing took the session")
	}
	absent, err := New("unix:" + filepath.Join(t.TempDir(), "none.sock"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := absent.Open(context.Background(), Spec{Rate: 8000}); err == nil {
		t.Error("no listener took the session")
	}
}

// What makes no sense ends the session, and the error does not repeat it: it may
// be what somebody said.
func TestNext_RefusesWhatMakesNoSense(t *testing.T) {
	for _, line := range []string{
		`secret`,
		`{"at_ms":0,"duration_ms":1}`,
		`{"at_ms":0,"duration_ms":1,"text":"secret","noise":"ALARM"}`,
		`{"at_ms":-1,"duration_ms":1,"text":"secret"}`,
		`{"at_ms":1,"duration_ms":-1,"text":"secret"}`,
		`{"at_ms":1,"duration_ms":1,"text":"secret","confidence":101}`,
		`{"at_ms":1,"duration_ms":1,"text":"secret","quality":-1}`,
		`{"text":"secret` + strings.Repeat("!", maxLine) + `"}`,
	} {
		c := listen(t, func(conn net.Conn, in *bufio.Reader) {
			_, _ = in.ReadString('\n')
			say(t, conn, `{"ready":true}`)
			_, _ = io.WriteString(conn, line+"\n")
			_, _ = io.Copy(io.Discard, in)
		})
		s, err := c.Open(context.Background(), Spec{Rate: 8000})
		if err != nil {
			t.Fatal(err)
		}
		if heard, err := s.Next(); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("%.60s: heard %+v, %v", line, heard, err)
		}
		s.Close()
	}
}

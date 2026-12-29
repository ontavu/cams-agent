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

// Package hearing is the way to the listener: the program that understands what
// a camera's microphone picks up, on the agent's own machine.
//
// It takes the sound of one camera on one connection, and says on that same
// connection what it heard, in words and in names of noises. The other end is in
// listener/, whose README.md holds the protocol.
package hearing

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/ontavu/cams-agent/errkind"
)

const (
	// protocolVersion is the one this package speaks. A listener that does not
	// says so in its answer.
	protocolVersion = 1

	// contact bounds the opening of a session, up to the listener's answer. It
	// loads its models when it starts, and not then.
	contact = 5 * time.Second

	// writeTimeout is how long the listener may leave the sound waiting before
	// the session is given up.
	writeTimeout = 5 * time.Second

	// maxLine bounds one line of the listener's.
	maxLine = 64 << 10
)

// Client reaches one listener.
type Client struct {
	network, address string
}

// New reads where the listener is: "unix:" and a socket's path, or an address of
// the loopback and a port.
//
// Nothing else is taken, a name above all, whatever it resolves to: what is said
// in a place does not leave the machine that listens to it, and this is where
// that is held.
func New(where string) (*Client, error) {
	if path, ok := strings.CutPrefix(where, "unix:"); ok {
		if path == "" {
			return nil, fmt.Errorf("listener %q: a socket without a path %w", where, errkind.ErrNotValid)
		}
		return &Client{network: "unix", address: path}, nil
	}
	address, err := netip.ParseAddrPort(where)
	if err != nil || !address.Addr().IsLoopback() || address.Port() == 0 {
		return nil, fmt.Errorf("listener %q %w: unix:<path>, or a loopback address and a port, since the sound does not leave the machine",
			where, errkind.ErrNotValid)
	}
	return &Client{network: "tcp", address: address.String()}, nil
}

// Spec is what a session asks of the listener.
type Spec struct {
	// Rate is how many samples a second there will be.
	Rate int `json:"rate"`

	// Words asks for what is said, and not for the noises alone.
	Words bool `json:"words"`

	// Language is the one spoken there, as a BCP 47 tag, or empty.
	Language string `json:"language,omitempty"`
}

// Heard is one thing the listener understood: a noise by its name, or words.
type Heard struct {
	// After is where it began, from the beginning of the sound that was sent.
	After  time.Duration
	Lasted time.Duration

	// Noise is the name cams-api gives it, less its prefix: GLASS_BREAK.
	Noise string

	Text     string
	Language string

	// Confidence is how sure the model is, and Quality what the sound was
	// worth, both from 0 to 100.
	Confidence int
	Quality    int
}

// Session is the sound of one camera, on its way to the listener. Write is for
// one goroutine, and Next for one, which may be another. Close ends both.
type Session struct {
	conn   net.Conn
	lines  *bufio.Scanner
	buffer []byte
}

type greeting struct {
	Version int `json:"version"`
	Spec
}

type welcome struct {
	Ready bool   `json:"ready"`
	Error string `json:"error"`
}

// Open starts a session, once the listener has taken it.
func (c *Client) Open(ctx context.Context, spec Spec) (*Session, error) {
	ctx, cancel := context.WithTimeout(ctx, contact)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, c.network, c.address)
	if err != nil {
		return nil, fmt.Errorf("listener: %w", err)
	}
	s := &Session{conn: conn, lines: bufio.NewScanner(conn)}
	s.lines.Buffer(nil, maxLine)
	// The one way to stop a connection that waits.
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	err = s.greet(spec)
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("listener: %w", err)
	}
	return s, nil
}

func (s *Session) greet(spec Spec) error {
	hello, err := json.Marshal(greeting{Version: protocolVersion, Spec: spec})
	if err != nil {
		return err
	}
	if _, err := s.conn.Write(append(hello, '\n')); err != nil {
		return err
	}
	var answer welcome
	if err := s.line(&answer); err != nil {
		return err
	}
	if !answer.Ready {
		return fmt.Errorf("%w: it answers %q", errkind.ErrNotSupported, answer.Error)
	}
	return nil
}

func (s *Session) line(into any) error {
	if !s.lines.Scan() {
		if err := s.lines.Err(); err != nil {
			return err
		}
		return net.ErrClosed
	}
	if err := json.Unmarshal(s.lines.Bytes(), into); err != nil {
		// What it said is not quoted: it may be what somebody said.
		return fmt.Errorf("a line that is no JSON of the protocol %w", errkind.ErrNotValid)
	}
	return nil
}

// Write sends samples. It waits for a listener that is late, and fails once it
// is too late.
func (s *Session) Write(samples []int16) error {
	s.buffer = s.buffer[:0]
	for _, v := range samples {
		s.buffer = binary.LittleEndian.AppendUint16(s.buffer, uint16(v))
	}
	if err := s.conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return fmt.Errorf("listener: %w", err)
	}
	if _, err := s.conn.Write(s.buffer); err != nil {
		return fmt.Errorf("listener: %w", err)
	}
	return nil
}

// Next waits for the next thing that is heard, until the session is closed.
func (s *Session) Next() (Heard, error) {
	var said struct {
		At         int64  `json:"at_ms"`
		Duration   int64  `json:"duration_ms"`
		Noise      string `json:"noise"`
		Text       string `json:"text"`
		Language   string `json:"language"`
		Confidence int    `json:"confidence"`
		Quality    int    `json:"quality"`
	}
	if err := s.line(&said); err != nil {
		return Heard{}, fmt.Errorf("listener: %w", err)
	}
	if (said.Noise == "") == (said.Text == "") || said.At < 0 || said.Duration < 0 ||
		said.Confidence < 0 || said.Confidence > 100 || said.Quality < 0 || said.Quality > 100 {
		return Heard{}, fmt.Errorf("listener: something heard that is no noise and no words, or has no such time or score %w", errkind.ErrNotValid)
	}
	return Heard{
		After:      time.Duration(said.At) * time.Millisecond,
		Lasted:     time.Duration(said.Duration) * time.Millisecond,
		Noise:      said.Noise,
		Text:       said.Text,
		Language:   said.Language,
		Confidence: said.Confidence,
		Quality:    said.Quality,
	}, nil
}

// Close ends the session, and whatever waits on it.
func (s *Session) Close() error { return s.conn.Close() }

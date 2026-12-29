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

// Package upctrl is the controller of the upstream agent: the client structure
// through which the rest of the process asks about the connection to the hub.
//
// Its vocabulary is deliberately thin. Its orders arrive from the hub over gRPC,
// so what is left is introspection -- whether the link is up, and whether the
// agent is answering at all -- and what a camera has to tell the hub of its own
// accord: that something moves in front of it, and what is heard near it.
package upctrl

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/ontavu/cams-agent/agentbus"
	"github.com/ontavu/cams-agent/errkind"
)

// Command is a request sent to the upstream agent.
type Command string

// The commands understood by the upstream agent.
//
// There is no PLAY or PAUSE: those reach the agent from the hub, not from here.
// There is no EXIT either, for the same reason as the LAN agent -- the upstream
// agent lives as long as the process.
const (
	CommandPing  Command = "PING"
	CommandState Command = "STATE"

	// CommandMotion takes a camera's key, and is answered with how long the hub
	// wants that camera for, in whole seconds.
	CommandMotion Command = "MOTION"

	// CommandHear takes what was heard near a camera, as EncodeHear writes it,
	// and is answered with what its owner wants listened to.
	CommandHear Command = "HEAR"
)

// State is what the upstream agent reports about its link to the hub.
type State string

const (
	// StateDown means no usable connection to the hub's control plane. The
	// agent is still there, and still retrying.
	StateDown State = "DOWN"

	// StateUp means the control stream is established and registrations are
	// going out.
	StateUp State = "UP"
)

// DefaultTimeout bounds one exchange with the upstream agent. It is above
// ReportTimeout, so that a hub which does not answer a report is what the caller
// is told of, and not an agent that is slow.
const DefaultTimeout = 5 * time.Second

// ReportTimeout is how long the upstream agent waits for the hub's answer to a
// CommandMotion or a CommandHear. The other verbs answer from memory.
const ReportTimeout = 3 * time.Second

// ParseCommand recognises the plain text form of a command. An unknown verb is
// an error rather than a default, so that a controller from a newer revision
// gets a refusal it can log instead of silence.
func ParseCommand(verb string) (Command, error) {
	switch cmd := Command(verb); cmd {
	case CommandPing, CommandState, CommandMotion, CommandHear:
		return cmd, nil
	case "":
		return "", errors.New("empty command")
	default:
		return "", fmt.Errorf("command %q %w", verb, errkind.ErrNotSupported)
	}
}

// ParseState recognises the plain text form of a state.
func ParseState(token string) (State, error) {
	switch st := State(token); st {
	case StateDown, StateUp:
		return st, nil
	default:
		return "", fmt.Errorf("state %q %w", token, errkind.ErrNotValid)
	}
}

// UpstreamController is what a consumer needs of the link to the hub: to inspect
// it, and to tell the hub of a motion or of what is heard. It is the canonical
// name for that contract, declared here beside the vocabulary so that every consumer depends
// on one declaration.
//
// A camera agent holds one, for Motion and Hear alone, when the configuration has
// its motion reported, or names a listener. Ping and State are for a supervisor or a CLI that would ask
// whether the link is up, and nothing in the process does yet.
type UpstreamController interface {
	Ping() error
	State() (State, error)
	Motion(camID string) (lease time.Duration, err error)
	Hear(camID string, sounds []Heard) (Wanted, error)
	Close() error
}

// Compile-time proof that the client satisfies the contract.
var _ UpstreamController = (*Client)(nil)

// Client is the controller of the upstream agent. Its methods are safe for
// concurrent use.
type Client struct {
	bus *agentbus.Client
}

// Option tunes a Client at construction.
type Option func(*settings)

type settings struct {
	timeout time.Duration
}

// WithTimeout overrides DefaultTimeout.
func WithTimeout(d time.Duration) Option {
	return func(s *settings) { s.timeout = d }
}

// New dials the upstream agent listening at connectURL. The agent must already
// be bound, which upagent.New guarantees.
func New(connectURL string, opts ...Option) (*Client, error) {
	cfg := settings{timeout: DefaultTimeout}
	for _, opt := range opts {
		opt(&cfg)
	}

	bus, err := agentbus.Dial("upstream", connectURL, agentbus.WithTimeout(cfg.timeout))
	if err != nil {
		return nil, err
	}
	return &Client{bus: bus}, nil
}

// Close releases the socket.
func (c *Client) Close() error { return c.bus.Close() }

// Ping checks that the agent is answering.
func (c *Client) Ping() error {
	_, err := c.bus.Do(string(CommandPing), "")
	return err
}

// State reports whether the link to the hub is up.
func (c *Client) State() (State, error) {
	arg, err := c.bus.Do(string(CommandState), "")
	if err != nil {
		return "", err
	}
	st, err := ParseState(arg)
	return st, err
}

// Motion tells the hub that something moves in front of a camera, and returns
// how long the hub wants the camera for because of it. It fails while the link
// is down, and with a hub that takes no reports.
func (c *Client) Motion(camID string) (lease time.Duration, err error) {
	arg, err := c.bus.Do(string(CommandMotion), camID)
	if err != nil {
		return 0, err
	}
	return ParseLease(arg)
}

// Listening is how much of what is heard near a camera is listened to.
type Listening string

const (
	ListeningOff    Listening = "OFF"
	ListeningNoises Listening = "NOISES"
	// ListeningAll is the noises, and what people say.
	ListeningAll Listening = "ALL"
)

// Heard is one thing heard near a camera: a noise by its name, or words.
type Heard struct {
	// ID is unique for the camera, so that what is told twice is known once.
	ID     string        `json:"id"`
	At     time.Time     `json:"at"`
	Lasted time.Duration `json:"lasted"`

	// Noise is the name cams-api gives it, less its prefix: GLASS_BREAK.
	Noise    string `json:"noise,omitempty"`
	Text     string `json:"text,omitempty"`
	Language string `json:"language,omitempty"`

	// Confidence is how sure the model was, and Quality what the sound was
	// worth, both from 0 to 100.
	Confidence int `json:"confidence"`
	Quality    int `json:"quality"`
}

// Wanted is what the owner of a camera wants listened to near it.
type Wanted struct {
	Listening Listening `json:"listening"`

	// Ask is when to ask again, whether anything is heard or not.
	Ask time.Duration `json:"ask"`
}

// Hear tells the hub what was heard near a camera, or nothing, and returns what
// to listen to from now on. It fails while the link is down, and with a hub that
// is told nothing of the kind.
func (c *Client) Hear(camID string, sounds []Heard) (Wanted, error) {
	request, err := EncodeHear(camID, sounds)
	if err != nil {
		return Wanted{}, err
	}
	arg, err := c.bus.Do(string(CommandHear), request)
	if err != nil {
		return Wanted{}, err
	}
	return ParseWanted(arg)
}

type hearRequest struct {
	Camera string  `json:"camera"`
	Sounds []Heard `json:"sounds"`
}

// EncodeHear is the plain text form of what was heard near a camera: JSON, on
// one line.
func EncodeHear(camID string, sounds []Heard) (string, error) {
	encoded, err := json.Marshal(hearRequest{Camera: camID, Sounds: sounds})
	return string(encoded), err
}

// ParseHear recognises it. Its error quotes nothing of what was heard.
func ParseHear(arg string) (camID string, sounds []Heard, err error) {
	var request hearRequest
	if err := json.Unmarshal([]byte(arg), &request); err != nil || request.Camera == "" {
		return "", nil, fmt.Errorf("what was heard near a camera %w", errkind.ErrNotValid)
	}
	return request.Camera, request.Sounds, nil
}

// EncodeWanted is the plain text form of what to listen to.
func EncodeWanted(wanted Wanted) (string, error) {
	encoded, err := json.Marshal(wanted)
	return string(encoded), err
}

// ParseWanted recognises it. What it does not know is not taken for an order to
// listen.
func ParseWanted(token string) (Wanted, error) {
	var wanted Wanted
	if err := json.Unmarshal([]byte(token), &wanted); err != nil || wanted.Ask <= 0 {
		return Wanted{}, fmt.Errorf("what to listen to %w", errkind.ErrNotValid)
	}
	switch wanted.Listening {
	case ListeningOff, ListeningNoises, ListeningAll:
		return wanted, nil
	default:
		return Wanted{}, fmt.Errorf("listening to %q %w", wanted.Listening, errkind.ErrNotValid)
	}
}

// EncodeLease is the plain text form of a lease: whole seconds.
func EncodeLease(lease time.Duration) string {
	return strconv.FormatInt(int64(lease/time.Second), 10)
}

// ParseLease recognises it.
func ParseLease(token string) (time.Duration, error) {
	seconds, err := strconv.ParseUint(token, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("lease %q %w", token, errkind.ErrNotValid)
	}
	return time.Duration(seconds) * time.Second, nil
}

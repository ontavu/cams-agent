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
	"encoding/json"
	"fmt"
	"io"
	"io/ioutil"
	"os"
	"strings"
	"time"

	"github.com/ontavu/cams-agent/errkind"
	"github.com/ontavu/cams-agent/hearing"
	"github.com/ontavu/cams-agent/lanagent"
	"github.com/ontavu/cams-agent/upagent"
	"github.com/ontavu/cams-go-utils/utils"
)

const (
	DefaultScanPeriod      = 60
	DefaultRegisterPeriod  = 5
	DefaultCheckPeriod     = 10
	DefaultUpstreamTimeout = 30

	// DefaultControlAddr is where the agent reaches the hub: the agents' port of
	// the proxy in front of it, which routes each call by its service --
	// Registrar and Controller to the control plane, Uploader to the data
	// plane. So over TLS the media endpoint is the same address unless the
	// configuration names another.
	//
	// DefaultInsecureMediaAddr is the media endpoint under --insecure, where the
	// hub has no proxy and the two planes are two processes on two ports. They
	// are not interchangeable there: the control plane answers MediaUpload with
	// Unimplemented, so pointing the upload at it uploads nothing at all.
	DefaultControlAddr       = "127.0.0.1:6000"
	DefaultInsecureMediaAddr = "127.0.0.1:6001"

	// InsecureUser is the account of an agent dialling in cleartext that names
	// none. Over TLS there is no default: with a certificate the account is the
	// certificate's, and with a token the agent names none.
	InsecureUser = "plop"

	// maxTokenSize bounds what is read of a token file. A token is a line, and
	// a path mistyped as /dev/zero would otherwise be read until memory ran out.
	maxTokenSize = 16 << 10
)

// UpstreamConfig is the hub's control endpoint. Timeout, in seconds, bounds
// one registration call; the control stream itself has none, being long-lived
// by design.
type UpstreamConfig struct {
	Address string `json:"address"`
	Timeout int64  `json:"timeout"`
}

// MediaConfig is the hub's media endpoint. It has no timeout, unlike the
// control one: an upload is a stream that lasts as long as the camera plays,
// and its liveness comes from the gRPC keepalive. It used to share
// UpstreamConfig, so "media.timeout" was accepted and read by nothing; a file
// that still carries it loads, and the field is ignored as before.
type MediaConfig struct {
	// Address is empty unless configured: loadConfig puts the control address
	// there, or DefaultInsecureMediaAddr under --insecure.
	Address string `json:"address"`
}

// CameraConfig is one camera the configuration names; lanagent.CameraConfig
// says what each field means.
type CameraConfig struct {
	Address  string `json:"address"`
	UUID     string `json:"uuid,omitempty"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
}

// TLSConfig is how the agent checks who the hub is and, when it has a
// certificate rather than a token, proves who it is. One for both upstreams,
// which are two ports of one proxy. Each field is a path, so that a key never
// travels through a flag or a configuration file.
type TLSConfig struct {
	// CA is the authority the hub's certificate must chain to. Empty means the
	// system's pool, which is what a hub with a public certificate needs.
	CA string `json:"ca"`

	// Cert and Key are the agent's certificate and its key, the opt-in in place
	// of a token. Its one DNS name is what the agent names as its account: the
	// account itself for a hub before v0.6, and the agent's id for a hub that
	// signed it, which knows its owner and ignores what the agent names.
	Cert string `json:"cert"`
	Key  string `json:"key"`

	// ServerName is the name the hub's certificate must carry, when it is not the
	// host of the endpoints.
	ServerName string `json:"server_name"`
}

type AgentConfig struct {
	// User is the account the cameras are registered under, when the agent
	// names one. With a certificate it is the certificate's, and a different one
	// is refused; with a token it is empty, and one configured is refused; it is
	// only ever chosen freely over --insecure, where it defaults to InsecureUser.
	User string `json:"user"`

	// TokenFile is the path of the token the hub issued this agent, which is
	// sent on every call. EnvAgentToken gives the token itself instead; the
	// token is never a flag's value nor a value in this file.
	TokenFile string `json:"token_file"`

	// tokenInEnv says that EnvAgentToken, and not TokenFile, is where the token
	// comes from: the environment spoke after the file, and no flag after it.
	tokenInEnv bool

	// token is the token once read, by resolveCredential, and tokenFrom where
	// from: the file's path, or the variable's name. A BearerToken never prints,
	// and neither field is serialised.
	token     *utils.BearerToken
	tokenFrom string

	TLS TLSConfig `json:"tls"`

	// CameraUser and CameraPassword are the ONVIF credentials of the local
	// devices. They used to be package-level variables in globals.go.
	CameraUser     string `json:"camera_user"`
	CameraPassword string `json:"camera_password"`

	// GraceGenerations is how many discovery rounds a camera may be missing
	// from before it is forgotten. Zero disables the purge.
	GraceGenerations uint32 `json:"grace_generations"`

	DiscoverPatterns []string `json:"discover"`
	ScanPeriod       int64    `json:"scan_period"`
	CheckPeriod      int64    `json:"check_period"`
	RegisterPeriod   int64    `json:"register_period"`

	// RecordMotion has each camera's motion told to the hub, which then wants
	// the camera, and so records it, with nobody watching. False unless asked
	// for: until then nothing leaves the LAN that a person did not ask to see.
	RecordMotion bool `json:"record_motion"`

	// Listener is where the program that understands sound is, on this machine:
	// "unix:<path>", or a loopback address and a port. Each camera with a
	// microphone is then listened to once its owner says so on the hub. Empty
	// listens to nothing, whatever the hub says.
	Listener string `json:"listener"`

	// hearing is the way to it, once read by resolveListener.
	hearing *hearing.Client

	// Language is the one spoken in front of the cameras, as a BCP 47 tag, which
	// the listener is told. Empty leaves it to the listener.
	Language string `json:"language"`

	Interfaces []string       `json:"interfaces"`
	Cameras    []CameraConfig `json:"cameras"`

	UpstreamControl UpstreamConfig `json:"control"`
	UpstreamMedia   MediaConfig    `json:"media"`
}

func DefaultConfig() AgentConfig {
	return AgentConfig{
		CameraUser:       "admin",
		DiscoverPatterns: []string{"!lo", "!docker.*", ".*"},
		ScanPeriod:       DefaultScanPeriod,
		CheckPeriod:      DefaultCheckPeriod,
		RegisterPeriod:   DefaultRegisterPeriod,
		UpstreamControl:  UpstreamConfig{Address: DefaultControlAddr, Timeout: DefaultUpstreamTimeout},
	}
}

func (cfg *AgentConfig) LoadFile(path string) error {
	if fin, err := os.Open(path); err != nil {
		return fmt.Errorf("open: %w", err)
	} else {
		defer fin.Close()
		if encoded, err := ioutil.ReadAll(fin); err != nil {
			return fmt.Errorf("read: %w", err)
		} else {
			return cfg.LoadBytes(encoded)
		}
	}
}

func (cfg *AgentConfig) LoadBytes(encoded []byte) error {
	if err := json.NewDecoder(bytes.NewReader(encoded)).Decode(cfg); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

func (cfg *AgentConfig) LoadString(encoded string) error {
	if err := json.NewDecoder(strings.NewReader(encoded)).Decode(cfg); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

// Where the ONVIF credentials come from, with the same two names cams-agent-cli
// takes them under: there is one vocabulary for this on the wire and there
// should be one here.
//
// The environment rather than a flag, because a password on a command line is
// visible in ps to every user of the machine and lands in the shell history;
// and rather than the configuration file alone, because a deployment hands a
// container its secrets as environment and should not have to write a file to
// do it. There is no default password and there must not be one -- a
// compiled-in credential is published with the source and stays in its history,
// where deleting the line does not reach.
const (
	EnvCamUser     = "CAMS_ONVIF_USER"
	EnvCamPassword = "CAMS_ONVIF_PASSWORD"
)

// EnvAgentToken is the token the hub issued this agent, for the same two
// reasons: a token on a command line is visible in ps, and a container is handed
// its secrets as environment. The configuration names a file instead.
const EnvAgentToken = "CAMS_AGENT_TOKEN"

// resolveListener reads where the listener is. One that is not on this machine
// stops the agent when it starts, and not the day somebody asks to listen.
func (cfg *AgentConfig) resolveListener() error {
	if cfg.Listener == "" {
		return nil
	}
	client, err := hearing.New(cfg.Listener)
	if err != nil {
		return err
	}
	cfg.hearing = client
	return nil
}

// LoadEnv applies what the environment says, over whatever is already there.
//
// Only the credentials: everything else a deployment varies is either a flag or
// a line in the configuration file, and both of those are visible in a way an
// environment variable is not. An unset variable changes nothing, and neither
// does an empty one, so that a configuration file remains a complete answer on a
// machine where nobody exports anything.
//
// The token is only noted here, and read by resolveCredential with the rest of
// the credential, so that its value is never held as a string.
func (cfg *AgentConfig) LoadEnv() {
	if user, set := os.LookupEnv(EnvCamUser); set && user != "" {
		cfg.CameraUser = user
	}
	if password, set := os.LookupEnv(EnvCamPassword); set && password != "" {
		cfg.CameraPassword = password
	}
	if token, set := os.LookupEnv(EnvAgentToken); set && token != "" {
		cfg.TokenFile, cfg.tokenInEnv = "", true
	}
}

// readToken reads the token from where the configuration says, if it says, and
// refuses an empty one or one that is not a token. It is read once, at start:
// replacing it takes a restart.
func (cfg *AgentConfig) readToken() error {
	var raw, from string
	switch {
	case cfg.TokenFile != "":
		content, err := readSmall(cfg.TokenFile, maxTokenSize)
		if err != nil {
			return fmt.Errorf("token file: %w", err)
		}
		raw, from = string(content), cfg.TokenFile
	case cfg.tokenInEnv:
		raw, from = os.Getenv(EnvAgentToken), EnvAgentToken
	default:
		return nil
	}

	// Trimmed of the whitespace around it, a file's final newline above all.
	// Neither refusal carries the token.
	token, err := utils.NewBearerToken(raw)
	if err != nil {
		return fmt.Errorf("token from %s: %w", from, err)
	}
	cfg.token, cfg.tokenFrom = token, from
	return nil
}

// readSmall reads a file that is refused if it holds more than limit bytes.
func readSmall(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		// Opened for reading, so a failed close loses nothing that was read.
		if cerr := f.Close(); cerr != nil {
			utils.Logger.Warn().Err(cerr).Str("path", path).Msg("close")
		}
	}()
	content, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if int64(len(content)) > limit {
		return nil, fmt.Errorf("%s holds more than %d bytes, %w for a token",
			path, limit, errkind.ErrNotValid)
	}
	return content, nil
}

// lan projects the configuration onto what the LAN agent needs. The agent has
// its own struct, without serialisation tags, so the on-disk format stays here.
func (cfg *AgentConfig) lan() lanagent.Config {
	cameras := make([]lanagent.CameraConfig, 0, len(cfg.Cameras))
	for _, cam := range cfg.Cameras {
		cameras = append(cameras, lanagent.CameraConfig{
			Address:  cam.Address,
			UUID:     cam.UUID,
			User:     cam.User,
			Password: cam.Password,
		})
	}

	return lanagent.Config{
		User:             cfg.CameraUser,
		Password:         cfg.CameraPassword,
		Interfaces:       cfg.Interfaces,
		DiscoverPatterns: cfg.DiscoverPatterns,
		Cameras:          cameras,
		ScanPeriod:       cfg.GetScanPeriod(),
		CheckPeriod:      cfg.GetCheckPeriod(),
		GraceGenerations: cfg.GraceGenerations,
	}
}

// upstream projects the configuration onto what the upstream agent needs.
func (cfg *AgentConfig) upstream(dial upagent.Dialer) upagent.Config {
	return upagent.Config{
		User:           cfg.User,
		ControlAddress: cfg.UpstreamControl.Address,
		Dial:           dial,
		RegisterPeriod: time.Duration(cfg.RegisterPeriod) * time.Second,
		RequestTimeout: time.Duration(cfg.UpstreamControl.Timeout) * time.Second,
	}
}

func (cfg *AgentConfig) GetScanPeriod() time.Duration {
	return time.Duration(cfg.ScanPeriod) * time.Second
}

func (cfg *AgentConfig) GetCheckPeriod() time.Duration {
	return time.Duration(cfg.CheckPeriod) * time.Second
}

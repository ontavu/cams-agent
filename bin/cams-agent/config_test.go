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
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ontavu/cams-agent/lanagent"
)

// TestMain keeps the tests from the token of whoever runs them: one in the
// environment would be read by every loadConfig here, and refused beside
// --insecure or a certificate. The tests that want one set it themselves.
func TestMain(m *testing.M) {
	if err := os.Unsetenv(EnvAgentToken); err != nil {
		fmt.Fprintf(os.Stderr, "unset %s: %v\n", EnvAgentToken, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

var encoded = `{
    "discover": ["eth.*", "enp.*", "!wl.*", "!lo"],
    "scan_period": 5,
    "check_period": 5,
    "register_period": 5,
    "interfaces": [ "eno0" ],
    "cameras": [
        {"address": "127.0.0.1", "uuid": "garage", "user":"admin" },
        {"address": "127.0.0.2", "user":"admin" }
    ],
    "control": {"address": "127.0.0.1:6000", "timeout": 10},
    "media": {"address": "127.0.0.1:6000", "timeout": 10}
}`

func assertValue[T comparable](t *testing.T, decoded, expected T) {
	if expected != decoded {
		t.Fatal("diff", expected, decoded)
	}
}

func assertArrays[T comparable](t *testing.T, decoded, expected []T) {
	if len(expected) != len(decoded) {
		t.Fatal(len(expected), len(decoded))
	}
	for i := 0; i < len(expected); i++ {
		assertValue(t, expected[i], decoded[i])
	}
}

func assertConfig(t *testing.T, decoded, expected AgentConfig) {
	assertValue(t, decoded.ScanPeriod, expected.ScanPeriod)
	assertValue(t, decoded.CheckPeriod, expected.CheckPeriod)
	assertArrays(t, decoded.DiscoverPatterns, expected.DiscoverPatterns)
	assertValue(t, decoded.UpstreamControl, expected.UpstreamControl)
	assertValue(t, decoded.UpstreamMedia, expected.UpstreamMedia)
	assertArrays(t, decoded.Interfaces, expected.Interfaces)
	assertArrays(t, decoded.Cameras, expected.Cameras)
}

func TestConfig_FromEmpty(t *testing.T) {
	var cfg AgentConfig
	if err := cfg.LoadString(encoded); err != nil {
		t.Fatal(err)
	}
	assertConfig(t, cfg, AgentConfig{
		DiscoverPatterns: []string{"eth.*", "enp.*", "!wl.*", "!lo"},
		ScanPeriod:       5,
		CheckPeriod:      5,
		RegisterPeriod:   5,
		Interfaces:       []string{"eno0"},
		Cameras: []CameraConfig{
			{Address: "127.0.0.1", UUID: "garage", User: "admin"},
			{Address: "127.0.0.2", User: "admin"},
		},
		UpstreamControl: UpstreamConfig{Address: "127.0.0.1:6000", Timeout: 10},
		UpstreamMedia:   MediaConfig{Address: "127.0.0.1:6000"},
	})
}

// TestConfig_Override validates that the arrays are not appended when values
// are present in the encoded form
func TestConfig_Override(t *testing.T) {
	cfg := AgentConfig{
		DiscoverPatterns: []string{"x", "y"},
		ScanPeriod:       17,
		CheckPeriod:      18,
		RegisterPeriod:   19,
		Interfaces:       []string{"xxxx"},
		Cameras: []CameraConfig{
			{Address: "127.0.0.1", User: "x"},
			{Address: "127.0.0.2", User: "y"},
			{Address: "127.0.0.2", User: "Z"},
		},
		UpstreamControl: UpstreamConfig{Address: "127.0.0.1:6001", Timeout: 10},
		UpstreamMedia:   MediaConfig{Address: "127.0.0.1:6001"},
	}
	if err := cfg.LoadString(encoded); err != nil {
		t.Fatal(err)
	}

	assertConfig(t, cfg, AgentConfig{
		DiscoverPatterns: []string{"eth.*", "enp.*", "!wl.*", "!lo"},
		ScanPeriod:       5,
		CheckPeriod:      5,
		RegisterPeriod:   5,
		Interfaces:       []string{"eno0"},
		Cameras: []CameraConfig{
			{Address: "127.0.0.1", UUID: "garage", User: "admin"},
			{Address: "127.0.0.2", User: "admin"},
		},
		UpstreamControl: UpstreamConfig{Address: "127.0.0.1:6000", Timeout: 10},
		UpstreamMedia:   MediaConfig{Address: "127.0.0.1:6000"},
	})
}

// Through the proxy the uploads go to the control address, which routes them.
// Without it -- under --insecure -- the defaults used to name one endpoint for
// both, which sent every upload to the control plane, whose MediaUpload answers
// Unimplemented; they must name two.
func TestLoadConfig_TheMediaDefaultsFollowTheProxy(t *testing.T) {
	cfg, err := loadConfig(agentFlags{insecure: true})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.UpstreamControl.Address != DefaultControlAddr || cfg.UpstreamMedia.Address != DefaultInsecureMediaAddr {
		t.Fatalf("under --insecure: control %q and media %q, want %q and %q",
			cfg.UpstreamControl.Address, cfg.UpstreamMedia.Address, DefaultControlAddr, DefaultInsecureMediaAddr)
	}

	p := newAgentPKI(t)
	cfg, err = loadConfig(agentFlags{control: "hub.example:6000", tls: p.agentFiles(t, "sandbox")})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.UpstreamMedia.Address != "hub.example:6000" {
		t.Fatalf("over TLS: media %q, want the control address", cfg.UpstreamMedia.Address)
	}
}

// The order the four sources resolve in, which is the whole contract of
// loadConfig: defaults, then the file, then the environment, then the flags.
func TestLoadConfig_PrecedenceIsDefaultsFileEnvFlags(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.json")
	body := `{"user":"from-file","camera_user":"from-file","camera_password":"from-file",
	          "control":{"address":"127.0.0.1:7000"},"media":{"address":"127.0.0.1:7001"}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("writing the fixture: %v", err)
	}

	t.Setenv(EnvCamUser, "from-env")
	t.Setenv(EnvCamPassword, "from-env")

	cfg, err := loadConfig(agentFlags{config: path, user: "from-flag", control: "127.0.0.1:8000", insecure: true})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	// The flag beats the file.
	if cfg.User != "from-flag" {
		t.Errorf("user is %q, the flag said from-flag", cfg.User)
	}
	if cfg.UpstreamControl.Address != "127.0.0.1:8000" {
		t.Errorf("control is %q, the flag said 127.0.0.1:8000", cfg.UpstreamControl.Address)
	}
	// The environment beats the file, for the two it carries and no others.
	if cfg.CameraUser != "from-env" || cfg.CameraPassword != "from-env" {
		t.Errorf("credentials are %q/%q, the environment said from-env",
			cfg.CameraUser, cfg.CameraPassword)
	}
	// The file beats the defaults where nothing above it spoke.
	if cfg.UpstreamMedia.Address != "127.0.0.1:7001" {
		t.Errorf("media is %q, the file said 127.0.0.1:7001", cfg.UpstreamMedia.Address)
	}
}

// An unset variable changes nothing. Otherwise a configuration file would stop
// being a complete answer on a machine where nobody exports anything, which is
// most of them.
func TestLoadConfig_TheEnvironmentOnlySpeaksWhenItIsSet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.json")
	if err := os.WriteFile(path,
		[]byte(`{"camera_user":"from-file","camera_password":"from-file"}`), 0o600); err != nil {
		t.Fatalf("writing the fixture: %v", err)
	}

	t.Setenv(EnvCamUser, "")
	t.Setenv(EnvCamPassword, "")

	cfg, err := loadConfig(agentFlags{config: path, insecure: true})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.CameraUser != "from-file" || cfg.CameraPassword != "from-file" {
		t.Errorf("credentials are %q/%q; an empty variable overrode the file",
			cfg.CameraUser, cfg.CameraPassword)
	}
}

// Without a proxy the two upstreams are two processes. The control plane answers
// MediaUpload with Unimplemented, so an agent pointed at one address for both
// uploads nothing and reports nothing about why -- which is a failure worth
// refusing at start-up rather than diagnosing from a silent camera. Through the
// proxy, one address is the norm.
func TestLoadConfig_RefusesOneAddressForBothUpstreams(t *testing.T) {
	if _, err := loadConfig(agentFlags{control: "127.0.0.1:6000", media: "127.0.0.1:6000", insecure: true}); err == nil {
		t.Fatal("one address for control and media was accepted under --insecure")
	}
	p := newAgentPKI(t)
	if _, err := loadConfig(agentFlags{control: "127.0.0.1:6000", media: "127.0.0.1:6000",
		tls: p.agentFiles(t, "sandbox")}); err != nil {
		t.Fatalf("one address through the proxy was refused: %v", err)
	}

	// And the defaults are not that mistake.
	if _, err := loadConfig(agentFlags{insecure: true}); err != nil {
		t.Fatalf("the defaults are refused: %v", err)
	}
}

// A path that is not there is a failure to start, not a silent fall back to the
// defaults: somebody who passed --config meant the file to be read.
func TestLoadConfig_RefusesAMissingFile(t *testing.T) {
	if _, err := loadConfig(agentFlags{config: filepath.Join(t.TempDir(), "absent.json"), insecure: true}); err == nil {
		t.Fatal("a missing configuration file was accepted")
	}
}

// Every field of a configured camera reaches the LAN agent, beside the agent's
// own credentials, which the camera falls back to.
func TestConfig_LanCarriesTheCameras(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CameraUser, cfg.CameraPassword = "admin", "agent-secret"
	cfg.Cameras = []CameraConfig{
		{Address: "192.168.1.64", UUID: "garage", User: "viewer", Password: "camera-secret"},
	}

	lan := cfg.lan()

	want := lanagent.CameraConfig{
		Address: "192.168.1.64", UUID: "garage", User: "viewer", Password: "camera-secret",
	}
	if len(lan.Cameras) != 1 || lan.Cameras[0] != want {
		t.Fatalf("cameras = %+v, want [%+v]", lan.Cameras, want)
	}
	if lan.User != "admin" || lan.Password != "agent-secret" {
		t.Fatalf("agent credentials = %q/%q", lan.User, lan.Password)
	}
}

// The LAN agent refuses a pattern that is not one, so the defaults have to be
// patterns it accepts.
func TestConfig_DefaultsAreAcceptedByTheLanAgent(t *testing.T) {
	cfg := DefaultConfig()
	url := fmt.Sprintf("inproc://cams/test/%s-%d", t.Name(), time.Now().UnixNano())
	lan, err := lanagent.New(cfg.lan(), nil, url)
	if err != nil {
		t.Fatalf("lanagent.New with the defaults: %v", err)
	}
	if err := lan.Close(); err != nil {
		t.Errorf("agent close: %v", err)
	}
}

// A camera is listened to only where the configuration says who does it, and
// that is this machine: the agent does not start with another.
func TestLoadConfig_TheListenerIsOnThisMachine(t *testing.T) {
	load := func(listener string) (AgentConfig, error) {
		file := filepath.Join(t.TempDir(), "agent.json")
		if err := os.WriteFile(file, fmt.Appendf(nil, `{"listener": %q}`, listener), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadConfig(agentFlags{config: file, insecure: true})
	}
	if cfg, err := load(""); err != nil || cfg.hearing != nil {
		t.Errorf("no listener: %v, %v", cfg.hearing, err)
	}
	if cfg, err := load("127.0.0.1:7070"); err != nil || cfg.hearing == nil {
		t.Errorf("a listener: %v, %v", cfg.hearing, err)
	}
	if _, err := load("192.168.1.20:7070"); err == nil {
		t.Error("the sound would leave the machine")
	}
}

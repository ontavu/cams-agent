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

package lanagent

import (
	"errors"
	"strings"
	"testing"

	"github.com/ontavu/cams-agent/errkind"
	"github.com/ontavu/onvif/v2/networking"
)

// hubAccepts is the hub's rule for a camera's identifier, copied here because
// the agent cannot import the hub: cams-hub's go/view/names, SafeStreamID, and
// its C++ twin. A key the hub refuses is a camera nobody ever watches, so
// every key the agent makes is held to it below.
func hubAccepts(id string) bool {
	if id == "" || len(id) > 128 || id == "." || id == ".." {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// The vectors of cameraKey. A key is a camera's identity at the hub -- the
// agent it is bound to, its archive, whom it is shared with -- so a vector is
// never changed and never removed: a key that moved would be another camera.
// The suffixes are the first twelve hex digits of `printf %s REST | sha256sum`,
// REST being what is left once the prefix and the braces are gone.
var keyVectors = []struct {
	name     string
	reported string
	want     string
}{
	// What ONVIF mandates, and what every camera met so far reports.
	{"urn:uuid", "urn:uuid:00000700-0013-0008-0203-ec71db76e907", "00000700-0013-0008-0203-ec71db76e907"},
	// What WS-Discovery recommends instead, and some devices follow.
	{"uuid", "uuid:00000700-0013-0008-0203-ec71db76e907", "00000700-0013-0008-0203-ec71db76e907"},
	{"bare", "00000700-0013-0008-0203-ec71db76e907", "00000700-0013-0008-0203-ec71db76e907"},
	// One device, whatever the case it writes its identifier in.
	{"upper case", "urn:uuid:00000700-0013-0008-0203-EC71DB76E907", "00000700-0013-0008-0203-ec71db76e907"},
	{"upper case prefix", "URN:UUID:00000700-0013-0008-0203-ec71db76e907", "00000700-0013-0008-0203-ec71db76e907"},
	{"braces", "{00000700-0013-0008-0203-EC71DB76E907}", "00000700-0013-0008-0203-ec71db76e907"},
	{"prefix and braces", "urn:uuid:{00000700-0013-0008-0203-ec71db76e907}", "00000700-0013-0008-0203-ec71db76e907"},
	{"blanks around", " \turn:uuid:00000700-0013-0008-0203-ec71db76e907\r\n", "00000700-0013-0008-0203-ec71db76e907"},

	// No UUID, and nothing the hub refuses: kept as the device wrote it.
	{"a name", "front-door", "front-door"},
	{"a name, its case kept", "Cam.1_A", "Cam.1_A"},
	{"a name behind the prefix", "urn:uuid:cam-1", "cam-1"},
	{"exactly as long as the hub takes", strings.Repeat("a", 128), strings.Repeat("a", 128)},

	// What the hub refuses: cleaned, and told apart by its hash.
	{"a MAC address", "00:11:22:33:44:55", "00-11-22-33-44-55-66fd6ef831e4"},
	{"a blank inside", "front door", "front-door-7279998f9446"},
	{"not ASCII", "caméra salon", "cam-ra-salon-ae3cd42613ca"},
	{"nothing the hub takes", "日本", "cf2abf0c5be3"},
	{"a dot", ".", ".-cdb4ee2aea69"},
	{"two dots", "..", "..-5ec1f7e700f3"},
	{"one too long", strings.Repeat("a", 129), strings.Repeat("a", 115) + "-c12cb024a2e5"},
	{"far too long", strings.Repeat("a", 200), strings.Repeat("a", 115) + "-c2a908d98f5d"},
}

func TestCameraKey_Vectors(t *testing.T) {
	for _, v := range keyVectors {
		t.Run(v.name, func(t *testing.T) {
			got, err := cameraKey(v.reported)
			if err != nil {
				t.Fatalf("cameraKey(%q): %v", v.reported, err)
			}
			if got != v.want {
				t.Fatalf("cameraKey(%q) = %q, want %q", v.reported, got, v.want)
			}
			if !hubAccepts(got) {
				t.Fatalf("cameraKey(%q) = %q, which the hub refuses", v.reported, got)
			}
		})
	}
}

// A key is given to the hub in place of what the device said, so a key is its
// own: naming a camera by its key, in a configuration or a second time round,
// names the same camera.
func TestCameraKey_AKeyIsItsOwnKey(t *testing.T) {
	for _, v := range keyVectors {
		got, err := cameraKey(v.want)
		if err != nil || got != v.want {
			t.Errorf("cameraKey(%q) = %q, %v: want it unchanged", v.want, got, err)
		}
	}
}

func TestCameraKey_NothingToNameItBy(t *testing.T) {
	for _, reported := range []string{"", "  \t\n", "urn:uuid:", "uuid:", "{}", "urn:uuid:{ }"} {
		got, err := cameraKey(reported)
		if !errors.Is(err, errkind.ErrNotValid) {
			t.Errorf("cameraKey(%q) = %q, %v: want ErrNotValid", reported, got, err)
		}
	}
}

// Two devices that differ only where the hub takes no character are two
// cameras: cleaning them alone would make them one.
func TestCameraKey_CleaningMergesNoTwoDevices(t *testing.T) {
	a, errA := cameraKey("00:11:22:33:44:55")
	b, errB := cameraKey("00 11 22 33 44 55")
	if errA != nil || errB != nil {
		t.Fatalf("cameraKey: %v, %v", errA, errB)
	}
	if a == b {
		t.Fatalf("both devices got the key %q", a)
	}
}

// What discovery reports is a device's own word, which the hub would refuse as
// it comes: the camera is known, and registered, under its key, and the device
// is still spoken to under the identifier it gave.
func TestDiscovered_KnownUnderItsKey(t *testing.T) {
	const reported = "urn:uuid:00000700-0013-0008-0203-EC71DB76E907"
	network := newFakeNetwork()
	lan := newStaticAgent(t, Config{}, network, &fakeFactory{})

	lan.learnAllCamerasSync(roundCtx(t), 1, []networking.ClientInfo{
		{Xaddr: "192.168.1.70", Uuid: reported},
	})

	if got := lan.Cameras(); len(got) != 1 || got[0] != "00000700-0013-0008-0203-ec71db76e907" {
		t.Fatalf("cameras = %v, want the bare UUID in lower case", got)
	}
	if calls := network.contacted(); len(calls) != 1 || calls[0].info.Uuid != reported {
		t.Fatalf("contacted %+v, want once, under the identifier the device reported", calls)
	}
}

// A device need not write its identifier alike twice. Told again another way,
// it is the camera already known, and is not contacted for it.
func TestDiscovered_AnotherSpellingIsTheSameCamera(t *testing.T) {
	network := newFakeNetwork()
	factory := &fakeFactory{}
	lan := newStaticAgent(t, Config{}, network, factory)

	lan.learnAllCamerasSync(roundCtx(t), 1, []networking.ClientInfo{
		{Xaddr: "192.168.1.70", Uuid: "urn:uuid:00000700-0013-0008-0203-ec71db76e907"},
	})
	lan.learnAllCamerasSync(roundCtx(t), 2, []networking.ClientInfo{
		{Xaddr: "192.168.1.70", Uuid: "uuid:{00000700-0013-0008-0203-EC71DB76E907}"},
	})

	if got := lan.Cameras(); len(got) != 1 {
		t.Fatalf("cameras = %v, want one", got)
	}
	if calls := network.contacted(); len(calls) != 1 {
		t.Fatalf("contacted %d times, want once: a known camera is left to its agent", len(calls))
	}
	if built := factory.built(); len(built) != 1 {
		t.Fatalf("%d camera agents built, want one", len(built))
	}
}

// A device whose identifier the hub would refuse outright is a camera all the
// same, and not one the agent gives up on.
func TestDiscovered_AnIdentifierTheHubRefusesIsStillACamera(t *testing.T) {
	lan := newStaticAgent(t, Config{}, newFakeNetwork(), &fakeFactory{})

	lan.learnAllCamerasSync(roundCtx(t), 1, []networking.ClientInfo{
		{Xaddr: "192.168.1.70", Uuid: "00:11:22:33:44:55"},
	})

	if got := lan.Cameras(); len(got) != 1 || got[0] != "00-11-22-33-44-55-66fd6ef831e4" {
		t.Fatalf("cameras = %v", got)
	}
}

// A configured camera with no uuid is named by its device, like a discovered
// one, and so under the same key.
func TestStatic_WithoutAUUIDIsKnownUnderItsDevicesKey(t *testing.T) {
	network := newFakeNetwork()
	network.uuids["192.168.1.64"] = "urn:uuid:00000700-0013-0008-0203-EC71DB76E907"
	lan := newStaticAgent(t, Config{
		Cameras: []CameraConfig{{Address: "192.168.1.64"}},
	}, network, &fakeFactory{})

	lan.learnStaticCamerasSync(roundCtx(t), 1)

	if got := lan.Cameras(); len(got) != 1 || got[0] != "00000700-0013-0008-0203-ec71db76e907" {
		t.Fatalf("cameras = %v, want the bare UUID in lower case", got)
	}
}

// A configured uuid is its operator's word, and the camera's key as written:
// nothing is made of it, not even a UUID's lower case.
func TestStatic_AConfiguredUUIDIsTheKeyAsWritten(t *testing.T) {
	const written = "00000700-0013-0008-0203-EC71DB76E907"
	lan := newStaticAgent(t, Config{
		Cameras: []CameraConfig{{Address: "192.168.1.64", UUID: written}},
	}, newFakeNetwork(), &fakeFactory{})

	lan.learnStaticCamerasSync(roundCtx(t), 1)

	if got := lan.Cameras(); len(got) != 1 || got[0] != written {
		t.Fatalf("cameras = %v, want [%s]", got, written)
	}
}

// A configured uuid the hub would refuse is refused when the agent starts,
// with the reason: learned, its camera would be refused at every registration,
// for as long as the agent runs.
func TestNew_RefusesAConfiguredUUIDTheHubWouldRefuse(t *testing.T) {
	for _, uuid := range []string{
		"urn:uuid:00000700-0013-0008-0203-ec71db76e907",
		"00:11:22:33:44:55",
		"caméra",
		"..",
		strings.Repeat("a", 129),
	} {
		lan, err := New(Config{Cameras: []CameraConfig{{Address: "192.168.1.64", UUID: uuid}}}, nil, testURL(t))
		if err == nil {
			if cerr := lan.Close(); cerr != nil {
				t.Errorf("agent close: %v", cerr)
			}
			t.Errorf("New accepted the uuid %q", uuid)
			continue
		}
		if !strings.Contains(err.Error(), "A-Z a-z 0-9") {
			t.Errorf("New refused the uuid %q without saying what one may hold: %v", uuid, err)
		}
	}
}

// The camera is built under its key, which is what its upload names it by: a
// camera registered under one name and uploaded under another is refused at
// the hub's door, where an upload is checked against the registration.
func TestLearn_TheCameraIsBuiltUnderItsKey(t *testing.T) {
	factory := &fakeFactory{}
	lan := newStaticAgent(t, Config{}, newFakeNetwork(), factory)

	lan.learnAllCamerasSync(roundCtx(t), 1, []networking.ClientInfo{
		{Xaddr: "192.168.1.70", Uuid: "urn:uuid:00000700-0013-0008-0203-EC71DB76E907"},
	})

	if got := factory.builtAs(); len(got) != 1 || got[0] != "00000700-0013-0008-0203-ec71db76e907" {
		t.Fatalf("built as %v, want once, under the key", got)
	}
}

// A probe reply whose endpoint reference names nothing is one that carried
// none: the device is asked for its own, as it is when discovery reports no
// identifier at all, and not given up on at every round.
func TestDiscovered_AnIdentifierThatNamesNothingIsAskedOfTheDevice(t *testing.T) {
	network := newFakeNetwork()
	network.uuids["192.168.1.70"] = "urn:uuid:00000700-0013-0008-0203-ec71db76e907"
	lan := newStaticAgent(t, Config{}, network, &fakeFactory{})

	lan.learnAllCamerasSync(roundCtx(t), 1, []networking.ClientInfo{
		{Xaddr: "192.168.1.70", Uuid: "urn:uuid:"},
	})

	if calls := network.contacted(); len(calls) != 1 || calls[0].info.Uuid != "" {
		t.Fatalf("contacted %+v, want once, with no identifier to go by", calls)
	}
	if got := lan.Cameras(); len(got) != 1 || got[0] != "00000700-0013-0008-0203-ec71db76e907" {
		t.Fatalf("cameras = %v, want the one the device named", got)
	}
}

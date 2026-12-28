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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/onvif/v2/device"
	"github.com/ontavu/onvif/v2/networking"
	"github.com/ontavu/onvif/v2/sdk"
	"github.com/ontavu/onvif/v2/xsd"
	"github.com/ontavu/onvif/v2/xsd/onvif"
	"github.com/rs/zerolog"
)

// fakeNames is a device as far as its name goes. A nil list of scopes and an
// empty hostname are refused, the way a device that does not implement a call
// answers; silent makes GetScopes wait for the caller to give up.
type fakeNames struct {
	scopes   []string
	hostname string
	silent   bool
}

func (f fakeNames) GetScopes(ctx context.Context, _ device.GetScopes) (device.GetScopesResponse, error) {
	var reply device.GetScopesResponse
	if f.silent {
		<-ctx.Done()
		return reply, ctx.Err()
	}
	if f.scopes == nil {
		return reply, errors.New("refused")
	}
	for _, item := range f.scopes {
		reply.Scopes = append(reply.Scopes, onvif.Scope{ScopeItem: xsd.AnyURI(item)})
	}
	return reply, nil
}

func (f fakeNames) GetHostname(ctx context.Context, _ device.GetHostname) (device.GetHostnameResponse, error) {
	var reply device.GetHostnameResponse
	if err := ctx.Err(); err != nil {
		return reply, err
	}
	if f.hostname == "" {
		return reply, errors.New("refused")
	}
	reply.HostnameInformation.Name = xsd.Token(f.hostname)
	return reply, nil
}

func TestDeviceName(t *testing.T) {
	const scope = "onvif://www.onvif.org/name/"
	for _, tc := range []struct {
		name string
		dev  fakeNames
		want string
	}{
		{"the name scope", fakeNames{
			scopes:   []string{"onvif://www.onvif.org/type/video", scope + "Front%20door"},
			hostname: "ipc",
		}, "Front door"},
		{"a prefix in another case", fakeNames{scopes: []string{"ONVIF://www.onvif.org/Name/Entr%C3%A9e"}}, "Entrée"},
		{"an empty one first", fakeNames{scopes: []string{scope, scope + "Hall"}}, "Hall"},
		{"a broken encoding", fakeNames{scopes: []string{scope + "100%"}}, "100%"},
		{"blanks", fakeNames{scopes: []string{scope + "%20%20"}, hostname: "ipc-7"}, "ipc-7"},
		{"not UTF-8", fakeNames{scopes: []string{scope + "%FF%FEdoor"}}, "door"},
		{"nothing visible", fakeNames{scopes: []string{scope + "%20%C2%A0%E2%80%8B%E2%80%AE"}, hostname: "ipc-7"}, "ipc-7"},
		{"nothing visible, twice", fakeNames{scopes: []string{scope + "%E2%80%8B"}, hostname: "\u202e"}, ""},
		{"nothing visible before the cut", fakeNames{
			scopes: []string{scope + strings.Repeat("%E2%80%8B", 256) + "x"}, hostname: "ipc-7",
		}, "ipc-7"},
		{"format characters beside visible ones", fakeNames{
			scopes: []string{scope + "%F0%9F%91%A8%E2%80%8D%F0%9F%91%A9"},
		}, "\U0001F468\u200d\U0001F469"},
		{"control characters", fakeNames{scopes: []string{scope + "a%0Ab%00"}}, "ab"},
		{"too long", fakeNames{scopes: []string{scope + strings.Repeat("x", 10000)}}, strings.Repeat("x", 256)},
		{"too long, counted in characters", fakeNames{scopes: []string{scope + strings.Repeat("é", 300)}}, strings.Repeat("é", 256)},
		{"cut before a blank", fakeNames{scopes: []string{scope + strings.Repeat("x", 255) + "%20y"}}, strings.Repeat("x", 255)},
		{"a hostname to clean", fakeNames{scopes: []string{}, hostname: " ipc\n-7 "}, "ipc-7"},
		{"scopes refused", fakeNames{hostname: "ipc-7"}, "ipc-7"},
		{"both refused", fakeNames{}, ""},
		{"scopes never answered", fakeNames{silent: true, hostname: "ipc-7"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			if got := deviceName(ctx, tc.dev); got != tc.want {
				t.Fatalf("deviceName = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCleanName_IsACopy: a name that shared the bytes it was cut from would hold
// the whole answer in memory for as long as the camera is known.
func TestCleanName_IsACopy(t *testing.T) {
	answer := "Front door"
	if got := cleanName(answer); got != answer || unsafe.StringData(got) == unsafe.StringData(answer) {
		t.Fatalf("cleanName(%q) = %q, over the same bytes", answer, got)
	}
}

// soapDevice is a real device's side of the calls a name takes: it opens as a
// media device does, and answers GetScopes and GetHostname with those bodies.
func soapDevice(t *testing.T, scopes, hostname string) sdk.Appliance {
	t.Helper()
	const envelope = `<?xml version="1.0" encoding="UTF-8"?>` +
		`<env:Envelope xmlns:env="http://www.w3.org/2003/05/soap-envelope"` +
		` xmlns:tds="http://www.onvif.org/ver10/device/wsdl"` +
		` xmlns:tt="http://www.onvif.org/ver10/schema"><env:Body>%s</env:Body></env:Envelope>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("request: %v", err)
		}
		body := ""
		switch asked := string(request); {
		case strings.Contains(asked, "GetSystemDateAndTime"):
			body = `<tds:GetSystemDateAndTimeResponse/>`
		case strings.Contains(asked, "GetCapabilities"):
			body = `<tds:GetCapabilitiesResponse><tds:Capabilities>` +
				`<tt:Device><tt:XAddr>http://` + r.Host + `/device</tt:XAddr></tt:Device>` +
				`<tt:Media><tt:XAddr>http://` + r.Host + `/media</tt:XAddr></tt:Media>` +
				`</tds:Capabilities></tds:GetCapabilitiesResponse>`
		case strings.Contains(asked, "GetScopes"):
			body = `<tds:GetScopesResponse>` + scopes + `</tds:GetScopesResponse>`
		case strings.Contains(asked, "GetHostname"):
			body = `<tds:GetHostnameResponse>` + hostname + `</tds:GetHostnameResponse>`
		}
		w.Header().Set("Content-Type", "application/soap+xml")
		if _, err := fmt.Fprintf(w, envelope, body); err != nil {
			t.Errorf("answer: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	dev, err := sdk.NewDevice(context.Background(),
		networking.ClientInfo{Xaddr: strings.TrimPrefix(srv.URL, "http://")}, networking.ClientAuth{}, nil)
	if err != nil {
		t.Fatalf("NewDevice: %v", err)
	}
	return dev
}

// TestAskName_LogsNothingOfTheAnswer: the error of an answer that is not XML
// quotes it, and the answer is the camera's name.
func TestAskName_LogsNothingOfTheAnswer(t *testing.T) {
	var log bytes.Buffer
	saved := utils.Logger
	utils.Logger = zerolog.New(&log).Level(zerolog.DebugLevel)
	t.Cleanup(func() { utils.Logger = saved })

	dev := soapDevice(t,
		`<tds:Scopes><tt:ScopeDef>Fixed</tt:ScopeDef>`+
			`<tt:ScopeItem>onvif://www.onvif.org/name/Chambre&bebe</tt:ScopeItem></tds:Scopes>`,
		`<tds:HostnameInformation><tt:FromDHCP>false</tt:FromDHCP><tt:Name>Chambre&bebe</tt:Name></tds:HostnameInformation>`)
	lan := &Agent{nameTimeout: 5 * time.Second}
	if got := lan.askName(roundCtx(t), dev); got != "" {
		t.Fatalf("askName = %q, of an answer that is not XML", got)
	}
	for _, action := range []string{"scopes", "hostname"} {
		if !strings.Contains(log.String(), `"action":"`+action+`"`) {
			t.Errorf("the log does not say that %s failed: %s", action, log.String())
		}
	}
	for _, said := range []string{"Chambre", "bebe"} {
		if strings.Contains(log.String(), said) {
			t.Errorf("the log says %q of the answer: %s", said, log.String())
		}
	}
}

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
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ontavu/onvif/v2/device"
	"github.com/ontavu/onvif/v2/xsd"
	"github.com/ontavu/onvif/v2/xsd/onvif"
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

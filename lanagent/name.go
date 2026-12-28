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
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/onvif/v2/device"
	"github.com/ontavu/onvif/v2/sdk"
)

// nameTimeout bounds what a device is given to say its name, both calls
// together. A round learns its devices one after the other, and a name is not
// worth holding the next one for the whole of deviceContactTimeout, within
// which this runs.
const nameTimeout = 5 * time.Second

// nameScope is how a device's scopes spell its name (ONVIF Core 7.3.3).
const nameScope = "onvif://www.onvif.org/name/"

// maxNameRunes bounds what is kept of a name. What is a valid one is the hub's
// rule; this only keeps a device from making the agent carry megabytes.
const maxNameRunes = 256

// nameAsker is what a device is asked its name with: *sdk.ProfileS satisfies it.
type nameAsker interface {
	GetScopes(ctx context.Context, req device.GetScopes) (device.GetScopesResponse, error)
	GetHostname(ctx context.Context, req device.GetHostname) (device.GetHostnameResponse, error)
}

// askName is what Agent.nameOf is outside the tests.
//
// The device is asked, and the scopes of its discovery reply are not read
// though they carry the same name: anybody on the LAN can write a probe reply,
// and only the device holds the session these calls are made in.
func (lan *Agent) askName(ctx context.Context, appliance sdk.Appliance) string {
	profile, ok := appliance.ProfileS()
	if !ok {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, lan.nameTimeout)
	defer cancel()
	return deviceName(ctx, profile)
}

// deviceName is what a device calls itself: its first name scope that says
// something, else its hostname, else "". A device that will not say is a device
// like any other, so no failure here is the caller's concern.
//
// A failure is logged without its error: one that reads an answer quotes it, and
// the answer is the name.
func deviceName(ctx context.Context, dev nameAsker) string {
	scopes, err := dev.GetScopes(ctx, device.GetScopes{})
	if err != nil {
		utils.Logger.Debug().Str("action", "scopes").Msg("device name not read")
	}
	for _, scope := range scopes.Scopes {
		item := strings.TrimSpace(string(scope.ScopeItem))
		if len(item) < len(nameScope) || !strings.EqualFold(item[:len(nameScope)], nameScope) {
			continue
		}
		escaped := item[len(nameScope):]
		name, err := url.PathUnescape(escaped)
		if err != nil {
			// A device that does not encode its name, "100%" say: taken as
			// it came. The error quotes the name, so it is not logged.
			name = escaped
		}
		if name = cleanName(name); name != "" {
			return name
		}
	}

	host, err := dev.GetHostname(ctx, device.GetHostname{})
	if err != nil {
		utils.Logger.Debug().Str("action", "hostname").Msg("device name not read")
		return ""
	}
	return cleanName(string(host.HostnameInformation.Name))
}

// cleanName makes of a device's word a name fit to be sent: valid UTF-8, which
// protobuf insists on for the whole message, on one line, and short. A name in
// which nothing is visible is none. What it returns is a copy, so that a name
// does not keep the whole answer it was read from in memory.
func cleanName(name string) string {
	name = strings.ToValidUTF8(name, "")
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)

	runes := 0
	for i := range name {
		if runes == maxNameRunes {
			name = strings.TrimSpace(name[:i])
			break
		}
		runes++
	}
	if !strings.ContainsFunc(name, visible) {
		return ""
	}
	return strings.Clone(name)
}

// visible is whether a character shows by itself: a blank, a control character
// and one of format, such as U+200B, do not. One of format beside others is
// kept, since some emoji are joined by one.
func visible(r rune) bool {
	return !unicode.IsSpace(r) && !unicode.IsControl(r) && !unicode.Is(unicode.Cf, r)
}

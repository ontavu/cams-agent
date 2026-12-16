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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/ontavu/cams-agent/errkind"
)

// A camera's key is what it is registered under at the hub, and so its
// identity there: the agent it is bound to, its archive, whom it is shared
// with. It is made here from what the device says of itself, which an agent in
// the field has no say in: ONVIF mandates urn:uuid:<uuid>, WS-Discovery
// recommends uuid:<uuid>, and a device writes either, in either case, in
// braces, or a name of its maker's own.
//
// The hub takes fewer characters than that, since a key is also a directory
// and a segment of a URL: cams-hub's go/view/names, SafeStreamID. So the key
// is never the device's identifier as it came, which is still what ONVIF is
// spoken with, and logged beside the key.

const (
	// maxKeyLen and keyChar are the hub's rule, which is not the agent's to
	// import: key_test.go holds every key made here to a copy of it.
	maxKeyLen = 128

	// keyHashLen is how much of the hash tells apart two identifiers that
	// cleaning made alike: 48 bits, among the cameras of one person.
	keyHashLen = 12
)

func keyChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_'
}

// safeKey reports whether the hub takes id as a camera's identifier.
func safeKey(id string) bool {
	if id == "" || len(id) > maxKeyLen || id == "." || id == ".." {
		return false
	}
	for i := 0; i < len(id); i++ {
		if !keyChar(id[i]) {
			return false
		}
	}
	return true
}

// isUUID reports whether s is a UUID as RFC 4122 writes one, in either case.
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') && !(c >= 'A' && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// trimPrefixFold is strings.TrimPrefix, whatever the case of the prefix in s.
func trimPrefixFold(s, prefix string) (string, bool) {
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		return s[len(prefix):], true
	}
	return s, false
}

// cameraKey is the key of the camera whose device reported the identifier
// reported.
//
// One device gets one key however it writes its identifier -- the scheme, the
// braces, the case of a UUID -- since discovery and GetEndpointReference need
// not write it alike. What is left is the key when the hub takes it as it is.
// Otherwise every run of bytes the hub refuses becomes a '-', and the start of
// the identifier's SHA-256 is appended, so that two devices are never made one
// camera by being cleaned.
//
// The mapping is for good: an identifier that got a key keeps it in every
// release, or the camera would come back as another one, with no archive and
// shared with nobody. key_test.go holds the vectors.
func cameraKey(reported string) (string, error) {
	rest := strings.TrimSpace(reported)
	if s, ok := trimPrefixFold(rest, "urn:uuid:"); ok {
		rest = s
	} else if s, ok := trimPrefixFold(rest, "uuid:"); ok {
		rest = s
	}
	rest = strings.TrimSpace(rest)
	if strings.HasPrefix(rest, "{") && strings.HasSuffix(rest, "}") {
		rest = strings.TrimSpace(rest[1 : len(rest)-1])
	}
	if rest == "" {
		return "", fmt.Errorf("camera identifier %q names nothing: %w", reported, errkind.ErrNotValid)
	}

	if isUUID(rest) {
		return strings.ToLower(rest), nil
	}
	if safeKey(rest) {
		return rest, nil
	}

	var cleaned strings.Builder
	dash := false
	for i := 0; i < len(rest); i++ {
		switch c := rest[i]; {
		case keyChar(c):
			cleaned.WriteByte(c)
			dash = false
		case !dash:
			cleaned.WriteByte('-')
			dash = true
		}
	}
	sum := sha256.Sum256([]byte(rest))
	hash := hex.EncodeToString(sum[:])[:keyHashLen]
	name := strings.Trim(cleaned.String(), "-")
	if len(name) > maxKeyLen-keyHashLen-1 {
		name = name[:maxKeyLen-keyHashLen-1]
	}
	if name == "" {
		return hash, nil
	}
	return name + "-" + hash, nil
}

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

package camagent

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/g711"
	"github.com/ontavu/cams-agent/errkind"
	"github.com/ontavu/onvif/v2/sdk"
	"github.com/ontavu/onvif/v2/xsd"
	"github.com/ontavu/onvif/v2/xsd/onvif"
	"github.com/pion/rtp"
)

var (
	video = &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{&format.H264{PayloadTyp: 96, PacketizationMode: 1}}}
	opus  = &description.Media{Type: description.MediaTypeAudio, Formats: []format.Format{&format.Opus{PayloadTyp: 97, ChannelCount: 2}}}
	back  = &description.Media{Type: description.MediaTypeAudio, IsBackChannel: true, Formats: []format.Format{&format.G711{PayloadTyp: 0, MULaw: true, SampleRate: 8000, ChannelCount: 1}}}
)

func g711Media(mulaw bool, channels int) *description.Media {
	typ := uint8(98)
	if channels == 1 {
		typ = map[bool]uint8{true: 0, false: 8}[mulaw]
	}
	return &description.Media{Type: description.MediaTypeAudio, Formats: []format.Format{
		&format.G711{PayloadTyp: typ, MULaw: mulaw, SampleRate: 8000, ChannelCount: channels}}}
}

func TestSoundTrackOf(t *testing.T) {
	l16 := &description.Media{Type: description.MediaTypeAudio, Formats: []format.Format{
		&format.LPCM{PayloadTyp: 99, BitDepth: 16, SampleRate: 16000, ChannelCount: 1}}}
	for name, tc := range map[string]struct {
		medias []*description.Media
		want   *description.Media
		err    error
	}{
		"no sound at all":              {[]*description.Media{video}, nil, errkind.ErrNotFound},
		"a loudspeaker alone":          {[]*description.Media{video, back}, nil, errkind.ErrNotFound},
		"a sound that is not read":     {[]*description.Media{video, opus}, nil, errkind.ErrNotSupported},
		"one that is, after it":        {[]*description.Media{video, opus, l16}, l16, nil},
		"the microphone, not the rest": {[]*description.Media{back, video, l16}, l16, nil},
	} {
		track, err := soundTrackOf(tc.medias)
		if !errors.Is(err, tc.err) || track.media != tc.want {
			t.Errorf("%s: %v, %v", name, track.media, err)
		}
	}
}

func TestSamples_MakesOneChannel(t *testing.T) {
	stereo := &description.Media{Type: description.MediaTypeAudio, Formats: []format.Format{
		&format.LPCM{PayloadTyp: 99, BitDepth: 16, SampleRate: 16000, ChannelCount: 2}}}
	track, err := soundTrackOf([]*description.Media{stereo})
	if err != nil {
		t.Fatal(err)
	}
	// 1000 and -3000, then 32767 twice, then half a frame.
	got := track.samples([]byte{0x03, 0xe8, 0xf4, 0x48, 0x7f, 0xff, 0x7f, 0xff, 0x01})
	if len(got) != 2 || got[0] != -1000 || got[1] != 32767 {
		t.Fatalf("samples %v", got)
	}
}

// micServer is a camera's RTSP server, which gives one stream to whoever asks.
type micServer struct {
	stream *gortsplib.ServerStream
	played chan struct{}
	once   sync.Once

	lock  sync.Mutex
	setup int
}

func (s *micServer) OnDescribe(*gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, s.stream, nil
}

func (s *micServer) OnSetup(*gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.setup++
	return &base.Response{StatusCode: base.StatusOK}, s.stream, nil
}

func (s *micServer) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	s.once.Do(func() { close(s.played) })
	return &base.Response{StatusCode: base.StatusOK}, nil
}

func serveMic(t *testing.T, medias ...*description.Media) (*micServer, rtspMicrophone) {
	t.Helper()
	h := &micServer{played: make(chan struct{})}
	server := &gortsplib.Server{Handler: h, RTSPAddress: "127.0.0.1:0"}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	h.stream = &gortsplib.ServerStream{Server: server, Desc: &description.Session{Medias: medias}}
	if err := h.stream.Initialize(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.stream.Close)
	cam := &Agent{id: "cam", onvifClient: profileAt("rtsp://" + server.NetListener().Addr().String() + "/live"),
		profilesTimeout: profilesTimeout}
	return h, rtspMicrophone{cam: cam}
}

// The sound comes out as it was picked up, with what was lost on the way counted
// and the video left where it is.
func TestMicrophone_Follow(t *testing.T) {
	for _, mulaw := range []bool{true, false} {
		sound := g711Media(mulaw, 1)
		h, mic := serveMic(t, video, sound)
		if rate, err := mic.Check(t.Context()); err != nil || rate != 8000 {
			t.Fatalf("Check = %d, %v", rate, err)
		}
		if h.setup != 0 {
			t.Fatal("the camera was asked for its sound to know that it has some")
		}

		const pieces, piece = 20, 160
		go func() {
			<-h.played
			for i := range pieces {
				if i == 7 || i == 8 {
					continue
				}
				pcm := make([]byte, 0, 2*piece)
				for j := range piece {
					v := uint16(tone(i*piece + j))
					pcm = append(pcm, byte(v>>8), byte(v))
				}
				var payload []byte
				if mulaw {
					payload, _ = g711.Mulaw(pcm).Marshal()
				} else {
					payload, _ = g711.Alaw(pcm).Marshal()
				}
				if err := h.stream.WritePacketRTP(sound, &rtp.Packet{
					Header:  rtp.Header{Version: 2, PayloadType: sound.Formats[0].PayloadType(), SequenceNumber: uint16(i), Timestamp: uint32(1<<32 - 5*piece + i*piece), SSRC: 7},
					Payload: payload,
				}); err != nil {
					return
				}
				time.Sleep(2 * time.Millisecond)
			}
		}()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		var heard, missing int
		err := mic.Follow(ctx, func(s Samples) {
			missing += s.Missing
			heard += s.Missing
			for _, v := range s.PCM {
				// G.711 is within a few percent of what it was given.
				if want := tone(heard); math.Abs(float64(v)-float64(want)) > 300 {
					t.Errorf("sample %d is %d, want %d", heard, v, want)
				}
				heard++
			}
			if since := time.Since(s.At); since < 0 || since > time.Second {
				t.Errorf("picked up %v ago", since)
			}
			if heard >= pieces*piece {
				cancel()
			}
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Follow: %v", err)
		}
		if heard != pieces*piece || missing != 2*piece {
			t.Errorf("%d samples, %d of them missing", heard, missing)
		}
		if h.setup != 1 {
			t.Errorf("%d medias were asked for, want the sound alone", h.setup)
		}
	}
}

func tone(i int) int16 { return int16(9000 * math.Sin(2*math.Pi*440*float64(i)/8000)) }

func TestMicrophone_ACameraThatStops(t *testing.T) {
	h, mic := serveMic(t, g711Media(true, 1))
	go func() { <-h.played; h.stream.Close() }()
	if err := mic.Follow(t.Context(), func(Samples) {}); err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("Follow: %v", err)
	}
	_, mute := serveMic(t, video)
	if err := mute.Follow(t.Context(), func(Samples) {}); !errors.Is(err, errkind.ErrNotFound) {
		t.Fatalf("a camera without a microphone: %v", err)
	}
	_, other := serveMic(t, video, opus)
	if _, err := other.Check(t.Context()); !errors.Is(err, errkind.ErrNotSupported) || !strings.Contains(err.Error(), "opus") {
		t.Fatalf("a sound that is not read: %v", err)
	}
}

// profileAt is a camera whose one profile streams from there.
type profileAt string

func (profileAt) GetUUID() string { return "cam" }

func (uri profileAt) MediaProfiles(context.Context) (sdk.MediaProfiles, error) {
	profile := &sdk.MediaProfile{}
	profile.Profile.VideoEncoderConfiguration.Encoding = "H264"
	profile.Uris.Stream.Uri = xsd.AnyURI(uri)
	return sdk.MediaProfiles{Profiles: map[onvif.ReferenceToken]*sdk.MediaProfile{"main": profile}}, nil
}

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
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/g711"
	"github.com/ontavu/cams-agent/errkind"
	"github.com/pion/rtp"
)

// Samples is a piece of what a microphone picks up: one channel, 16 bits.
type Samples struct {
	PCM []int16

	// At is when the first of them was picked up.
	At time.Time

	// Missing is how many were lost on the way just before.
	Missing int
}

// Microphone is the sound of one camera.
type Microphone interface {
	// Check says how many samples a second the camera's microphone gives, and
	// has it send none. A camera without one is errkind.ErrNotFound, and one
	// whose sound cannot be read errkind.ErrNotSupported.
	Check(ctx context.Context) (rate int, err error)

	// Follow hands the sound over, until ctx is done or the camera stops. to
	// must not dwell: the camera's session waits on it.
	Follow(ctx context.Context, to func(Samples)) error
}

// rtspMicrophone is the microphone of an agent's camera, on RTSP sessions of its
// own: the video is streamed when somebody wants to see the camera, and the
// sound is listened to whether anybody does or not.
type rtspMicrophone struct {
	cam *Agent
}

// soundTrack is the media of a description that holds the sound, and how to
// read it.
type soundTrack struct {
	media    *description.Media
	format   format.Format
	rate     int
	channels int
	decode   func([]byte) []byte // to 16 bits, the most significant byte first
}

// soundTrackOf finds the sound in what a camera describes. G.711 is what ONVIF
// has every camera with a microphone offer; what needs a decoder of its own, AAC
// above all, is not read.
func soundTrackOf(medias []*description.Media) (soundTrack, error) {
	var offered string
	for _, m := range medias {
		// The way back is the loudspeaker's.
		if m.Type != description.MediaTypeAudio || m.IsBackChannel {
			continue
		}
		for _, f := range m.Formats {
			track := soundTrack{media: m, format: f}
			switch f := f.(type) {
			case *format.G711:
				track.rate, track.channels = f.SampleRate, f.ChannelCount
				if f.MULaw {
					track.decode = func(b []byte) []byte { var pcm g711.Mulaw; pcm.Unmarshal(b); return pcm }
				} else {
					track.decode = func(b []byte) []byte { var pcm g711.Alaw; pcm.Unmarshal(b); return pcm }
				}
			case *format.LPCM:
				if f.BitDepth == 16 {
					track.rate, track.channels = f.SampleRate, f.ChannelCount
					track.decode = func(b []byte) []byte { return b }
				}
			}
			if track.decode != nil && track.rate > 0 && track.channels > 0 {
				return track, nil
			}
			offered = f.RTPMap()
		}
	}
	if offered != "" {
		return soundTrack{}, fmt.Errorf("a camera's sound in %s %w: G.711 is read", offered, errkind.ErrNotSupported)
	}
	return soundTrack{}, fmt.Errorf("a microphone on the camera %w", errkind.ErrNotFound)
}

// samples reads one packet's payload, its channels made one.
func (t soundTrack) samples(payload []byte) []int16 {
	pcm := t.decode(payload)
	frame := 2 * t.channels
	out := make([]int16, len(pcm)/frame)
	for i := range out {
		sum := 0
		for c := range t.channels {
			sum += int(int16(binary.BigEndian.Uint16(pcm[i*frame+2*c:])))
		}
		out[i] = int16(sum / t.channels)
	}
	return out
}

func (m rtspMicrophone) Check(ctx context.Context) (int, error) {
	var rate int
	err := m.session(ctx, func(_ context.Context, s soundSession) error {
		rate = s.track.rate
		return nil
	})
	return rate, err
}

// maxMissing bounds what is taken for a loss on the way, in seconds of sound. A
// longer jump is a camera whose clock was set, or that muted itself.
const maxMissing = 1

func (m rtspMicrophone) Follow(ctx context.Context, to func(Samples)) error {
	return m.session(ctx, func(ctx context.Context, s soundSession) error {
		if _, err := s.client.Setup(s.base, s.track.media, 0, 0); err != nil {
			return fmt.Errorf("setup: %w", err)
		}
		var next uint32
		var started bool
		// One goroutine reads the session, and calls this.
		s.client.OnPacketRTP(s.track.media, s.track.format, func(pkt *rtp.Packet) {
			pcm := s.track.samples(pkt.Payload)
			if len(pcm) == 0 {
				return
			}
			piece := Samples{PCM: pcm, At: time.Now().Add(-samplesLast(len(pcm), s.track.rate))}
			if lost := int32(pkt.Timestamp - next); started && lost > 0 && int(lost) <= maxMissing*s.track.rate {
				piece.Missing = int(lost)
			}
			next, started = pkt.Timestamp+uint32(len(pcm)), true
			to(piece)
		})
		if _, err := s.client.Play(nil); err != nil {
			return fmt.Errorf("play: %w", err)
		}
		return s.client.Wait()
	})
}

// samplesLast is how long so many samples last.
func samplesLast(n, rate int) time.Duration {
	return time.Duration(n) * time.Second / time.Duration(rate)
}

type soundSession struct {
	client *gortsplib.Client
	base   *base.URL
	track  soundTrack
}

// session opens an RTSP session, finds the sound, and closes it once use
// returns, or ctx is done.
func (m rtspMicrophone) session(ctx context.Context, use func(context.Context, soundSession) error) error {
	_, source, err := m.cam.chooseStream(ctx)
	if err != nil {
		return err
	}
	client, undecodable := m.cam.rtspClient(source)
	if err := client.Start(); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	defer client.Close()
	// The client knows nothing about contexts: closing it is what releases
	// whatever waits on it.
	stop := context.AfterFunc(ctx, client.Close)
	defer stop()

	desc, _, err := describe(client, source)
	if err != nil {
		return err
	}
	track, err := soundTrackOf(desc.Medias)
	if err != nil {
		return err
	}
	err = use(ctx, soundSession{client: client, base: desc.BaseURL, track: track})
	if n := undecodable.Load(); n > 0 {
		m.cam.debug().Uint64("undecodable", n).Msg("sound packets that could not be read")
	}
	var terminated liberrors.ErrClientTerminated
	if errors.As(err, &terminated) && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

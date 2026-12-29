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
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ontavu/cams-agent/errkind"
	"github.com/ontavu/cams-agent/hearing"
	"github.com/ontavu/cams-agent/upctrl"
)

const (
	testRate = 8000
	testAsk  = 20 * time.Second
	// testPiece is what one packet of a camera holds.
	testPiece = 20 * time.Millisecond
)

// fakeMic is a microphone that gives a piece of sound every testPiece.
type fakeMic struct {
	fail error

	lock     sync.Mutex
	checks   int
	sessions int
	open     int
}

func (m *fakeMic) Check(context.Context) (int, error) {
	m.lock.Lock()
	defer m.lock.Unlock()
	m.checks++
	return testRate, m.fail
}

func (m *fakeMic) Follow(ctx context.Context, to func(Samples)) error {
	m.lock.Lock()
	m.sessions++
	m.open++
	m.lock.Unlock()
	defer func() { m.lock.Lock(); m.open--; m.lock.Unlock() }()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(testPiece):
			to(Samples{PCM: make([]int16, testRate/50), At: time.Now().Add(-testPiece)})
		}
	}
}

func (m *fakeMic) listening() bool {
	m.lock.Lock()
	defer m.lock.Unlock()
	return m.open > 0
}

// fakeEar hears what it is told to, once it was sent the sound of it.
type fakeEar struct {
	says []hearing.Heard

	lock  sync.Mutex
	specs []hearing.Spec
}

func (e *fakeEar) open(_ context.Context, spec hearing.Spec) (earSession, error) {
	e.lock.Lock()
	defer e.lock.Unlock()
	e.specs = append(e.specs, spec)
	return &fakeSession{says: slices.Clone(e.says), heard: make(chan hearing.Heard, 100), closed: make(chan struct{})}, nil
}

type fakeSession struct {
	says   []hearing.Heard
	sent   int
	heard  chan hearing.Heard
	once   sync.Once
	closed chan struct{}
}

func (s *fakeSession) Write(samples []int16) error {
	s.sent += len(samples)
	for len(s.says) > 0 && s.says[0].After+s.says[0].Lasted <= samplesLast(s.sent, testRate) {
		s.heard <- s.says[0]
		s.says = s.says[1:]
	}
	return nil
}

func (s *fakeSession) Next() (hearing.Heard, error) {
	select {
	case h := <-s.heard:
		return h, nil
	case <-s.closed:
		return hearing.Heard{}, errors.New("closed")
	}
}

func (s *fakeSession) Close() error {
	s.once.Do(func() { close(s.closed) })
	return nil
}

// fakeHub answers what to listen to, by the time since it began.
type fakeHub struct {
	upctrl.UpstreamController
	wants func(after time.Duration) (upctrl.Listening, error)

	began time.Time
	lock  sync.Mutex
	asked []time.Duration
	told  []upctrl.Heard
}

func (h *fakeHub) Hear(camID string, sounds []upctrl.Heard) (upctrl.Wanted, error) {
	h.lock.Lock()
	defer h.lock.Unlock()
	after := time.Since(h.began)
	h.asked = append(h.asked, after)
	if camID != "cam" || len(sounds) > maxSoundsTold {
		return upctrl.Wanted{}, fmt.Errorf("%d sounds of %q", len(sounds), camID)
	}
	to, err := h.wants(after)
	if err == nil {
		h.told = append(h.told, sounds...)
	}
	return upctrl.Wanted{Listening: to, Ask: testAsk}, err
}

func always(to upctrl.Listening) func(time.Duration) (upctrl.Listening, error) {
	return func(time.Duration) (upctrl.Listening, error) { return to, nil }
}

// hearFor runs a watch for a while, on synctest's clock, and calls during at
// each second of it.
func hearFor(t *testing.T, mic *fakeMic, ear *fakeEar, hub *fakeHub, long time.Duration, during func(at time.Duration)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		hub.began = time.Now()
		w := newSoundWatch(mic, ear.open, "fr", hub)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); w.run(ctx, "cam") }()
		for at := time.Second; at <= long; at += time.Second {
			time.Sleep(time.Second)
			synctest.Wait()
			if during != nil {
				during(at)
			}
		}
		cancel()
		<-done
	})
}

func TestSound_NothingIsListenedToUntilItIsWanted(t *testing.T) {
	mic, ear, hub := &fakeMic{}, &fakeEar{}, &fakeHub{}
	hub.wants = func(after time.Duration) (upctrl.Listening, error) {
		switch {
		case after < time.Minute:
			return upctrl.ListeningOff, nil
		case after < 2*time.Minute:
			return upctrl.ListeningNoises, nil
		case after < 3*time.Minute:
			return upctrl.ListeningAll, nil
		}
		return upctrl.ListeningOff, nil
	}
	hearFor(t, mic, ear, hub, 4*time.Minute, func(at time.Duration) {
		// The hub is asked every testAsk, and what it answers is done at once.
		wanted := at >= time.Minute && at < 3*time.Minute
		if near := at%time.Minute < testAsk; !near && mic.listening() != wanted {
			t.Errorf("at %v the camera is listened to: %v", at, mic.listening())
		}
	})
	if mic.sessions != 2 {
		t.Errorf("%d sessions with the camera, want one for the noises and one for the words", mic.sessions)
	}
	// The first is to know whether the ear is there.
	words := []bool{}
	for _, spec := range ear.specs {
		words = append(words, spec.Words)
		if spec.Rate != testRate || spec.Language != "fr" {
			t.Errorf("asked of the ear: %+v", spec)
		}
	}
	if !slices.Equal(words, []bool{false, false, true}) {
		t.Errorf("words asked of the ear: %v", words)
	}
	if n := len(hub.asked); n < 12 || n > 16 {
		t.Errorf("the hub was asked %d times in 4 minutes, want one every %v: %v", n, testAsk, hub.asked)
	}
}

func TestSound_IsToldSoonAndAtItsTime(t *testing.T) {
	mic, hub := &fakeMic{}, &fakeHub{wants: always(upctrl.ListeningAll)}
	ear := &fakeEar{says: []hearing.Heard{
		{After: 3 * time.Second, Lasted: 500 * time.Millisecond, Noise: "GLASS_BREAK", Confidence: 91, Quality: 64},
		{After: 3600 * time.Millisecond, Lasted: 100 * time.Millisecond, Text: "Qui est là ?", Language: "fr", Confidence: 80, Quality: 70},
		{After: 90 * time.Second, Lasted: time.Second, Noise: "ALARM", Confidence: 70, Quality: 90},
	}}
	hearFor(t, mic, ear, hub, 100*time.Second, func(at time.Duration) {
		hub.lock.Lock()
		defer hub.lock.Unlock()
		if want := map[bool]int{at >= 5*time.Second: 2}[true]; at < 90*time.Second && len(hub.told) < want {
			t.Errorf("at %v the hub was told %d things, want %d", at, len(hub.told), want)
		}
	})
	if len(hub.told) != 3 {
		t.Fatalf("told %+v", hub.told)
	}
	ids := map[string]bool{}
	for i, s := range hub.told {
		want := ear.says[i]
		if s.Noise != want.Noise || s.Text != want.Text || s.Language != want.Language || s.Lasted != want.Lasted ||
			s.Confidence != want.Confidence || s.Quality != want.Quality {
			t.Errorf("told %+v, want %+v", s, want)
		}
		if off := s.At.Sub(hub.began) - want.After; off < 0 || off > 50*time.Millisecond {
			t.Errorf("%s%s heard at %v was told %v away from it", s.Noise, s.Text, want.After, off)
		}
		ids[s.ID] = true
	}
	if len(ids) != 3 {
		t.Errorf("their names are not unique: %v", ids)
	}
}

func TestSound_WordsNobodyWantsAreNotTold(t *testing.T) {
	hub := &fakeHub{wants: always(upctrl.ListeningNoises)}
	ear := &fakeEar{says: []hearing.Heard{{Lasted: time.Second, Text: "secret"}, {Lasted: time.Second, Noise: "KNOCK"}}}
	hearFor(t, &fakeMic{}, ear, hub, 30*time.Second, nil)
	if len(hub.told) != 1 || hub.told[0].Noise != "KNOCK" {
		t.Fatalf("told %+v", hub.told)
	}
}

// Without the hub nobody can say stop: what is heard waits for it a moment, and
// then the camera is no longer listened to.
func TestSound_ALinkThatIsLost(t *testing.T) {
	for _, tc := range []struct {
		lost time.Duration
		goes bool
	}{{30 * time.Second, true}, {5 * time.Minute, false}} {
		t.Run(tc.lost.String(), func(t *testing.T) {
			mic, hub := &fakeMic{}, &fakeHub{}
			const from = 30 * time.Second
			hub.wants = func(after time.Duration) (upctrl.Listening, error) {
				if after >= from && after < from+tc.lost {
					return "", errors.New("no link")
				}
				return upctrl.ListeningNoises, nil
			}
			ear := &fakeEar{says: []hearing.Heard{{After: 40 * time.Second, Lasted: time.Second, Noise: "ALARM"}}}
			hearFor(t, mic, ear, hub, from+tc.lost+testAsk, func(at time.Duration) {
				if at > from+soundGrace+testAsk && at < from+tc.lost && mic.listening() {
					t.Errorf("at %v the camera is still listened to", at)
				}
			})
			if !mic.listening() && mic.sessions == 0 {
				t.Error("never listened to")
			}
			if (mic.sessions == 1) != tc.goes {
				t.Errorf("%d sessions with the camera", mic.sessions)
			}
			if len(hub.told) == 0 || hub.told[0].Noise != "ALARM" {
				t.Errorf("told %+v once the link was back", hub.told)
			}
		})
	}
}

// A camera with no microphone is not asked about, which is how the hub knows.
func TestSound_ACameraThatCannotBeListenedTo(t *testing.T) {
	mic := &fakeMic{fail: fmt.Errorf("a microphone %w", errkind.ErrNotFound)}
	hub := &fakeHub{wants: always(upctrl.ListeningAll)}
	hearFor(t, mic, &fakeEar{}, hub, time.Hour, nil)
	if len(hub.asked) != 0 || mic.sessions != 0 {
		t.Errorf("the hub was asked %d times, the camera %d", len(hub.asked), mic.sessions)
	}
	if mic.checks < 12 || mic.checks > 20 {
		t.Errorf("the camera was looked at %d times in an hour", mic.checks)
	}
}

// A place that never falls silent costs one call a second at most, and what does
// not fit in one goes with the next.
func TestSound_ManyAtOnce(t *testing.T) {
	ear := &fakeEar{}
	for i := range 250 {
		ear.says = append(ear.says, hearing.Heard{After: time.Duration(i) * 10 * time.Millisecond, Lasted: time.Second, Noise: "KNOCK"})
	}
	hub := &fakeHub{wants: always(upctrl.ListeningNoises)}
	hearFor(t, &fakeMic{}, ear, hub, 10*time.Second, nil)
	if len(hub.told) != 250 {
		t.Errorf("told %d", len(hub.told))
	}
	if len(hub.asked) > 12 {
		t.Errorf("the hub was called %d times in 10 s: %v", len(hub.asked), hub.asked)
	}
}

func TestSoundWatch_WhatWaitsIsBounded(t *testing.T) {
	hub := &fakeHub{began: time.Now(), wants: always(upctrl.ListeningAll)}
	w := newSoundWatch(nil, nil, "", hub)
	for i := range maxSoundsKept + 7 {
		w.add(hearing.Heard{Noise: "KNOCK", Confidence: i % 100}, time.Now())
	}
	if len(w.pending) != maxSoundsKept || w.pending[0].ID != fmt.Sprintf("%s-8", w.prefix) {
		t.Fatalf("%d wait, from %s", len(w.pending), w.pending[0].ID)
	}
	w.tell("cam")
	if len(hub.told) != maxSoundsKept || len(w.pending) != 0 {
		t.Fatalf("told %d, %d left", len(hub.told), len(w.pending))
	}
}

// A camera's clock that runs fast by 1 % is 36 s an hour, which the time of what
// is heard does not follow.
func TestSoundClock_FollowsTheDay(t *testing.T) {
	began := time.Now()
	c := &soundClock{rate: testRate}
	const pieces = 50 * 3600
	at := func(i int) time.Time { return began.Add(time.Duration(i) * testPiece * 99 / 100) }
	for i := range pieces {
		c.mark(testRate/50, at(i))
	}
	for _, i := range []int{pieces - 1, pieces - 7000} {
		if off := c.at(time.Duration(i) * testPiece).Sub(at(i)); off.Abs() > 20*time.Millisecond {
			t.Errorf("piece %d is %v off", i, off)
		}
	}
	if len(c.marks) > maxSoundMarks {
		t.Errorf("%d times are remembered", len(c.marks))
	}
}

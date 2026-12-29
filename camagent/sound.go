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
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ontavu/cams-agent/errkind"
	"github.com/ontavu/cams-agent/hearing"
	"github.com/ontavu/cams-agent/upctrl"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/go-swarm"
)

const (
	// soundRetryMin and soundRetryMax bound the wait before another try at a
	// camera that cannot be listened to, or at a listener that is not there. It
	// doubles at each failure in a row.
	soundRetryMin = 5 * time.Second
	soundRetryMax = 5 * time.Minute

	// soundCheckEvery is how often a camera nobody has listened to is looked at
	// again, so that the hub is not told for ever that it could be.
	soundCheckEvery = 5 * time.Minute

	// soundTellGap is the least time between two calls to the hub: what is heard
	// meanwhile goes with the next one.
	soundTellGap = time.Second

	// soundGrace is how long a camera is listened to without the hub saying
	// again that its owner wants it. A microphone does not outlive the link
	// over which they would stop it.
	soundGrace = time.Minute

	// maxSoundsTold bounds one call to the hub, which takes no more, and
	// maxSoundsKept what waits for the hub to be there again.
	maxSoundsTold = 100
	maxSoundsKept = 500

	// soundQueue is how many pieces of sound may wait for the listener, about
	// 5 s of them. Past it they are lost, and the listener is told so.
	soundQueue = 256
)

// ear opens a session with the program that understands what a microphone picks
// up.
type ear func(ctx context.Context, spec hearing.Spec) (earSession, error)

// earSession is one session of it. *hearing.Session satisfies it.
type earSession interface {
	Write(samples []int16) error
	Next() (hearing.Heard, error)
	Close() error
}

func earOf(listener *hearing.Client) ear {
	return func(ctx context.Context, spec hearing.Spec) (earSession, error) {
		session, err := listener.Open(ctx, spec)
		if err != nil {
			return nil, err
		}
		return session, nil
	}
}

// WithSound has the agent listen to what its camera's microphone picks up, once
// the camera's owner wants it, and tell the hub through upstream what was heard:
// words, and the names of noises.
//
// The sound goes from the camera to the listener, which is on this machine, and
// nowhere else; it is written down nowhere. language is the one spoken there, or
// empty. The agent does not close upstream, which is its owner's.
func WithSound(listener *hearing.Client, language string, upstream upctrl.UpstreamController) Option {
	return func(cam *Agent) {
		cam.sound = newSoundWatch(rtspMicrophone{cam: cam}, earOf(listener), language, upstream)
	}
}

// soundWatch is what is heard near one camera, and what its owner wants of it.
type soundWatch struct {
	mic      Microphone
	ear      ear
	language string
	upstream upctrl.UpstreamController

	// prefix makes the names of this run's sounds unlike those of another.
	prefix string

	// wake tells that something was heard. One slot, filled without waiting.
	wake chan struct{}

	lock sync.Mutex
	// pending is what the hub was not told yet, the oldest first.
	pending []upctrl.Heard
	count   int

	// What follows is touched by one goroutine at a time: the one that runs, or
	// the one it has tell while it waits.

	// wanted is the last word of the hub's, and heardFrom when it came.
	wanted    upctrl.Wanted
	heardFrom time.Time
	failing   bool
}

func newSoundWatch(mic Microphone, ear ear, language string, upstream upctrl.UpstreamController) *soundWatch {
	return &soundWatch{
		mic: mic, ear: ear, language: language, upstream: upstream,
		prefix: rand.Text()[:10],
		wake:   make(chan struct{}, 1),
		wanted: upctrl.Wanted{Listening: upctrl.ListeningOff, Ask: soundRetryMin},
	}
}

// run keeps at it until ctx is done. The hub is asked what to listen to for as
// long as the camera has a microphone and the ear is there, and not otherwise:
// that is how it knows.
func (w *soundWatch) run(ctx context.Context, camID string) {
	wait, said := soundRetryMin, false
	for ctx.Err() == nil {
		able, err := w.attend(ctx, camID)
		if ctx.Err() != nil {
			return
		}
		if able {
			wait, said = soundRetryMin, false
		}
		if err != nil {
			// Once for as long as it lasts.
			event := utils.Logger.Debug()
			if !said {
				event = utils.Logger.Warn()
				if errors.Is(err, errkind.ErrNotFound) || errors.Is(err, errkind.ErrNotSupported) {
					event = utils.Logger.Info()
				}
			}
			event.Err(err).Str("cam", camID).Dur("retry_in", wait).Msg("the camera is not listened to")
			said = true
		} else {
			// Looked at again, and there is nothing to wait for.
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, soundRetryMax)
	}
}

// attend checks that the camera can be listened to, then does what the hub says
// for as long as that is so. It returns with no error when it is time to check
// again, and says whether the camera could be listened to at all.
func (w *soundWatch) attend(ctx context.Context, camID string) (able bool, err error) {
	rate, err := w.mic.Check(ctx)
	if err != nil {
		return false, fmt.Errorf("microphone: %w", err)
	}
	session, err := w.ear(ctx, hearing.Spec{Rate: rate, Language: w.language})
	if err != nil {
		return false, err
	}
	if err := session.Close(); err != nil {
		utils.Logger.Debug().Err(err).Str("cam", camID).Msg("listener close")
	}

	checked := time.Now()
	for time.Since(checked) < soundCheckEvery {
		w.tell(camID)
		if w.wanted.Listening != upctrl.ListeningOff {
			if err := w.listen(ctx, camID, rate); err != nil {
				return true, err
			}
			checked = time.Now()
			continue
		}
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-time.After(w.wanted.Ask):
		}
	}
	return true, nil
}

// listen listens to the camera until the hub wants something else, which is no
// error, or until the camera, or the ear, is lost.
func (w *soundWatch) listen(ctx context.Context, camID string, rate int) error {
	wanted := w.wanted.Listening
	session, err := w.ear(ctx, hearing.Spec{Rate: rate, Words: wanted == upctrl.ListeningAll, Language: w.language})
	if err != nil {
		return err
	}
	utils.Logger.Info().Str("cam", camID).Str("to", string(wanted)).Msg("the camera is listened to")

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	closing := context.AfterFunc(ctx, func() { _ = session.Close() })
	defer closing()

	queue := make(chan Samples, soundQueue)
	clock := &soundClock{rate: rate}
	// The first to return ends the others, and gives the reason.
	ending := func(f func(context.Context) error) func(context.Context) {
		return func(c context.Context) { cancel(f(c)) }
	}
	swarm.EnsembleRun(ctx,
		ending(func(c context.Context) error {
			// What does not fit is missing from what comes next.
			missing := 0
			err := w.mic.Follow(c, func(s Samples) {
				s.Missing += missing
				select {
				case queue <- s:
					missing = 0
				default:
					missing = s.Missing + len(s.PCM)
				}
			})
			if err == nil {
				err = errors.New("the camera ended its sound")
			}
			return fmt.Errorf("microphone: %w", err)
		}),
		ending(func(c context.Context) error {
			for {
				select {
				case <-c.Done():
					return c.Err()
				case s := <-queue:
					// Silence in place of what was lost, so that the ear knows
					// that something was, and no word is made of two halves.
					gap := min(s.Missing, maxMissing*rate)
					clock.mark(gap+len(s.PCM), s.At.Add(-samplesLast(gap, rate)))
					if err := session.Write(append(make([]int16, gap), s.PCM...)); err != nil {
						return err
					}
				}
			}
		}),
		ending(func(c context.Context) error {
			for {
				heard, err := session.Next()
				if err != nil {
					return err
				}
				if heard.Text != "" && wanted != upctrl.ListeningAll {
					continue
				}
				w.add(heard, clock.at(heard.After))
			}
		}),
		ending(func(c context.Context) error { return w.report(c, camID, wanted) }),
	)

	err = context.Cause(ctx)
	if errors.Is(err, errListeningChanged) {
		return nil
	}
	// What was heard last is told all the same.
	w.tell(camID)
	return err
}

// errListeningChanged ends a session that is no longer what the hub wants.
var errListeningChanged = errors.New("something else is to be listened to")

// report tells the hub what is heard, soon after it is and at least as often as
// the hub asks for, until it wants something else.
func (w *soundWatch) report(ctx context.Context, camID string, wanted upctrl.Listening) error {
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(w.wanted.Ask):
		case <-w.wake:
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(soundTellGap - time.Since(last)):
			}
		}
		w.tell(camID)
		last = time.Now()
		if w.wanted.Listening != wanted {
			utils.Logger.Info().Str("cam", camID).Str("to", string(w.wanted.Listening)).Msg("the camera is no longer listened to as before")
			return errListeningChanged
		}
	}
}

// tell tells the hub what it was not told yet, and takes in what it answers. A
// hub that does not answer is asked again, and once it has not for soundGrace,
// nothing is listened to.
func (w *soundWatch) tell(camID string) {
	for {
		w.lock.Lock()
		told := w.pending[:min(len(w.pending), maxSoundsTold)]
		w.lock.Unlock()

		wanted, err := w.upstream.Hear(camID, told)
		if err != nil {
			event := utils.Logger.Warn()
			if w.failing {
				event = utils.Logger.Debug()
			}
			event.Err(err).Str("cam", camID).Msg("what to listen to is not known")
			w.failing = true
			if time.Since(w.heardFrom) >= soundGrace {
				w.wanted.Listening = upctrl.ListeningOff
			}
			return
		}
		w.failing, w.wanted, w.heardFrom = false, wanted, time.Now()

		w.lock.Lock()
		w.pending = dropTold(w.pending, told)
		if wanted.Listening == upctrl.ListeningOff {
			w.pending = nil
		}
		left := len(w.pending)
		w.lock.Unlock()
		if left < maxSoundsTold {
			return
		}
	}
}

// dropTold is pending without what was told, which may have been pushed out of
// it meanwhile by what was heard since.
func dropTold(pending, told []upctrl.Heard) []upctrl.Heard {
	if len(told) == 0 {
		return pending
	}
	last := told[len(told)-1].ID
	for i, s := range pending {
		if s.ID == last {
			return append([]upctrl.Heard(nil), pending[i+1:]...)
		}
	}
	return pending
}

func (w *soundWatch) add(heard hearing.Heard, at time.Time) {
	w.lock.Lock()
	w.count++
	kept := append([]upctrl.Heard(nil), w.pending...)
	kept = append(kept, upctrl.Heard{
		ID: fmt.Sprintf("%s-%d", w.prefix, w.count), At: at, Lasted: heard.Lasted,
		Noise: heard.Noise, Text: heard.Text, Language: heard.Language,
		Confidence: heard.Confidence, Quality: heard.Quality,
	})
	w.pending = kept[max(0, len(kept)-maxSoundsKept):]
	w.lock.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// soundClock turns a place in the sound the ear was sent into a time of day. A
// camera's samples do not come at quite the rate it claims, which adds up to
// seconds in a day, so the time is noted as they pass.
type soundClock struct {
	rate int

	lock  sync.Mutex
	sent  int64
	marks []soundMark
}

type soundMark struct {
	sent int64
	at   time.Time
}

const (
	// soundMarkEvery is how far apart the times that are noted are, and
	// maxSoundMarks how many are remembered: 10 minutes, and the ear answers
	// within seconds.
	soundMarkEvery = time.Second
	maxSoundMarks  = 600
)

// mark notes that n samples are about to be sent, the first of them picked up
// at that time.
func (c *soundClock) mark(n int, at time.Time) {
	c.lock.Lock()
	defer c.lock.Unlock()
	if len(c.marks) == 0 || at.Sub(c.marks[len(c.marks)-1].at) >= soundMarkEvery {
		c.marks = append(c.marks, soundMark{sent: c.sent, at: at})
		if len(c.marks) > maxSoundMarks {
			c.marks = append([]soundMark(nil), c.marks[len(c.marks)-maxSoundMarks/2:]...)
		}
	}
	c.sent += int64(n)
}

// at is the time of day of a place in the sound.
func (c *soundClock) at(after time.Duration) time.Time {
	c.lock.Lock()
	defer c.lock.Unlock()
	if len(c.marks) == 0 {
		return time.Now()
	}
	place := int64(after.Seconds() * float64(c.rate))
	from := c.marks[0]
	for _, m := range c.marks {
		if m.sent > place {
			break
		}
		from = m
	}
	return from.at.Add(time.Duration(place-from.sent) * time.Second / time.Duration(c.rate))
}

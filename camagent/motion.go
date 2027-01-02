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
	"strings"
	"sync"
	"time"

	"github.com/ontavu/cams-agent/errkind"
	"github.com/ontavu/cams-agent/upctrl"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/go-swarm"
	"github.com/ontavu/onvif/v2/sdk"
)

const (
	// motionPull is how long the camera may hold one request for its events
	// while it has none. It is also the subscription's keep-alive.
	motionPull = 10 * time.Second

	// motionPullLimit is how many events one answer may carry.
	motionPullLimit = 100

	// motionContact bounds each exchange with the camera, past the time it is
	// allowed to hold a pull: the HTTP client has no timeout of its own.
	motionContact = 15 * time.Second

	// motionRetryMin and motionRetryMax bound the wait before another
	// subscription, which doubles at each failure in a row. A camera keeps few
	// of them, so one that refuses is not asked every second.
	motionRetryMin = 2 * time.Second
	motionRetryMax = time.Minute

	// motionReportRetry is the wait after a report the hub did not take, for a
	// camera in front of which something still moves.
	motionReportRetry = 5 * time.Second

	// maxMotionSources bounds what is remembered of one camera, which may name
	// as many sources as it likes. What moves past it is not seen.
	maxMotionSources = 16
)

// EventSource opens subscriptions to the events of one camera.
type EventSource interface {
	Subscribe(ctx context.Context) (EventSubscription, error)
}

// EventSubscription is one subscription. *sdk.PullPoint satisfies it.
type EventSubscription interface {
	// Pull waits for the next events, and returns none when the camera had none
	// to say for as long as it may hold the request.
	Pull(ctx context.Context) ([]sdk.Notification, error)
	// Unsubscribe releases the subscription, whatever became of ctx.
	Unsubscribe(ctx context.Context) error
}

var _ EventSubscription = (*sdk.PullPoint)(nil)

// EventsFromSDK is the events of an ONVIF appliance. Those of one that has no
// event service are errkind.ErrNotFound.
func EventsFromSDK(dev sdk.Appliance) EventSource { return sdkEvents{dev: dev} }

type sdkEvents struct {
	dev sdk.Appliance
}

func (e sdkEvents) Subscribe(ctx context.Context) (EventSubscription, error) {
	profileS, ok := e.dev.ProfileS()
	if !ok || !profileS.HasEvent() {
		return nil, fmt.Errorf("event service on the appliance %w", errkind.ErrNotFound)
	}
	point := profileS.NewPullPoint(motionPull, motionPullLimit)
	if err := point.Subscribe(ctx); err != nil {
		return nil, err
	}
	return point, nil
}

// WithMotion has the agent listen to what its camera says of motion, and tell
// the hub through upstream for as long as something moves.
//
// The camera is the judge of it: nothing here looks at the pictures. The agent
// does not close upstream, which is its owner's.
func WithMotion(events EventSource, upstream upctrl.UpstreamController) Option {
	return func(cam *Agent) { cam.motion = newMotionWatch(events, upstream) }
}

// motionWatch is the motion in front of one camera: what the camera last said
// of it, and the reports that keep the camera wanted while it lasts.
//
// Two goroutines, since each of them waits on somebody else: one on the camera,
// for up to motionPull, and one on the hub.
type motionWatch struct {
	events   EventSource
	upstream upctrl.UpstreamController

	// wake tells the reports that something started moving. One slot, filled
	// without waiting: a wake that is already there says as much.
	wake chan struct{}

	lock sync.Mutex
	// moving is the sources that say something moves, maxMotionSources at most.
	moving map[string]struct{}
	// started is a motion that no report has told yet. Kept apart from moving,
	// so that one which began and ended within a single answer of the camera is
	// told all the same.
	started bool
}

func newMotionWatch(events EventSource, upstream upctrl.UpstreamController) *motionWatch {
	return &motionWatch{
		events:   events,
		upstream: upstream,
		wake:     make(chan struct{}, 1),
		moving:   map[string]struct{}{},
	}
}

// run watches until ctx is done, or until the camera turns out to have no
// events to give.
func (w *motionWatch) run(ctx context.Context, camID string) {
	swarm.EnsembleRun(ctx,
		func(c context.Context) { w.listen(c, camID) },
		func(c context.Context) { w.report(c, camID) },
	)
}

// listen keeps a subscription to the camera's events, and notes what they say.
func (w *motionWatch) listen(ctx context.Context, camID string) {
	wait := motionRetryMin
	for ctx.Err() == nil {
		subscribed, err := w.follow(ctx, camID)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errkind.ErrNotFound) {
			utils.Logger.Info().Str("cam", camID).Msg("the camera has no events: its motion records nothing")
			return
		}
		if subscribed {
			wait = motionRetryMin
		}
		utils.Logger.Warn().Err(err).Str("cam", camID).Dur("retry_in", wait).Msg("camera events")
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, motionRetryMax)
	}
}

// follow is one subscription, from its opening to its loss. It says whether the
// camera gave it at all.
//
// There is no renewal: a pull is one, by ONVIF's own rule.
func (w *motionWatch) follow(ctx context.Context, camID string) (subscribed bool, err error) {
	sub, err := w.subscribe(ctx)
	if err != nil {
		return false, fmt.Errorf("subscribe: %w", err)
	}
	defer func() {
		// Released even after a pull that failed, which most often leaves the
		// subscription alive: a camera keeps a handful of them, and refuses the
		// next one once it has none left.
		if cerr := sub.Unsubscribe(ctx); cerr != nil {
			utils.Logger.Debug().Err(cerr).Str("cam", camID).Msg("camera events not released")
		}
		// What moves is not known any longer. The next subscription starts with
		// the camera saying it again.
		w.forget()
	}()

	for {
		notifications, err := w.pull(ctx, sub)
		if err != nil {
			return true, fmt.Errorf("pull: %w", err)
		}
		w.note(notifications)
	}
}

func (w *motionWatch) subscribe(ctx context.Context) (EventSubscription, error) {
	ctx, cancel := context.WithTimeout(ctx, motionContact)
	defer cancel()
	return w.events.Subscribe(ctx)
}

func (w *motionWatch) pull(ctx context.Context, sub EventSubscription) ([]sdk.Notification, error) {
	ctx, cancel := context.WithTimeout(ctx, motionPull+motionContact)
	defer cancel()
	return sub.Pull(ctx)
}

// note takes in what the camera said, in the order it said it.
func (w *motionWatch) note(notifications []sdk.Notification) {
	w.lock.Lock()
	for _, n := range notifications {
		source, moves, ok := motionOf(n)
		if !ok {
			continue
		}
		_, moved := w.moving[source]
		switch {
		case !moves:
			delete(w.moving, source)
		case !moved && len(w.moving) < maxMotionSources:
			w.moving[source] = struct{}{}
			w.started = true
		}
	}
	started := w.started
	w.lock.Unlock()

	if started {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

func (w *motionWatch) forget() {
	w.lock.Lock()
	defer w.lock.Unlock()
	clear(w.moving)
}

// due says whether there is a motion to report: one under way, or one that has
// not been told yet, which now is.
func (w *motionWatch) due() bool {
	w.lock.Lock()
	defer w.lock.Unlock()
	due := w.started || len(w.moving) > 0
	w.started = false
	return due
}

// report tells the hub of the motion, at a third of each lease while it lasts,
// as whoever watches a camera does.
//
// Never sooner, whatever the camera says meanwhile: a camera that starts and
// stops a hundred times a second costs the hub no more than one that moves all
// day. What starts in between is told at the next turn, and the lease under way
// covers it until then.
func (w *motionWatch) report(ctx context.Context, camID string) {
	var next time.Time
	var again <-chan time.Time
	var failing bool
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		case <-again:
		}

		again = nil
		if wait := time.Until(next); wait > 0 {
			again = time.After(wait)
			continue
		}
		if !w.due() {
			continue
		}

		wait := motionReportRetry
		if lease, err := w.upstream.Motion(camID); err != nil {
			// Once for as long as it lasts: a hub that takes no reports is no
			// news every few seconds.
			event := utils.Logger.Warn()
			if failing {
				event = utils.Logger.Debug()
			}
			event.Err(err).Str("cam", camID).Msg("motion not reported")
			failing = true
		} else {
			failing = false
			utils.Logger.Debug().Str("cam", camID).Dur("lease", lease).Msg("motion")
			wait = max(lease/3, time.Second)
		}
		next = time.Now().Add(wait)
		again = time.After(wait)
	}
}

// motionOf reads what an event says of motion, if it is about that: which
// source of the camera says so, and whether something moves there.
//
// ONVIF names three topics for it, and a device uses the one it likes:
//
//	tns1:VideoSource/MotionAlarm                   State
//	tns1:RuleEngine/CellMotionDetector/Motion      IsMotion
//	tns1:RuleEngine/MotionRegionDetector/Motion    State
//
// Each is a state, true and then false, so that a camera tells when it is over;
// what is only an instant, a line crossed, comes with one of them. The last
// segment of the topic decides, since the detector before it is where a maker
// puts a name of its own.
func motionOf(n sdk.Notification) (source string, moves, ok bool) {
	last := n.Topic[strings.LastIndexByte(n.Topic, '/')+1:]
	last = last[strings.IndexByte(last, ':')+1:]
	if last != "Motion" && last != "MotionAlarm" {
		return "", false, false
	}

	i := slices.IndexFunc(n.Data, func(it sdk.Item) bool { return it.Name == "State" || it.Name == "IsMotion" })
	if i < 0 {
		return "", false, false
	}
	switch n.Data[i].Value {
	case "true", "1":
		moves = true
	case "false", "0":
	default:
		return "", false, false
	}
	if n.Operation == "Deleted" {
		// The source itself is gone, whatever it last said.
		moves = false
	}

	var b strings.Builder
	b.WriteString(n.Topic)
	for _, it := range n.Source {
		b.WriteString(" " + it.Name + "=" + it.Value)
	}
	return b.String(), moves, true
}

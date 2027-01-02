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
	"testing"
	"testing/synctest"
	"time"

	"github.com/ontavu/cams-agent/errkind"
	"github.com/ontavu/cams-agent/upctrl"
	"github.com/ontavu/onvif/v2/sdk"
)

const testLease = 30 * time.Second

// alarm is what most cameras say of motion.
func alarm(moves bool) sdk.Notification {
	return sdk.Notification{
		Topic:     "tns1:VideoSource/MotionAlarm",
		Operation: "Changed",
		Source:    []sdk.Item{{Name: "Source", Value: "video"}},
		Data:      []sdk.Item{{Name: "State", Value: fmt.Sprint(moves)}},
	}
}

// fakeEvents is a camera whose events are a script: what each pull returns,
// after how long. A pull past the end of the script has nothing to say, for as
// long as it may wait.
type fakeEvents struct {
	refuse []error // what the first subscriptions are answered

	lock       sync.Mutex
	script     []saying
	subscribed []time.Duration
	released   int
	began      time.Time
}

type saying struct {
	after time.Duration
	what  []sdk.Notification
	err   error
}

func (f *fakeEvents) Subscribe(context.Context) (EventSubscription, error) {
	f.lock.Lock()
	defer f.lock.Unlock()
	if f.began.IsZero() {
		f.began = time.Now()
	}
	f.subscribed = append(f.subscribed, time.Since(f.began))
	if n := len(f.subscribed); n <= len(f.refuse) && f.refuse[n-1] != nil {
		return nil, f.refuse[n-1]
	}
	return f, nil
}

func (f *fakeEvents) Pull(ctx context.Context) ([]sdk.Notification, error) {
	f.lock.Lock()
	next := saying{after: motionPull}
	if len(f.script) > 0 {
		next, f.script = f.script[0], f.script[1:]
	}
	f.lock.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(next.after):
		return next.what, next.err
	}
}

func (f *fakeEvents) Unsubscribe(context.Context) error {
	f.lock.Lock()
	defer f.lock.Unlock()
	f.released++
	return nil
}

// fakeUpstream is the way to a hub that wants a camera for testLease, and
// remembers when it was told.
type fakeUpstream struct {
	upctrl.UpstreamController
	fail error

	began time.Time
	lock  sync.Mutex
	told  []time.Duration
	cams  []string
}

func (f *fakeUpstream) Motion(camID string) (time.Duration, error) {
	f.lock.Lock()
	defer f.lock.Unlock()
	f.told = append(f.told, time.Since(f.began))
	f.cams = append(f.cams, camID)
	return testLease, f.fail
}

// watchFor runs a watch over the script for a while, on synctest's clock, and
// returns when the hub was told of something.
func watchFor(t *testing.T, events *fakeEvents, upstream *fakeUpstream, during time.Duration) []time.Duration {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		upstream.began = time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), during)
		defer cancel()
		newMotionWatch(events, upstream).run(ctx, "cam")
	})
	return upstream.told
}

func seconds(at ...int) []time.Duration {
	var out []time.Duration
	for _, s := range at {
		out = append(out, time.Duration(s)*time.Second)
	}
	return out
}

func TestMotion_ToldWhileItLastsAndNoLonger(t *testing.T) {
	flood := make([]sdk.Notification, 0, 2*motionPullLimit)
	for range motionPullLimit {
		flood = append(flood, alarm(true), alarm(false))
	}

	for _, tc := range []struct {
		name   string
		script []saying
		during time.Duration
		want   []time.Duration
	}{
		{
			name:   "nothing moves",
			script: []saying{{after: time.Second, what: []sdk.Notification{alarm(false)}}},
			during: time.Minute,
		},
		{
			name: "told at once, then at each third of a lease until it stops",
			script: []saying{
				{after: 2 * time.Second, what: []sdk.Notification{alarm(true)}},
				{after: 25 * time.Second, what: []sdk.Notification{alarm(false)}},
			},
			during: 2 * time.Minute,
			want:   seconds(2, 12, 22),
		},
		{
			name:   "over before the camera answered, and told all the same",
			script: []saying{{after: time.Second, what: []sdk.Notification{alarm(true), alarm(false)}}},
			during: time.Minute,
			want:   seconds(1),
		},
		{
			name: "one that starts under a lease waits for its turn",
			script: []saying{
				{after: time.Second, what: []sdk.Notification{alarm(true), alarm(false)}},
				{after: 3 * time.Second, what: []sdk.Notification{alarm(true), alarm(false)}},
			},
			during: time.Minute,
			want:   seconds(1, 11),
		},
		{
			name: "a camera that never stops saying so costs no more",
			script: []saying{
				{after: time.Second, what: flood}, {after: time.Second, what: flood},
				{after: time.Second, what: flood}, {after: time.Second, what: flood},
			},
			during: time.Minute,
			want:   seconds(1, 11),
		},
		{
			name: "a subscription that is lost leaves nothing moving",
			script: []saying{
				{after: time.Second, what: []sdk.Notification{alarm(true)}},
				{after: time.Second, err: errors.New("the camera went away")},
			},
			during: time.Minute,
			want:   seconds(1),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &fakeUpstream{}
			got := watchFor(t, &fakeEvents{script: tc.script}, upstream, tc.during)
			if !slices.Equal(got, tc.want) {
				t.Errorf("the hub was told at %v, want %v", got, tc.want)
			}
			if i := slices.IndexFunc(upstream.cams, func(c string) bool { return c != "cam" }); i >= 0 {
				t.Errorf("a motion was told of %q", upstream.cams[i])
			}
		})
	}
}

// A hub that cannot be told is asked again while something still moves, and not
// about what is over.
func TestMotion_AReportThatFailsIsTriedAgain(t *testing.T) {
	events := &fakeEvents{script: []saying{
		{after: time.Second, what: []sdk.Notification{alarm(true)}},
		{after: 12 * time.Second, what: []sdk.Notification{alarm(false)}},
	}}
	got := watchFor(t, events, &fakeUpstream{fail: errors.New("no link")}, time.Minute)
	if want := seconds(1, 6, 11); !slices.Equal(got, want) {
		t.Errorf("the hub was told at %v, want %v", got, want)
	}
}

// A camera that refuses is asked less and less often; one that gave a
// subscription and lost it starts over; and each one given is given back.
func TestMotion_SubscribesAgain(t *testing.T) {
	refused := errors.New("no more pull points")
	events := &fakeEvents{
		refuse: []error{refused, refused, refused},
		script: []saying{{after: 5 * time.Second, err: errors.New("rebooted")}},
	}
	watchFor(t, events, &fakeUpstream{}, time.Minute)
	if want := seconds(0, 2, 6, 14, 21); !slices.Equal(events.subscribed, want) {
		t.Errorf("subscribed at %v, want %v", events.subscribed, want)
	}
	if events.released != 2 {
		t.Errorf("%d subscriptions given back, want both", events.released)
	}
}

func TestMotion_ACameraWithoutEventsIsLeftAlone(t *testing.T) {
	events := &fakeEvents{refuse: []error{fmt.Errorf("event service %w", errkind.ErrNotFound)}}
	var took time.Duration
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		newMotionWatch(events, &fakeUpstream{}).run(t.Context(), "cam")
		took = time.Since(began)
	})
	if took != 0 || len(events.subscribed) != 1 {
		t.Errorf("the watch ended after %v and %d subscriptions, want at once and one", took, len(events.subscribed))
	}
}

// What is remembered of a camera is bounded, however many sources it names, and
// a source that was let in is still heard.
func TestMotion_SourcesAreBounded(t *testing.T) {
	w := newMotionWatch(nil, nil)
	named := func(i int, moves bool) sdk.Notification {
		n := alarm(moves)
		n.Source = []sdk.Item{{Name: "Source", Value: fmt.Sprint(i)}}
		return n
	}
	var all []sdk.Notification
	for i := range 10 * maxMotionSources {
		all = append(all, named(i, true))
	}
	w.note(all)
	if len(w.moving) != maxMotionSources {
		t.Errorf("%d sources are remembered, want %d", len(w.moving), maxMotionSources)
	}
	w.note([]sdk.Notification{named(0, false)})
	if len(w.moving) != maxMotionSources-1 {
		t.Errorf("%d sources are remembered once one stopped, want %d", len(w.moving), maxMotionSources-1)
	}
}

func TestMotionOf(t *testing.T) {
	item := func(name, value string) []sdk.Item { return []sdk.Item{{Name: name, Value: value}} }
	for _, tc := range []struct {
		name      string
		in        sdk.Notification
		moves, ok bool
	}{
		{"an alarm", sdk.Notification{Topic: "tns1:VideoSource/MotionAlarm", Data: item("State", "true")}, true, true},
		{"its end", sdk.Notification{Topic: "tns1:VideoSource/MotionAlarm", Data: item("State", "false")}, false, true},
		{"cells", sdk.Notification{Topic: "tns1:RuleEngine/CellMotionDetector/Motion", Data: item("IsMotion", "1")}, true, true},
		{"a region", sdk.Notification{Topic: "tns1:RuleEngine/MotionRegionDetector/Motion", Data: item("State", "0")}, false, true},
		{"a maker's own detector", sdk.Notification{Topic: "tns1:RuleEngine/tnsacme:Smart/tnsacme:Motion", Data: item("State", "true")}, true, true},
		{"no namespace", sdk.Notification{Topic: "VideoSource/MotionAlarm", Data: item("State", "true")}, true, true},
		{"the source is gone", sdk.Notification{Topic: "tns1:VideoSource/MotionAlarm", Operation: "Deleted", Data: item("State", "true")}, false, true},
		{"a line crossed", sdk.Notification{Topic: "tns1:RuleEngine/LineDetector/Crossed", Data: item("ObjectId", "15")}, false, false},
		{"a contact", sdk.Notification{Topic: "tns1:Device/Trigger/DigitalInput", Data: item("LogicalState", "true")}, false, false},
		{"no state", sdk.Notification{Topic: "tns1:VideoSource/MotionAlarm"}, false, false},
		{"neither true nor false", sdk.Notification{Topic: "tns1:VideoSource/MotionAlarm", Data: item("State", "maybe")}, false, false},
		{"nothing", sdk.Notification{}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, moves, ok := motionOf(tc.in)
			if moves != tc.moves || ok != tc.ok {
				t.Errorf("motionOf = %v, %v; want %v, %v", moves, ok, tc.moves, tc.ok)
			}
		})
	}

	a, b := alarm(true), alarm(true)
	b.Source = []sdk.Item{{Name: "Source", Value: "other"}}
	first, _, _ := motionOf(a)
	second, _, _ := motionOf(b)
	if first == second || !strings.HasPrefix(first, a.Topic) {
		t.Errorf("two sources are taken for one: %q and %q", first, second)
	}
}

// nameless is a device nothing here asks for anything.
type nameless struct{ Appliance }

func (nameless) GetUUID() string { return "" }

// The watch belongs to the agent: it starts with Run, plays or not, and Run does
// not return before it has.
func TestAgent_WatchesMotionForAsLongAsItRuns(t *testing.T) {
	events := &fakeEvents{script: []saying{{what: []sdk.Notification{alarm(true)}}}}
	upstream := &fakeUpstream{began: time.Now()}
	id := fmt.Sprintf("motion-%d", time.Now().UnixNano())
	agent, err := New(nameless{}, "inproc://cams/test/"+id, "inproc://cams/test/none",
		WithKey(id), WithMotion(events, upstream))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.Run(ctx)
	}()

	told := func() int {
		upstream.lock.Lock()
		defer upstream.lock.Unlock()
		return len(upstream.told)
	}
	for deadline := time.Now().Add(5 * time.Second); told() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the hub was told nothing")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the agent did not stop")
	}
	if events.released != 1 {
		t.Errorf("%d subscriptions given back when the agent stopped, want 1", events.released)
	}
}

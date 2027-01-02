# cams-agent

Read [README.md](README.md) first: what the agent and `cams-agent-cli` are, how they are built,
run and configured. [ARCHITECTURE.md](ARCHITECTURE.md) is what the agent is made of. This
file holds the rules for changing it; [The documents here](#the-documents-here) says which
of the three owns what.

## Commands

```sh
ci/check.sh     # everything CI checks
```

The script is the list of what is checked, and it refuses a run that changed the working
tree. `.github/workflows/ci.yml` runs it, and builds the image in a job of its own. The
image is the one check the script cannot run, since it needs Docker; add any other check
to the script, never to the workflow alone.

The script needs Python 3 and numpy too, for the tests of [the listener](listener/README.md),
and none of its models.

The `go` line of `go.mod` is the language floor. CI and the image build with the release
pinned in `.github/workflows/ci.yml` and in the `Dockerfile`, and the two pins move
together. Keep the floor at or below that, and do not raise it past the locally installed
toolchain without intending to: with `GOTOOLCHAIN=auto`, Go then downloads a toolchain
silently on the next build.

## What may be imported, and by whom

This module requires [cams-api](https://github.com/ontavu/cams-api), the gRPC contract,
[cams-go-utils](https://github.com/ontavu/cams-go-utils) and
[go-swarm](https://github.com/ontavu/go-swarm), all three under the MPL-2.0 and all three
**at a tagged version, never through a `replace`**. A change to any of them is a release
there, and then `go get <module>@vX.Y.Z` and `go mod tidy` here.

ONVIF and WS-Discovery come from [onvif](https://github.com/ontavu/onvif) and
[go-wsd](https://github.com/ontavu/go-wsd), under the same rule, and not from the
`github.com/jfsmig` modules they started as. `onvif` v2.0.1 still declares the old path
in its `go.mod` and cannot be required: v2.0.2 is the first tag that can.

**Nothing outside this repository may import it, and the Cams hub above all.** This module
is under the AGPL-3.0, and the hub is proprietary: linking this code would put the hub
under the AGPL. What both sides need belongs in cams-go-utils, or in cams-api if it is
part of the contract.

RTSP comes from upstream [gortsplib](https://github.com/bluenviron/gortsplib), **never from
a fork of it**. The agent once depended on a modified copy, for the hooks `ListenPacket`,
`DialContext` and `Tunnel`, and all three are upstream now.

`cams-go-utils` knows nothing of the contract, so its gRPC helpers apply no keepalive
unless told to. **Every dial passes `wire.DialOptions()...`**, and there is one: the
agent's, in `bin/cams-agent/dial.go`, which both upstreams share. A dial that forgets them
still connects. It just has no keepalive, so behind a NAT the agent becomes the zombie
that cams-api's `wire/keepalive.go` describes.

**The control stream and every upload each hold a connection of their own.** Never one
`grpc.ClientConn` for two of them: every stream on an HTTP/2 connection shares its
flow-control window, and an upload held back by the hub's back pressure would hold the
others back with it -- the control stream above all, which carries `STOP`.

**Cleartext is `--insecure`, by name, and nothing else.** No zero value, missing file or
empty setting falls back to it: `upagent.New` refuses a configuration with no dialer, and
the agent refuses to start with neither a token nor a certificate, and refuses a token
beside `--insecure`. **A key is a path, the token a path or an environment variable, and a
camera's password an environment variable**, never a flag's value, and none of them
reaches a log or an error message: the token is held as cams-go-utils'
`utils.BearerToken`, which never prints.

## What a microphone picks up

* **The sound stays on the machine.** `hearing.New` and the listener's `bind` each refuse
  an address another machine could reach, a name included, and neither has a setting that
  allows it. Nothing writes samples to a disk.
* **What was heard reaches the hub, and nothing else.** Never a log, at any level, nor an
  error message: an error about a line or an argument says what is wrong with it and does
  not quote it, on either side. A name of a noise is no better than a word there.
* **Only an answer of the hub opens a microphone**, and nothing remembers one across a
  restart or past `soundGrace`.
* **The protocol has a version**, and [listener/README.md](listener/README.md) is where it
  is written, since the two programs are not always updated together.

## The agents talk over the bus, not through each other

[ARCHITECTURE.md](ARCHITECTURE.md#internal-agents) says what the internal agents are, how
they are owned and what crosses between them. The rules for changing them, over the
[Mangos](https://github.com/nanomsg/mangos) bus they exchange plain text commands on:

1. **An agent package is imported by `main` and nothing else.** Everything else holds a
   controller. `main` builds each pair and injects a factory, which is why
   `lanagent.New` takes a `CameraFactory` rather than knowing how a camera is made. An
   agent may name a *controller* package -- `lanagent` names `camctrl`, `upagent` names
   `lanctrl` -- because a controller drags nothing behind it. Naming another *agent*
   package is what is forbidden, and the check is mechanical: `ci/check.sh` lists, for
   each of `camagent`, `lanagent` and `upagent`, every package other than a `main` that
   imports it, and fails if there is any, naming every one. Test files are not checked.
2. **The controller package owns the vocabulary; `agentbus` owns the framing.** The
   vocabulary cannot live in the agent, or every holder of a controller would pull the
   agent in transitively. The framing is shared so that the awkward parts of rule 7 exist
   in exactly one place.
3. **Ownership is a tree, and an owner joins what it started.** Every path out of a `Run`
   has to leave nothing of its own behind, which means the teardown belongs in a `defer`
   rather than at the end of the happy path.
4. **An agent depends on no other agent, and on no channel it did not create.** Where it
   needs a neighbour it depends on the interface the neighbour's controller package
   declares -- `camctrl.CameraController`, `lanctrl.LanController` -- and `main` injects
   something that satisfies it. One declaration per contract, beside the vocabulary it
   belongs to, so consumers cannot drift apart. A channel handed in from outside would
   tie two agents' lifetimes together behind the bus's back; there are none, and there is
   no reason to add one.

   **A controller's `New` returns the concrete `*Client`, not the interface.** Returning
   the interface looks tidier and costs more than it looks: the contract is narrower than
   the client on purpose, so returning it puts the remaining methods out of reach of
   every caller including the tests. That is how `Ping`, `State` and one `Close` went
   missing once already. Each package carries a
   `var _ XController = (*Client)(nil)` so the two cannot drift.

   **The other half of the rule, learned the harder way: a contract narrower than what
   the agent has to do is a bug, not tidiness.** `camctrl.Client.Ping` existed and
   `CameraController` did not declare it, so the LAN agent -- which owns the cameras and
   holds only the interface -- could not send the one verb that completes a `Play` after
   a `Pause`. Every camera asked to restart while it was still stopping parked in
   `StateResuming` for good. Nothing failed, nothing logged, and the compile-time proof
   above cannot catch it: it proves the client satisfies the contract, never that the
   contract covers the job.
5. **An agent binds its endpoint when it is built, not when it is run.** A mangos `Dial`
   is synchronous, so a controller created before the agent's `Run` was scheduled would
   be refused. It also means an agent that is built and then abandoned must be `Close`d,
   or its endpoint leaks.
6. **The media does not travel on the control bus.** `agentbus` is REQ/REP and
   synchronous; media goes through `mediabus`, which is PUSH/PULL. The queue that bounds
   the media in flight is the PUSH socket's own, and the camera's send is where an
   overflow is counted.
7. **Requests are at most once.** A `req` socket resends after a minute by default, which
   would replay a command that is not idempotent. Retry is disabled and a receive
   deadline is set instead. The corollary is that a command whose peer disappears while
   answering reports `ErrCanceled`; only a stopping command, where the peer going away
   *is* the result, may treat that as success -- that is what
   `agentbus.Client.DoTolerateGone` is for. A controller fronting an agent that itself
   calls another one wants the longer timeout, so the inner hop expires first and the
   failure is reported where it happened.

## A camera's key is for good

[ARCHITECTURE.md](ARCHITECTURE.md#which-name-a-camera-gets) says how `cameraKey` makes,
of what a device reports, the key its camera is registered under. **What it answers for
an identifier it never answers otherwise, in any release.** The key is the camera's
identity at the hub: a camera whose key moved comes back as another one, bound to no
agent, with no archive, shared with nobody, and the one it was stays behind.

* `lanagent/key_test.go` holds the vectors. One is added for a format met in the field,
  and none is changed or removed: a change that needs one edited is a change of every
  such camera's identity, and wants a migration at the hub, not a new expectation.
* **The hub's rule is copied, not imported**, since the hub is proprietary and nothing
  here may link it: `safeKey`, and the test's own copy of cams-hub's `go/view/names`,
  `SafeStreamID`. A rule the hub loosens is loosened here at leisure; one it tightens is
  tightened here first.
* **One key, everywhere.** The LAN agent hands the key to the factory that builds the
  camera, and the registration, the upload, the buses and every log name the camera by
  it. `appliance.GetUUID()` is the device's word, for ONVIF and for the one log line
  that sets it beside the key.

## Go engineering rules

These are requirements, not preferences. They follow from what the code is: a
long-running relay, on unattended hardware, fed by devices whose output cannot be
trusted.

### The code has to be unit tested

New or modified logic ships with its tests, in the same change.

* Every package has tests. Prefer a narrow interface on the consumer side over a fixture
  that needs a server: `upagent` tests its whole gRPC logic against `pb.RegistrarClient`
  and a two-line `controlStream`.
* Anything touching goroutines or channels must also pass `go test -race ./...`.
* Test through the exported API where possible; these packages are small enough that it
  is rarely a real constraint.
* Prefer a table test over a hand-rolled loop, and `t.Fatal` over logging and carrying
  on with a broken fixture.
* When a test's comment and its assertion disagree, the comment usually records the
  intent. Read the implementation before deciding which of the two is the bug.

### Errors are never silently ignored

* No `_ = f()`, no empty `if err != nil {}`, no naked `return` that drops an error. When
  an error truly cannot be acted upon, log it and leave a comment saying why.
* Add context on the way up with `fmt.Errorf("describe: %w", err)`, and only under an
  `if err != nil`: a nil error wrapped with `%w` is a non-nil one, reading
  `describe: %!w(<nil>)`, and `go vet` does not see it. `%v` in place of `%w` severs
  `errors.Is`; and a sentinel is compared with `errors.Is`, never with `==`.
* A failure a caller may branch on wraps one of `errkind`'s sentinels, as in
  `fmt.Errorf("argument %q %w", arg, errkind.ErrNotValid)`. Only its text crosses a bus.
* `github.com/juju/errors` is gone from this module, and `ci/check.sh` refuses it back.
* An error raised inside a goroutine reaches its owner through the group that supervises
  it, not through a log line alone.
* `go vet ./...` must stay clean; it catches the cheapest half of this class.

### No goroutine may leak

Every goroutine has an end that is reachable from the outside.

* A goroutine either takes a `context.Context` and returns when it is done, or belongs
  to an `errgroup.Group` or a `swarm.Swarm` that somebody waits on.
* `swarm.New` and `swarm.NewEnsemble`, from
  [go-swarm](https://github.com/ontavu/go-swarm), are the local idiom for a supervised
  group: they hold the cancel and the `WaitGroup`, and count live members.
* Whoever cancels also waits. A `Cancel()` with no matching `Wait()` lets the process
  tear down while work is still running.
* A library that knows nothing about contexts needs an explicit bridge. See
  `runStreamOnce` in `camagent/stream.go`, where a `context.AfterFunc` closes the RTSP
  client in order to release whichever call to it is under way, from the first exchange
  to `Client.Wait()`.
* Watch for the deadlock shape where every member of a group waits on a cancellation
  that only that group's own `Wait()` could ever produce.

### A service stops when it is told to

`cams-agent` is meant to run under something that stops it with `SIGTERM` -- a container
runtime, systemd, a supervisor. That signal is the only notice it gets.

* **Trap `syscall.SIGTERM`, and never `os.Kill`.** `os.Kill` is `SIGKILL`, which cannot
  be caught; Go accepts it in `signal.Notify` and ignores it, so a binary listing it and
  `os.Interrupt` handles `SIGINT` alone. `SIGTERM` then keeps its default disposition and
  the process dies where it stands. Measured on a Go service that made this mistake:
  `SIGTERM` exited 143 with no drain, `SIGINT` exited 0 drained --
  identical from a terminal, opposite everywhere else. Both binaries here take
  `syscall.SIGTERM, syscall.SIGINT`.

### No buffer may grow indefinitely

A camera is an adversarial producer by default: it outruns the uplink, or emits
malformed frames forever.

* Every channel crossing a goroutine boundary is created with an explicit capacity, and
  that capacity is a named constant near the type, not a literal at the call site.
* Every queue has a deliberate policy for being full: drop, or apply back-pressure.
  There is no third choice, and "block forever" is not a policy.
* On a media path, dropping beats blocking. Holding a reading goroutine stalls the whole
  RTSP session and trips its timeout detection, which costs far more than one packet.
  Count the drops and report them, the way `mediaSink.push` counts them in
  `camagent/stream.go` and the end of each session logs the totals.
* Never accumulate per-packet or per-frame data in a slice or a map that nothing prunes.

### Review the local code as a senior Go developer

When reviewing what is already here, apply the judgement of somebody who has operated Go
services, not a linter's.

* Say plainly what is wrong and why it will fail, naming the input or the interleaving
  that breaks it, rather than expressing a general unease.
* Look at concurrency first: races, missed cancellations, unbounded growth, lock
  ordering, a stream that tolerates a single writer being fed from two goroutines.
* Separate what must change from what you would merely prefer, and let the second
  category go.
* Verify a claim against the code before making it. Read the dependency's own source
  when its contract is not obvious: whether a callback fires on every transport is
  answered by the library, not by intuition.
* Report a pre-existing defect found along the way even when it falls outside the task,
  and say that it is pre-existing.

## Mangos traps, all verified against v3.4.2

The library's documentation disagrees with its code in three places that cost real time.
Each is worked around in `agentbus` or `mediabus`, with a comment; do not undo them.

* **`OptionBestEffort` on PUSH discards about half of everything**, at any load, and
  reports success. It arms the discard branch of a `select` with an already-closed
  channel, so it competes with the enqueue branch even on an empty queue. Measured: of
  2000 frames sent to a puller that was keeping up, 999 arrived.
* **A negative send or receive deadline does not mean "non-blocking"**, contrary to the
  documented behaviour. `xpush` and `xpull` both guard on `> 0`, so a negative value is
  the same as none and blocks forever. There is no non-blocking send.
* **`OptionLinger` is dead code.** The constant is declared and re-exported, with
  upstream's own `// Remove?`, and read by nothing. `Close` never waits, and anything
  still queued is discarded.

Also worth knowing: options must be set before `Dial`/`Listen`, because
`xpush.SetOption` replaces the send queue while `SendMsg` reads it without the lock.

## Licence header on every `.go` file

```go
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
```

Keep a blank line between the notice and `package`, or Go takes the licence for the
package's doc comment. A file that comes here from an MPL module takes this header, and
leaves its old one behind: `lan/discover.go`, which came from cams-go-utils, is the
example.

## Attribution: `Assisted-By`, never `Co-Authored-By`

A model is a tool, not an author. Work an assistant helped with ends its commit message,
and its pull request description, with one line: `Assisted-By: Claude Code`,
`Assisted-By: Codex`, and so on.

- **The tool, not the model.** Model names change every few months; the tool is what was
  actually run.
- **No address**, and no `Co-Authored-By`. Git and GitHub read that trailer as a person.
  In a copyleft project the authors are the copyright holders, and they are listed in
  `AUTHORS`.
- **Nothing in the sources.** No `// generated by <model>`, and no model name anywhere.

## Releases

A release is a tag, `vX.Y.Z`, below v1 while the commands and their flags still move. CI
runs on the tag as on any other push.

**Never move or recreate a tag.** The Go checksum database remembers the first content it
saw for a version, so a moved tag fails `go install` for everyone who already fetched it.
A mistake is fixed by the next version.

## The documents here

* **The README is what the agent and `cams-agent-cli` are and how to run them;
  `ARCHITECTURE.md` is what the agent is made of; this file is what must stay true when
  either changes.** A fact lives in the one that owns it and is linked from the others.
  The ownership tree of the agents is described in `ARCHITECTURE.md`, and the rule that
  an owner joins what it started is here; why the image needs the host's network is in
  the README, and nowhere else.

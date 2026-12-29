# cams-agent

A LAN agent for ONVIF cameras: what runs on the user's own network, beside the cameras,
and relays their streams to a hub. It is two commands:

* **`cams-agent`** discovers the ONVIF cameras it can see, registers their streams with the
  hub, and uploads a stream when it is told to. It only dials out, which is what lets it
  live behind a NAT.
* **`cams-agent-cli`** is the agent's client, for one-off work beside the cameras.
  `cams-agent-cli cam play` finds a camera and records its stream into a
  [capture archive](#the-capture-archive), with no hub at all.

The hub's own client, which logs a person in and asks the hub for a stream, is
`cams-hub-cli`, built with the hub: [cams's ARCHITECTURE.md](https://github.com/ontavu/cams/blob/main/ARCHITECTURE.md#the-parts)
says what each client talks to, and as whom.

How it works inside, and the calls it makes to the hub, are in
[cams-api](https://github.com/ontavu/cams-api), and builds on
[cams-go-utils](https://github.com/ontavu/cams-go-utils),
[go-swarm](https://github.com/ontavu/go-swarm), and
[onvif](https://github.com/ontavu/onvif) and [go-wsd](https://github.com/ontavu/go-wsd)
for ONVIF and WS-Discovery.

## Install

```shell
go install github.com/ontavu/cams-agent/bin/...@latest     # the last release
go install github.com/ontavu/cams-agent/bin/...@main       # what this page describes
```

`@latest` is the last tag, which can be behind `main`, and so behind this page; `@vX.Y.Z`
pins one. Or, from a clone, `go build -o . ./bin/...`. Go 1.26.7 or newer; no C toolchain and no
protoc, because the gRPC bindings come from cams-api.

### The image

```shell
docker build -t cams-agent:local .
docker run --rm --network host -e CAMS_ONVIF_PASSWORD=... \
    -v /etc/cams/agent:/etc/cams/agent:ro cams-agent:local \
    cams-agent --control <hub>:6000 --token-file /etc/cams/agent/token
```

`--build-context cams-api=../cams-api` builds it against a cams-api checkout rather than
the release `go.mod` requires, through a `go.work` made inside the build: how a change of
the contract is tried before it is a release. The `Dockerfile` says how.

**It takes the host's network namespace**, and that is not a setting to relax. Discovery
is WS-Discovery: a multicast probe sent per interface, over the interfaces the agent can
enumerate. Inside a bridge namespace that is one veth, the probe never leaves the host and
no camera is ever found -- and no port mapping fixes it, because there is no port, only a
multicast group the container is not on. On a machine that runs Docker the agent will
also probe every `veth` and `br-` bridge it can see and log a failure for each; they are
harmless, and the `discover` patterns of the configuration file are how to narrow them.
For a NAS or a router, `macvlan` is the better answer: a real MAC address on the LAN and
real multicast, at the cost of naming the parent interface and losing host-to-container
traffic.

## Running it

```shell
cams-agent --control <hub>:6000 --token-file agent.token  # 127.0.0.1:6000 by default
cams-agent-cli cam play <host[:port]>                     # record a camera, with no hub
```

The agent registers each camera under a key of its own making, which it logs as the
`key` of each device it adds, beside its `endpoint` and what the device calls itself,
`reported`. The key is the device's identifier made into something the hub takes --
`urn:uuid:0000…-EC71DB76E907` is registered as `0000…-ec71db76e907` -- and stays the
same for as long as the device reports the same thing:
[ARCHITECTURE.md](ARCHITECTURE.md#which-name-a-camera-gets) says how. The `uuid` of a
[configured camera](#configuration) sets it instead. The hub files the camera under the account the agent acts for, which it knows by
[the agent's credential](#the-link-to-the-hub): the person its token was issued for,
whom the agent never knows, or the person its certificate was signed for. That account and the
camera's key are what a stream is asked for by, with
`cams-hub-cli play <user> <camera>`. The hub reaches an agent only through the control
stream the agent opened, so nothing is asked of it until that stream is up.

`cam play` finds the camera at `<host[:port]>` by WS-Discovery, on every interface or on
the one `--interface` names, and records ten seconds of its stream; Ctrl-C ends it sooner.
It prints the path of the [archive](#the-capture-archive) on stdout once it is closed, and
nothing else there. The address is compared exactly with the one the camera advertises,
which `cams-agent` logs as the `endpoint`: usually the bare host, with a port only when the
camera advertises one. It needs `CAMS_ONVIF_PASSWORD`, and takes `CAMS_ONVIF_USER`, `admin`
by default.

`cams-agent-cli` exits as `cams-hub-cli` does: 0 when done, 1 when what it was asked
failed, 2 when the command line is wrong and nothing was tried, and 128 and the signal's
number when a signal stopped it: 130 for Ctrl-C. A second signal ends it at once, should
the first not.

The flags of `cams-agent`: `--config`, `--user`, `--control`, `--media`, `--speed`, and
those of [the link to the hub](#the-link-to-the-hub): `--token-file`, `--tls-ca`,
`--tls-cert`, `--tls-key`, `--tls-server-name` and `--insecure`.
`--speed` shortens the registration loop from five seconds to one, and the check loop --
every camera pinged, and a count logged -- from ten seconds to one. The first discovery
runs at start-up either way, and the rescan interval is unaffected.

### The link to the hub

The hub is reached through the proxy in front of it, over TLS 1.3, which has one port per
kind of caller: `:6000` for the agents, `:6001` for `cams-hub-cli`. The proxy routes each
call by its service, so the agent dials one address for its registrations, its control
stream and its uploads, and `--media` is only for a hub without a proxy.

* **A token is how an agent proves who it is.** Add the agent on the hub's page, under
  *My agents*, or with `cams-hub-cli agents add`, and the hub shows its token. Give it to
  the agent in a file readable by the agent alone, `--token-file` or `token_file`, or as
  the value of `CAMS_AGENT_TOKEN`; never on a command line, where `ps` shows it. The agent
  reads it once, when it starts, trimmed of the whitespace around it, and sends it on
  every call as `authorization: Bearer <token>`, with no certificate. The proxy asks the
  hub whose agent it is, and writes the person it acts for into every call, over anything
  the agent says. So the agent names no account, and a user beside a token, by `--user`
  or the configuration, stops it at start-up. The hub can revoke a token; a new one takes
  a restart.
* **A certificate is the opt-in**, `--tls-cert` and `--tls-key`, for whoever prefers a key
  that never leaves the machine. From v0.6 the hub signs it, from a request made with the
  agent's own key, on the hub's page or with `cams-hub-cli agents certify`, and knows the
  agent by it as by a token: its one DNS name is the agent's id, and the proxy writes the
  agent's owner into every call. Before v0.6 its one DNS name was the account itself,
  which the hub required each registration to repeat. The agent sends that name either
  way, which a hub from v0.6 ignores; so `--user` can only repeat it, and a different one
  stops the agent at start-up. A token and a certificate together stop the agent too:
  choose one.
* **`--tls-ca`** is the authority the hub's certificate must chain to, the system's when
  it is not given, and **`--tls-server-name`** the name it must carry when that is not the
  endpoint's host. Every TLS setting is a path, so that no key travels through a flag.

With neither a token nor a certificate the agent does not start, and says how to get a
token.

**`--insecure`** is for development: cleartext, and no credential, for a hub with no
proxy in front of it, such as cams-hub's processes run on their own. The account is then
whatever `--user` or the configuration says, `plop` by default, and whoever can reach the
hub can claim any; keep such a hub on this host. Its two planes are then two processes:
the agent uploads to `127.0.0.1:6001` unless `--media` says otherwise, and refuses one
address for both. It refuses `--insecure` beside a TLS setting, and beside a token, which
would travel in cleartext.

**What the hub refuses.** A camera the hub refuses is skipped until the next registration,
and the others are registered: one bound to another agent of the same person
(`FAILED_PRECONDITION`), which they release on the hub to move it here; one past the
person's cap of cameras (`RESOURCE_EXHAUSTED`); one the hub cannot accept
(`INVALID_ARGUMENT`); and, from a hub before v0.6, one under another account than the
certificate's (`PERMISSION_DENIED`). The agent logs each with a hint, at every
registration. A credential the hub refuses (`UNAUTHENTICATED`), from any call, ends the
connection: the agent logs that it was most likely revoked or mistyped, and dials again
after a pause that doubles at each refusal in a row, up to five minutes. A registration
the hub accepts ends the backoff.

Who may watch a camera once it is registered is the hub's to decide:
[cams's AUTHORIZATION.md](https://github.com/ontavu/cams/blob/main/AUTHORIZATION.md#where-the-decision-is-made).

### The capture archive

`cams-agent-cli cam play` writes `cams-capture-*.tar` in the temporary directory (`$TMPDIR`,
else `/tmp`), logs its path when it opens it, and prints it once it is closed. It is a GNU
tar with one entry per frame, in arrival order: `000001.t0.sdp`, `000002.t0.rtp`,
`000003.t0.rtcp`... The number orders the entries, `t<N>` is the media's position in the
session description, from 0, and the extension says what the entry holds: the session
description the camera returned, or one raw RTP or RTCP packet. The description itself is
filed under `t0`, since it describes every media.

## Configuration

Four places, and the later one wins: the compiled-in defaults, then `--config`,
then the environment, then the flags. Only the credentials come from the environment —
the two of ONVIF, `CAMS_ONVIF_USER` and `CAMS_ONVIF_PASSWORD`, the same two names
`cams-agent-cli` takes, and the agent's token, `CAMS_AGENT_TOKEN` — because a password on
a command line is visible in `ps` to every user of the machine and lands in the shell
history. A variable that is set but empty changes nothing.

The file is JSON, and every field it omits keeps its default:

```json
{
  "token_file": "/etc/cams/agent/token",
  "discover": ["!lo", "!docker.*", "!veth.*", "!br-.*", "en.*", "eth.*"],
  "control": { "address": "hub.example:6000" },
  "cameras": [ { "address": "192.168.1.64" } ]
}
```

| Field | Default | What it is |
|---|---|---|
| `token_file` | none | The file holding the agent's token; `CAMS_AGENT_TOKEN`, the token itself, overrides it, and `--token-file` overrides both. A token or a certificate is required unless `--insecure`. |
| `user` | none | The account the cameras are registered under; `--user` overrides it. Refused beside a token; with a certificate it can only repeat the certificate's DNS name, which it defaults to; under `--insecure` it defaults to `plop`. |
| `tls.ca` | the system's | The authority the hub's certificate must chain to; `--tls-ca` overrides it. |
| `tls.cert` | none | The agent's certificate, in PEM, in place of a token; `--tls-cert` overrides it. |
| `tls.key` | none | Its private key, in PEM; `--tls-key` overrides it. |
| `tls.server_name` | the endpoints' host | The name the hub's certificate must carry; `--tls-server-name` overrides it. |
| `camera_user` | `admin` | The cameras' ONVIF user; `CAMS_ONVIF_USER` overrides it. |
| `camera_password` | none | Their ONVIF password; `CAMS_ONVIF_PASSWORD` overrides it, and is the better place for it. |
| `discover` | `["!lo", "!docker.*", ".*"]` | The interfaces discovery probes; see below. |
| `interfaces` | none | Interfaces probed whatever the patterns say. |
| `cameras` | none | The cameras discovery does not reach; see below. |
| `record_motion` | `false` | Whether the cameras' motion is recorded with nobody watching; see below. |
| `listener` | none | Where the program that understands sound is, on this machine; see below. |
| `language` | none | The language spoken in front of the cameras, as in `fr`, which the listener is told. |
| `scan_period` | `60` | Seconds between two rescans: the interfaces, and the configured cameras not reached yet. |
| `check_period` | `10` | Seconds between two checks: every camera pinged, and a count logged. |
| `register_period` | `5` | Seconds between two registrations with the hub. |
| `grace_generations` | `0` | Rescans a discovered camera may miss before it is forgotten; `0` forgets none. |
| `control.address` | `127.0.0.1:6000` | The hub's endpoint for agents; `--control` overrides it. Through the proxy, the uploads go there too. |
| `control.timeout` | `30` | Seconds one registration may take. |
| `media.address` | `control.address`; `127.0.0.1:6001` with `--insecure` | The hub's endpoint for the uploads; `--media` overrides it. Under `--insecure` it must differ from `control.address`, or the agent refuses to start. It has no timeout: an upload lasts as long as the camera plays. |

`discover` selects among the interfaces the system reports. Each pattern is a regular
expression that has to match the whole name, and a leading `!` excludes. The first
pattern that matches decides, and an interface that none matches is not probed: in the
example, `wlp2s0` is left out. A pattern that is not a valid expression stops the agent
at start-up, and so does one written as a glob, such as `eth*`, which as a whole-name
expression would select nothing: the error gives the pattern to write, `eth.*`. The
default probes everything but `lo` and the `docker` bridges, so on a machine that runs
Docker every `veth` and `br-` bridge gets a multicast probe and a warning; the example is
the usual way to narrow it.

`cameras` names devices discovery does not reach. They are reached in addition to the
discovered ones, are tried again at every rescan until they answer, and are never
purged. Discovery leaves their addresses alone, compared as written -- name a camera by
the address discovery reports, not by a host name -- so a camera named here keeps its
`uuid` and its credentials even where discovery sees it too. Two cameras on one address, or
under one `uuid`, stop the agent at start-up. For each:

* `address` is the host, or `host:port` when its ONVIF service is not on port 80. Not a
  URL: the device service is reached at `http://<address>/onvif/device_service`.
* `uuid` is the key the camera is registered under, as written, the `<camera>` of
  `cams-hub-cli play`: 128 characters at most, of `A-Z a-z 0-9 . _ -`, and neither `.`
  nor `..`, since the hub takes nothing else. Any other stops the agent at start-up, a
  device's `urn:uuid:...` included: write the `key` the agent logged for that camera,
  which for a UUID is what follows the prefix, in lower case and without braces. Left out, the device is
  asked for its endpoint reference, which is the identifier discovery would have
  reported, and the key is made of it; a camera that cannot answer that needs it set.
* `user` and `password` replace the agent's ONVIF credentials for that camera, each on
  its own.

`record_motion` has the agent listen to what each camera says of motion, over ONVIF, and
tell the hub for as long as something moves. The hub then has that camera streamed, and so
records it, as if somebody watched. The camera is the judge of what moves: its
sensitivity, its zones and its schedule are set in the camera. A camera with no ONVIF
events is played as before, and the log says so once, `the camera has no events`. A hub too
old to take the reports records what is watched, and the log says that too. The recording
starts a moment after the motion does: the camera has to be asked for its stream first.

`listener` has what the cameras' microphones pick up turned into words and names of
noises, by a program that runs beside the agent: [listener/README.md](listener/README.md)
says how. It is `unix:` and a path, or a loopback address and a port; the agent refuses to
start with anything else, since the sound does not leave the machine. What goes to the hub
is what was heard: the words, the name of a noise, when, and how far to trust it.

A `listener` listens to nothing by itself. **The owner of a camera says on the hub whether
it is listened to, and for the noises alone or for the words too**, and the agent asks the
hub before it opens a microphone, and again every few seconds: a camera is off until it
answers otherwise, and off again a minute after it no longer answers. The sound is read in
a session of its own, without the video, whether the camera is watched or not.

The sound has to be G.711, which every ONVIF camera with a microphone can send, or 16-bit
linear PCM. Many are set to AAC when they leave the factory: the log then says `the camera
is not listened to`, with the encoding, and the setting is in the camera's own pages.

Whoever may be heard has to know it, and in many places the law forbids it outright, a
public street or a shop above all: that is the owner's to know before they turn it on.

## Licence

[AGPL-3.0](LICENSE), or any later version. The authors are listed in [AUTHORS](AUTHORS).

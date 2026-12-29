# Architecture

What `cams-agent` is made of. [README.md](README.md) says what it is and how to install,
run and configure it. The agent is deployed on each LAN, close to the cameras, and speaks
the contract of [cams-api] toward the hub.

Its roles:
* to carry the ONVIF credentials of the user's cameras, and the credential the hub knows
  the agent by;
* to discover the devices, and to reach the ones the configuration names;
* to pilot the local cameras;
* to register the available streams in a hub;
* to trigger and tunnel the desired streams toward the hub.

## What it speaks

On the LAN, to the cameras:
* [WS Discovery], SOAP messages over multicast UDP (239.255.255.250:3702, and
  [FF02::C]:3702 on an interface with IPv6), probed on each interface the system reports
  and the `discover` patterns select; [the image](README.md#the-image) says what that asks
  of a container;
* [OnVif] to control the devices and discover their media streams: SOAP over HTTP, always
  at `http://<host[:port]>/onvif/device_service` -- the host and port of the first address
  the device advertised in its `ProbeMatch`, and the path ONVIF fixes. The advertised
  scheme is not kept, so a device whose first address is `https` is not reached;
* [RTSP] over TCP to negotiate and control the media streams;
* [RTP] and [RTCP] to consume them: UDP by default, and interleaved on the RTSP
  connection when a camera refuses that. [gortsplib] switches transport on its own,
  replaying `Setup`, and the packet callbacks fire identically either way, which is why
  nothing above `camagent/stream.go` knows which one was used.

Toward the hub, [gRPC] on the contract of [cams-api]'s `hub.proto`, every call dialled by
the agent, over TLS 1.3, to the proxy in front of the hub. Every call carries the token
the hub issued the agent, as a bearer token; or, for an agent that opted for one, the
connection carries its certificate. The proxy writes the account the agent acts for into
every call, over anything the agent says: the person the token was issued for, whom the
agent never knows and so never names, or the person the hub signed its certificate for --
before hub v0.6, the certificate's one DNS name.
[The link to the hub](README.md#the-link-to-the-hub) says how it is configured, and the
one dial both upstreams share is `bin/cams-agent/dial.go`.

| Call | Endpoint | What it carries |
|---|---|---|
| `Registrar.Register`, unary | `control` | one call per camera: [its key](#which-name-a-camera-gets), what it emits and what it calls itself, again every `register_period`; a camera the hub refuses is skipped until the next |
| `Registrar.Report`, unary | `control` | with [`record_motion`](README.md#configuration) alone: a camera's key, when something moves in front of it, and again at a third of the lease the hub answers for as long as it does |
| `Registrar.Hear`, unary | `control` | with a [`listener`](README.md#configuration) alone, for a camera that can be listened to: its key and what was heard, soon after it was, and every few seconds with nothing; the hub answers what to listen to |
| `Controller.Control`, a stream the agent opens | `control` | `PLAY` and `STOP`, pushed down by the hub |
| `Uploader.MediaUpload`, a client stream | `media` | one call per stream being uploaded, with the camera's key in its metadata: the SDP, then the raw RTP and RTCP packets |

The two endpoints are the `control` and `media` of the configuration, and through the
proxy they are one address, the agents' port, `:6000`: the proxy routes each call by its
service, `Uploader` to the data plane and the rest to the control plane. A hub without a
proxy, which `--insecure` is for, serves them from two processes, `:6000` and `:6001`, and
there they are not interchangeable -- the control plane answers `MediaUpload` with
`Unimplemented` -- which is why the agent then refuses one address for both.

**One dial, never one connection.** The control stream holds a connection of its own, and
so does each upload. Every stream on an HTTP/2 connection shares its flow-control window,
so uploads held back by the hub's back pressure would freeze the control stream if they
shared its connection.

**An upload ends with its stream.** A few seconds after a camera's last packet, the agent
ends the call, and the hub closes the recording there; the next Play opens another.

**An upload is reopened under a camera that still streams.** The proxy ends every upload
after an hour, and the hub may end one. The media sink keeps the camera's last SDP, opens
another upload at once, sends it that SDP and goes on with the frames; the hub starts its
session afresh on it, from the next keyframe. It opens one a second at most, and drops
and counts the frames in between. It opens none after the hub refused the agent's
credential, which another upload would only send again: the camera stops, and the hub has
to ask for it again.

## Which stream of a camera it takes

A camera offers several ONVIF profiles, and `chooseProfile`, in `camagent/profile.go`,
picks the one to pull. It prefers **H.264** whenever one is offered: the agent relays the
stream exactly as the camera encodes it, so the encoding it picks is the one that has to
be played, and H.265 plays in far fewer places than H.264. A camera that offers nothing
but H.265 is carried anyway, and so is JPEG. A profile with no stream URI does not
compete. Among the profiles of the best encoding on offer, the smallest frame at least
`minSubstreamHeight` tall wins, or the largest when none is that tall, and the token
breaks a tie, so the order is total and a camera does not change codec between two
reconnects.

## What it does with the sound

The sound is not relayed: only the video tracks of a stream go to the hub. Where a
`listener` is configured, a camera agent also reads the microphone, in an RTSP session of
its own that takes the sound alone (`camagent/microphone.go`), and hands the samples to the
listener, a program beside the agent (`hearing/` is its client, and
[listener/README.md](listener/README.md) its protocol). What the listener hears goes to the
hub with `Registrar.Hear`, and the samples go nowhere else.

* **The hub's answer is the only thing that opens a microphone.** `Hear` answers what the
  owner wants listened to, and there is no command for it: an agent that has not asked, or
  has had no answer for a minute, listens to nothing. A camera is asked about only when it
  has a microphone that can be read and the listener takes it, and that is how the hub
  knows which cameras can be listened to.
* **The words are not asked for when they are not wanted.** The listener is told so when
  the session opens, and transcribes none; words that came anyway are dropped here.
* **What is heard is at the time it was, by this machine's clock.** The listener counts
  samples, and a camera's clock drifts, so `soundClock` remembers when each piece arrived.
* **What is bounded.** 5 s of samples wait for a listener that is late, then are lost, and
  sent to it as silence; 500 things that were heard wait for a hub that is not there.

## Which name a camera gets

A camera is registered under a **key**, and uploaded under the same one. The key is the
camera's identity at the hub -- the agent it is bound to, its archive, whom it is shared
with -- and a directory and a segment of a URL there, so the hub takes few characters
in one: `A-Z a-z 0-9 . _ -`, 128 at most, and neither `.` nor `..`.

What a device says of itself is none of that. ONVIF has it report `urn:uuid:<uuid>`,
WS-Discovery recommends `uuid:<uuid>`, and a device writes either, in either case, in
braces, or a name of its maker's own; the agent has no say in it, and where it runs
nobody may be there to correct it. So `cameraKey`, in `lanagent/key.go`, makes the key
of whatever the device reports:

1. the blanks around it go, then one leading `urn:uuid:` or `uuid:`, in any case, then
   the braces around what is left;
2. a UUID is the key, in lower case, so that one device is one camera however it writes
   its identifier, in a probe reply or in answer to `GetEndpointReference`;
3. anything else the hub takes is the key as it is;
4. anything else has each run of bytes the hub refuses made one `-`, and the dashes at
   either end dropped; that name, cut to 115 characters, is followed by `-` and the first
   twelve hex digits of the SHA-256 of what step 1 left, so that two devices are never
   made one camera by being cleaned, and a name of which nothing is left is those digits
   alone.

An identifier that names nothing, in a probe reply, is taken for none, and the device is
asked for its own.

The device's identifier is still what the agent speaks ONVIF with, and it is logged once
beside the key, as `reported`, when the camera is added. A `uuid` of the configuration
is not the device's word but its operator's: it is the key as written, and the agent
refuses to start with one the hub would refuse.

## Internal agents

`cams-agent` is itself agent-oriented: several internal agents communicate over a
message bus implemented with [Mangos], exchanging plain-text commands.

That choice comes from the variety of long-running tasks that run independently and yet
act on each other. Each agent stays simple, mostly lock-free, and reaches the others
only through messages — which is also what makes each of them testable alone.

The internal agents:
* one for the **upstream** connection to the Hub. It performs the registrations and
  receives the `Play`/`Stop` commands, which it hands to the LAN agent's controller —
  it has no camera of its own, and depends on no other agent. It also carries what the
  camera agents have to say of motion and of what is heard;
* one for the **LAN** discovery. It is the camera manager: it knows which cameras exist,
  and it creates the camera agents;
* one per **camera**, created by the LAN agent. Where motion is recorded, it also holds a
  subscription to its camera's events, whether the camera plays or not; and where there is
  a listener, a session for its microphone, for as long as its owner wants it listened to.

Each agent has a controller structure acting as a client, which owns the wire protocol
of that agent. `main()` owns the upstream and LAN agents; the LAN agent owns the camera
agents. A camera agent that stops
on its own -- no upload could be opened for its stream, say -- is forgotten by the LAN
agent, and the next rescan learns the camera again.

The media takes another path. Each camera agent pushes its frames onto a data bus of its
own, PUSH/PULL rather than REQ/REP, and at the other end a media sink in `bin/cams-agent`
forwards them to `Uploader.MediaUpload`, opening a call when the camera announces a
stream. `main` pairs the two as one camera for the LAN agent, and runs them as an
ensemble: a camera whose sink has stopped has nowhere to push, and a sink whose camera has
exited has nothing to forward. The rules of both buses are in [AGENTS.md](AGENTS.md).

The loops, and what crosses between them. The arrows follow the data; every connection is
opened from this side. Inside the process, each arrow is a bus -- REQ/REP for the
commands, PUSH/PULL for the media -- and the dotted one is ownership.

```mermaid
flowchart LR
  cameras[("cameras")]
  hub[("hub")]
  listener["listener, on this machine"]

  subgraph agent["cams-agent: main runs the upstream and LAN agents as an ensemble"]
    subgraph up["upstream agent"]
      reg["registration loop"]
      ctl["control stream reader"]
      reports["bus server"]
    end
    subgraph lan["LAN agent"]
      nics["rescan loop, one per interface"]
      static["configured cameras loop"]
      timers["timers: rescan, check"]
      lanbus["bus server"]
    end
    subgraph bundle["camera bundle, one per camera"]
      cam["camera agent: bus server, RTSP session"]
      sink["media sink"]
    end
  end

  reg -- "LIST, MEDIA, NAME" --> lanbus
  ctl -- "PLAY, PAUSE" --> lanbus
  lanbus -- "PLAY, PAUSE, MEDIA" --> cam
  timers -- "PING" --> cam
  nics -- "EXIT, on a purge" --> cam
  cam -- "SDP, RTP, RTCP" --> sink
  cam -- "MOTION, HEAR" --> reports
  lan -. "owns" .-> bundle

  nics -- "WS-Discovery, ONVIF" --> cameras
  static -- "ONVIF" --> cameras
  cam -- "ONVIF, RTSP" --> cameras
  cameras -- "RTP, RTCP" --> cam

  cam -- "samples" --> listener
  listener -- "words, noises" --> cam

  reg -- "Registrar.Register" --> hub
  reports -- "Registrar.Report, Registrar.Hear" --> hub
  hub -- "Controller.Control" --> ctl
  sink -- "Uploader.MediaUpload" --> hub
```

## Layout

| Path | Contents |
|---|---|
| `bin/cams-agent/` | The agent's entry point: the configuration, the ownership tree, and the media sink that uploads a camera's stream (`upstream_media.go`). |
| `bin/cams-agent-cli/` | `cams-agent-cli`, the agent's client: `cam play`, which drives a camera itself, with no hub. It is meant to drive the running agent too, through a local API that nothing off its machine reaches; the agent has none yet. The hub's client is cams-hub's `cams-hub-cli`. |
| `agentbus/` | The control bus: REQ/REP, one line of text per command. Framing, client side, serving loop. No vocabulary of its own. |
| `mediabus/` | The data bus: PUSH/PULL, binary media frames. The camera connects, the upstream binds. |
| `camagent/` | The agent of one camera: the ONVIF query of its media profiles, the RTSP session, pushing the media frames onto the data bus, what the camera says of motion (`motion.go`), and its microphone (`microphone.go`, `sound.go`). Imported only by `main`. |
| `hearing/` | The client of the listener, and its protocol. |
| `listener/` | The listener itself, in Python: what is heard in the sound of a camera; see [listener/README.md](listener/README.md). |
| `camctrl/` | The controller of a camera agent, and the vocabulary they exchange. |
| `lanagent/` | The agent managing the LAN: NIC discovery, the camera registry, the camera lifecycles. Imported only by `main`. |
| `lanctrl/` | The controller of the LAN agent, and the vocabulary they exchange. |
| `lan/` | The host's network interfaces, as the system reports them. |
| `errkind/` | The kinds of failure a caller may branch on, as sentinels to wrap with `%w`. Imports nothing of this module. |
| `upagent/` | The agent holding the link to the hub: registrations and motions out, `Play`/`Stop` in. Imported only by `main`. |
| `upctrl/` | The controller of the upstream agent: `PING`, `STATE`, and `MOTION` and `HEAR`, which a camera agent sends. |
| `transport/` | A raw UDP socket pair, which nothing imports. |
| `ci/check.sh` | Everything CI checks; see [AGENTS.md](AGENTS.md). |
| `Dockerfile` | The image of `cams-agent` and `cams-agent-cli`; see [README.md](README.md). |

## References

RTSP is handled by upstream [gortsplib], which is very good and moves fast.

* RTSP [rfc2326], RTP and RTCP [rfc3550]
* RTP payload formats: H.264 [rfc6184], HEVC [rfc7798]
* [OnVif], through [onvif]; [WS Discovery], through [go-wsd]
* [gRPC], [Mangos]

[cams-api]: https://github.com/ontavu/cams-api
[gortsplib]: https://github.com/bluenviron/gortsplib
[onvif]: https://github.com/ontavu/onvif
[go-wsd]: https://github.com/ontavu/go-wsd
[rfc2326]: https://datatracker.ietf.org/doc/html/rfc2326
[rfc3550]: https://datatracker.ietf.org/doc/html/rfc3550
[rfc6184]: https://datatracker.ietf.org/doc/html/rfc6184
[rfc7798]: https://datatracker.ietf.org/doc/html/rfc7798
[OnVif]: https://www.onvif.org/
[WS Discovery]: https://en.wikipedia.org/wiki/Web_Services_Discovery
[RTSP]: https://en.wikipedia.org/wiki/Real_Time_Streaming_Protocol
[RTP]: https://en.wikipedia.org/wiki/Real-time_Transport_Protocol
[RTCP]: https://en.wikipedia.org/wiki/RTP_Control_Protocol
[gRPC]: https://grpc.io/
[Mangos]: https://github.com/nanomsg/mangos

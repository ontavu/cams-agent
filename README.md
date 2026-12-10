# cams-agent

A LAN agent for ONVIF cameras: what runs on the user's own network, beside the cameras,
and relays their streams to a hub. It is two commands:

* **`cams-agent`** discovers the ONVIF cameras it can see, registers their streams with the
  hub, and uploads a stream when it is told to. It only dials out, which is what lets it
  live behind a NAT.
* **`cams-cli`** is the client for one-off work. `cams-cli cam play` finds a camera and
  records its stream into a [capture archive](#the-capture-archive), with no hub at all.
  `cams-cli hub play <user> <camera>` asks the hub to have an agent upload a stream, as
  the operator `cams-cli hub login` logged in.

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
    cams-agent --control <hub>:6000 --tls-ca /etc/cams/agent/ca.pem \
    --tls-cert /etc/cams/agent/agent.pem --tls-key /etc/cams/agent/agent.key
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
cams-agent --tls-cert agent.pem --tls-key agent.key     # the hub on 127.0.0.1 by default
cams-cli hub login --issuer <url> --client-id <id>      # log in, once
cams-cli hub play <user> <camera>       # ask the hub for one stream, as who logged in
cams-cli cam play <host[:port]>         # record a camera, with no hub
```

`<user>` is the agent's account: the DNS name of its certificate, as
[the link to the hub](#the-link-to-the-hub) says. `<camera>` is the identifier
the camera is registered under, which `cams-agent` logs as the `key` of each device it
adds, beside its `endpoint`; the `uuid` of a [configured camera](#configuration) sets it.
`hub play` reaches the hub at `127.0.0.1:6001`, the
operator's port, unless `--control` names another. The hub reaches an agent only through the control stream the
agent opened, so `hub play` fails until that stream is up.

`cam play` finds the camera at `<host[:port]>` by WS-Discovery, on every interface or on
the one `--interface` names, and records ten seconds of its stream; Ctrl-C ends it sooner.
The address is compared exactly with the one the camera advertises, which `cams-agent`
logs as the `endpoint`: usually the bare host, with a port only when the camera advertises
one. It needs `CAMS_ONVIF_PASSWORD`, and takes `CAMS_ONVIF_USER`, `admin` by default.

The flags of `cams-agent`: `--config`, `--user`, `--control`, `--media`, `--speed`, and
those of [the link to the hub](#the-link-to-the-hub): `--tls-ca`, `--tls-cert`,
`--tls-key`, `--tls-server-name` and `--insecure`.
`--speed` shortens the registration loop from five seconds to one, and the check loop --
every camera pinged, and a count logged -- from ten seconds to one. The first discovery
runs at start-up either way, and the rescan interval is unaffected.

### The link to the hub

The hub is reached through the proxy in front of it, over TLS 1.3, which has one port per
kind of caller: `:6000` for the agents, `:6001` for an operator. The proxy routes each call
by its service, so the agent dials one address for its registrations, its control stream
and its uploads, and `--media` is only for a hub without a proxy. Each of the two commands
proves who it is in its own way.

* **`cams-agent` presents a certificate**, `--tls-cert` and `--tls-key`, and refuses to
  start without one. Its one DNS name is the account the cameras are registered under: the
  proxy writes it into every call, over whatever the agent says, and the hub refuses a
  registration that names another. So `--user` can only repeat it, and a different one
  stops the agent at start-up. The certificate comes from whoever runs the hub; cams's
  sandbox mints one.
* **`cams-cli hub play` sends an access token**, the operator's, which
  [`hub login`](#logging-in) got for them. A token of another origin, a script's, is read
  from `--token-file` or `CAMS_HUB_TOKEN`, and never from a flag's value: a token on a
  command line is visible in `ps`. Without one the proxy answers `UNAUTHENTICATED`, and
  with a token whose roles do not allow it, `PERMISSION_DENIED`; `cams-cli` says which.
* **`--tls-ca`** is the authority the hub's certificate must chain to, the system's when
  it is not given, and **`--tls-server-name`** the name it must carry when that is not the
  endpoint's host. Every TLS setting is a path, so that no key travels through a flag.

**`--insecure`** is the other way, and the only one: cleartext, no certificate, no token,
for a hub with no proxy in front of it, such as cams-hub's processes run on their own. The
account is then whatever `--user` or the configuration says, `plop` by default, and
whoever can reach the hub can claim any; keep such a hub on this host. Its two planes are
then two processes: the agent uploads to `127.0.0.1:6001` unless `--media` says otherwise,
refuses one address for both, and `hub play` asks the control plane, `127.0.0.1:6000`. Both commands
refuse `--insecure` beside a TLS setting, and `cams-cli` beside a token.

What the hub decides about *which* camera a caller may reach is not built yet: see
[cams's TODO.md](https://github.com/ontavu/cams/blob/main/TODO.md#1-authentication-and-authorization).

### Logging in

`cams-cli hub login` logs the operator in at the identity provider whose tokens the hub's
proxy accepts, by the device flow of [RFC 8628](https://datatracker.ietf.org/doc/html/rfc8628):
it shows a page to open, in any browser on any machine, and a code to check there, then
waits until the login is confirmed. `--issuer` is the identity provider, `--client-id`
`cams-cli`'s client there -- whoever runs the hub says both -- and `--tls-ca` the authority
its certificate must chain to, the system's when it is not given. Once logged in,
`hub login` alone logs in again where the last login did. Where the login is to be kept is
checked before any code is shown, and a file there that is not a login is left alone.

The login is kept in `$XDG_STATE_HOME/cams/hub-login.json`, `~/.local/state/...` by
default, or wherever `--login-file` says, readable by its owner alone: the access token,
the refresh token, where to refresh them, and the authority itself rather than its path.
`hub play` sends that token when neither `--token-file` nor `CAMS_HUB_TOKEN` gives one --
or the token of the login `hub play --login-file` names -- and refreshes it first when it
is about to expire. An identity provider that cannot be reached leaves the token as it is,
sent while it lasts; one that refuses the refresh ends the login, and `hub play` then says
how to log in again. No token is ever printed. `hub play --insecure` reads no login, since
cleartext takes no token.

A `CAMS_HUB_TOKEN` left set is sent before the login: `hub login` says so when it is, and
a token the hub refuses is named, with what to do about it.

### The capture archive

`cams-cli cam play` writes `cams-capture-*.tar` in the temporary directory (`$TMPDIR`,
else `/tmp`) and logs its path. It is a GNU tar with one entry per frame, in arrival
order: `000001.t0.sdp`, `000002.t0.rtp`, `000003.t0.rtcp`... The number orders the
entries, `t<N>` is the media's position in the session description, from 0, and the
extension says what the entry holds: the session description the camera returned, or one
raw RTP or RTCP packet. The description itself is filed under `t0`, since it describes
every media.

## Configuration

Four places, and the later one wins: the compiled-in defaults, then `--config`,
then the environment, then the flags. Only the two ONVIF credentials come from
the environment — `CAMS_ONVIF_USER` and `CAMS_ONVIF_PASSWORD`, the same two names
`cams-cli` takes — because a password on a command line is visible in `ps` to
every user of the machine and lands in the shell history.

The file is JSON, and every field it omits keeps its default:

```json
{
  "tls": { "ca": "/etc/cams/agent/ca.pem",
           "cert": "/etc/cams/agent/agent.pem", "key": "/etc/cams/agent/agent.key" },
  "discover": ["!lo", "!docker.*", "!veth.*", "!br-.*", "en.*", "eth.*"],
  "control": { "address": "hub.example:6000" },
  "cameras": [ { "address": "192.168.1.64" } ]
}
```

| Field | Default | What it is |
|---|---|---|
| `user` | the certificate's | The account the cameras are registered under; `--user` overrides it. Over TLS it can only repeat the certificate's DNS name; under `--insecure` it defaults to `plop`. |
| `tls.ca` | the system's | The authority the hub's certificate must chain to; `--tls-ca` overrides it. |
| `tls.cert` | none | The agent's certificate, in PEM; `--tls-cert` overrides it. Required unless `--insecure`. |
| `tls.key` | none | Its private key, in PEM; `--tls-key` overrides it. |
| `tls.server_name` | the endpoints' host | The name the hub's certificate must carry; `--tls-server-name` overrides it. |
| `camera_user` | `admin` | The cameras' ONVIF user; `CAMS_ONVIF_USER` overrides it. |
| `camera_password` | none | Their ONVIF password; `CAMS_ONVIF_PASSWORD` overrides it, and is the better place for it. |
| `discover` | `["!lo", "!docker.*", ".*"]` | The interfaces discovery probes; see below. |
| `interfaces` | none | Interfaces probed whatever the patterns say. |
| `cameras` | none | The cameras discovery does not reach; see below. |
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
* `uuid` is the identifier the camera is registered under, the `<camera>` of
  `hub play`. Left out, the device is asked for its endpoint reference (`urn:uuid:...`),
  which is the identifier discovery would have reported; a camera that cannot answer that
  needs it set.
* `user` and `password` replace the agent's ONVIF credentials for that camera, each on
  its own.

## Licence

[AGPL-3.0](LICENSE), or any later version. The authors are listed in [AUTHORS](AUTHORS).

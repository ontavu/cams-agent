# The image of the LAN side: cams-agent and cams-agent-cli, and nothing else.
#
#   docker build -t cams-agent:local .
#   docker run --rm --network host -e CAMS_ONVIF_PASSWORD=... \
#       -v /etc/cams/agent:/etc/cams/agent:ro cams-agent:local \
#       cams-agent --control <hub>:6000 --tls-ca /etc/cams/agent/ca.pem \
#       --tls-cert /etc/cams/agent/agent.pem --tls-key /etc/cams/agent/agent.key
#
# It needs the host's network namespace to work at all. Discovery is
# WS-Discovery, sent per interface over multicast, and the agent enumerates the
# interfaces it can see: inside a bridge namespace that is one veth, and the
# probe never reaches the LAN. macvlan is the other answer, and the better one
# for a NAS or a router.

# The toolchain, the release .github/workflows/ci.yml pins too: the two move
# together. Then the distribution the runtime stage runs on.
ARG GO_VERSION=1.27.1
ARG UBUNTU_VERSION=26.04

#----------------------------------------------------------------------------#
# cams-api, empty: the agent is built against the release go.mod requires. A
# checkout given as a build context of this name replaces it, and the agent is
# built against that checkout instead, which is how a change of the contract is
# tried before it is a release:
#
#   docker build --build-context cams-api=../cams-api -t cams-agent:api .
#
# Through a go.work made in the build stage, as AGENTS.md says to work on both
# at once: go.mod is not touched, and nothing is replaced.
#
# The file below is how the build tells "no checkout" from a checkout it could
# not read -- a directory the daemon cannot see arrives empty, without an error.
# Only this stage has it, so a context that replaced the stage and holds no
# go.mod fails the build, rather than building the release in its place.

FROM scratch AS cams-api
COPY <<EOF /RELEASE
No checkout of cams-api: the agent is built against the release go.mod requires.
EOF

#----------------------------------------------------------------------------#

FROM golang:${GO_VERSION} AS build

WORKDIR /src

# The module graph first, so that a change to the sources does not download it
# again.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
COPY --from=cams-api / /cams-api/

# CGO_ENABLED=0 because nothing here imports "C": the binaries come out static,
# so the runtime stage needs no Go runtime, no libc matching and no toolchain.
# -buildvcs=false says what the context already guarantees: .dockerignore keeps
# .git out, so there is no revision to stamp. Without the flag the build works
# all the same; with it, a .git that reached the context could not change the
# binaries, nor fail the build on a repository git refuses to read.
RUN set -e \
 && if [ -f /cams-api/go.mod ]; then \
        echo "cams-api: the checkout given as a build context, not go.mod's"; \
        go work init . /cams-api; \
    elif [ ! -f /cams-api/RELEASE ]; then \
        echo "error: the cams-api build context holds no go.mod; is it a cams-api checkout, and can the daemon read it?" >&2; \
        exit 1; \
    fi \
 && CGO_ENABLED=0 GOFLAGS=-buildvcs=false go build -trimpath -o /out/ ./bin/...

#----------------------------------------------------------------------------#

FROM ubuntu:${UBUNTU_VERSION}

ENV DEBIAN_FRONTEND=noninteractive

# A fixed, unprivileged uid, so that a rule or a volume on the host can name it.
ARG CAMS_UID=10001

RUN set -ex \
 && apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && apt-get clean \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid ${CAMS_UID} cams \
 && useradd --uid ${CAMS_UID} --gid ${CAMS_UID} --no-create-home --shell /usr/sbin/nologin cams

COPY --from=build /out/cams-agent /out/cams-agent-cli /usr/local/bin/

# Checked here rather than discovered by a deployment.
RUN cams-agent --help > /dev/null && cams-agent-cli --help > /dev/null

USER cams
CMD ["cams-agent"]

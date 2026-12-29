# Copyright (c) 2022-2024 The authors (see the AUTHORS file)
#
# This program is free software: you can redistribute it and/or modify
# it under the terms of the GNU Affero General Public License as
# published by the Free Software Foundation, either version 3 of the
# License, or (at your option) any later version.
#
# This program is distributed in the hope that it will be useful,
# but WITHOUT ANY WARRANTY; without even the implied warranty of
# MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
# GNU Affero General Public License for more details.
#
# You should have received a copy of the GNU Affero General Public License
# along with this program.  If not, see <http://www.gnu.org/licenses/>.


"""The protocol, on a local socket: one connection is the sound of one camera.
README.md describes it."""

import ipaddress
import json
import logging
import os
import socket
import stat
import threading
import time
from collections import deque

import numpy as np

from .sound import Resampler

VERSION = 1

# What a greeting may take, in bytes and in seconds.
MAX_GREETING = 4096
GREETING_WITHIN = 5

# How long a refused connection has to hear why, in seconds.
REFUSED_WITHIN = 1

# How much sound may wait for the models, in seconds. Past it the oldest is
# dropped: a listener that is late says nothing useful.
MAX_BEHIND = 30

log = logging.getLogger("cams.listener")


def bind(where):
    """Opens the socket to serve on: "unix:" and a path, or a loopback address
    and a port. Nothing else, since what comes in is what people say at home."""
    if where.startswith("unix:"):
        path = where[len("unix:"):]
        if not path:
            raise ValueError("a socket without a path")
        # What a listener that was killed left behind, and nothing but that.
        try:
            if stat.S_ISSOCK(os.stat(path).st_mode):
                os.unlink(path)
        except FileNotFoundError:
            pass
        server = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        # Its group is how the agent, which runs under another user, reaches it.
        before = os.umask(0o117)
        try:
            server.bind(path)
        finally:
            os.umask(before)
    else:
        host, _, port = where.rpartition(":")
        address = ipaddress.ip_address(host.strip("[]"))
        if not address.is_loopback:
            raise ValueError(f"{where}: the sound does not leave the machine, so unix:<path> or a loopback address")
        server = socket.socket(socket.AF_INET6 if address.version == 6 else socket.AF_INET, socket.SOCK_STREAM)
        if os.name == "posix":
            server.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        server.bind((str(address), int(port)))
    server.listen()
    return server


def serve(server, pipeline_for, max_sessions=32):
    """Serves until the socket is closed. pipeline_for(words, language) makes the
    pipeline of one camera."""
    room = threading.BoundedSemaphore(max_sessions)
    while True:
        try:
            conn, _ = server.accept()
        except OSError:
            return
        if not room.acquire(blocking=False):
            why = f"{max_sessions} cameras are listened to already"
            threading.Thread(target=_refuse, args=(conn, why), daemon=True).start()
            continue

        def run(conn=conn):
            try:
                with conn:
                    _session(conn, pipeline_for)
            except (OSError, ValueError) as err:
                log.info("session ended: %s", err)
            except Exception as err:
                # Its kind alone: for all that is known of what a model raises,
                # its message could hold what was said.
                log.error("session failed: %s", type(err).__name__)
            finally:
                room.release()

        threading.Thread(target=run, daemon=True).start()


def _refuse(conn, why):
    """Says why not, and closes. What the other end still sends is read for a
    moment first: closed on unread bytes, a connection is reset, and the reason
    is lost with it."""
    try:
        with conn:
            _say(conn, {"error": why})
            conn.shutdown(socket.SHUT_WR)
            until = time.monotonic() + REFUSED_WITHIN
            while (left := until - time.monotonic()) > 0:
                conn.settimeout(left)
                if not conn.recv(16384):
                    return
    except OSError:
        pass


def _say(conn, what):
    conn.sendall(json.dumps(what, ensure_ascii=False, separators=(",", ":")).encode() + b"\n")


def _greeting(conn):
    """Reads the first line, and what of the sound came with it."""
    conn.settimeout(GREETING_WITHIN)
    got = b""
    while b"\n" not in got:
        piece = conn.recv(4096)
        if not piece:
            raise ValueError("no greeting")
        got += piece
        if len(got) > MAX_GREETING and b"\n" not in got[:MAX_GREETING]:
            raise ValueError("a greeting that does not end")
    conn.settimeout(None)
    line, _, rest = got.partition(b"\n")
    return json.loads(line), rest


class _Waiting:
    """The sound that came in and that no model has seen yet. What does not fit
    is dropped, the oldest first."""

    def __init__(self, room):
        self.room = room
        self.pieces = deque()
        self.held = 0
        self.place = 0  # of the first sample held, among all that were sent
        self.over = False
        self.changed = threading.Condition()

    def read(self, conn, rest):
        """Fills it from a connection, until the other end closes."""
        try:
            while True:
                whole = len(rest) // 2 * 2
                if whole:
                    self._add(np.frombuffer(rest[:whole], dtype="<i2"))
                piece = conn.recv(16384)
                if not piece:
                    return
                rest = rest[whole:] + piece
        except OSError:
            pass
        finally:
            with self.changed:
                self.over = True
                self.changed.notify()

    def _add(self, samples):
        with self.changed:
            self.pieces.append(samples)
            self.held += len(samples)
            while self.held > self.room:
                dropped = len(self.pieces.popleft())
                self.held -= dropped
                self.place += dropped
            self.changed.notify()

    def take(self, most):
        """Waits for sound, and gives where it is in what was sent and up to
        most samples of it, or None once there will be no more."""
        with self.changed:
            while not self.pieces and not self.over:
                self.changed.wait()
            place, taken, count = self.place, [], 0
            while self.pieces and count < most:
                taken.append(self.pieces.popleft())
                count += len(taken[-1])
            self.held -= count
            self.place += count
        return place, np.concatenate(taken) if taken else None


def _session(conn, pipeline_for):
    try:
        hello, rest = _greeting(conn)
        if not isinstance(hello, dict) or hello.get("version") != VERSION:
            raise ValueError(f"version {VERSION} is spoken here")
        rate = hello.get("rate")
        if not isinstance(rate, int):
            raise ValueError("a rate is needed")
        words, language = hello.get("words") is True, str(hello.get("language") or "")
        resampler, pipeline = Resampler(rate), pipeline_for(words, language)
    except ValueError as err:
        _refuse(conn, str(err))
        raise
    _say(conn, {"ready": True})
    log.info("a camera is listened to: %d samples a second, words %s", rate, words)

    waiting = _Waiting(MAX_BEHIND * rate)
    threading.Thread(target=waiting.read, args=(conn, rest), daemon=True).start()
    began = 0  # where the pipeline's sound begins, in what was sent
    expected = 0

    def tell(all_heard):
        for heard in all_heard:
            line = heard.line()
            line["at_ms"] += began * 1000 // rate
            _say(conn, line)

    while True:
        place, samples = waiting.take(rate)
        if samples is None:
            tell(pipeline.finish())
            return
        if place != expected:
            # A pipeline knows no holes: what it held is told, and another one
            # goes on from here.
            log.warning("late: %.1f s of sound were not listened to", (place - expected) / rate)
            tell(pipeline.finish())
            resampler, pipeline, began = Resampler(rate), pipeline_for(words, language), place
        expected = place + len(samples)
        tell(pipeline.push(resampler.push(samples.astype(np.float32) / 32768)))

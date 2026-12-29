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


import json
import socket
import tempfile
import threading
import time
import unittest
from pathlib import Path
from unittest import mock

import numpy as np

from cams_listener import server
from cams_listener.pipeline import Heard
from cams_listener.sound import RATE


class Echo:
    """A pipeline that hears one knock in each second of sound."""

    def __init__(self, words, language, slow=0):
        self.words, self.language, self.slow = words, language, slow
        self.got = self.told = 0

    def push(self, samples):
        time.sleep(self.slow)
        self.got += len(samples)
        out = []
        while (self.told + 1) * RATE <= self.got + 100:
            text = "Été" if self.words else ""
            out.append(Heard(self.told * RATE, RATE, 90, 80, "" if text else "KNOCK", text, self.language))
            self.told += 1
        return out

    def finish(self):
        return []


class TestServer(unittest.TestCase):
    def serve(self, pipeline=Echo, **options):
        s = server.bind("127.0.0.1:0")
        t = threading.Thread(target=server.serve, args=(s, pipeline), kwargs=options, daemon=True)
        t.start()
        self.addCleanup(s.close)
        return s.getsockname()

    def connect(self, where, hello):
        c = socket.create_connection(where, timeout=10)
        self.addCleanup(c.close)
        c.sendall((hello if isinstance(hello, str) else json.dumps(hello)).encode() + b"\n")
        return c, c.makefile("rb")

    def test_a_session(self):
        where = self.serve()
        for words in (False, True):
            c, lines = self.connect(where, {"version": 1, "rate": 8000, "words": words, "language": "fr"})
            self.assertEqual(json.loads(lines.readline()), {"ready": True})
            sound = np.zeros(8000 * 3 + 200, dtype="<i2").tobytes()
            # Cut in the middle of a sample.
            c.sendall(sound[:777])
            c.sendall(sound[777:])
            for i in range(3):
                line = json.loads(lines.readline())
                self.assertEqual((line["at_ms"], line["duration_ms"]), (i * 1000, 1000))
                self.assertEqual((line.get("noise"), line.get("text")), (None, "Été") if words else ("KNOCK", None))
            c.shutdown(socket.SHUT_WR)
            self.assertEqual(lines.readline(), b"")

    def test_sound_that_comes_with_the_greeting(self):
        c = socket.create_connection(self.serve(), timeout=10)
        self.addCleanup(c.close)
        c.sendall(b'{"version":1,"rate":16000}\n' + bytes(2 * RATE + 400))
        lines = c.makefile("rb")
        self.assertEqual(json.loads(lines.readline()), {"ready": True})
        self.assertEqual(json.loads(lines.readline())["noise"], "KNOCK")

    def test_refused(self):
        where = self.serve()
        for hello in ({"version": 2, "rate": 8000}, {"version": 1}, {"version": 1, "rate": 3}, "[]", "hello", "x" * 5000):
            _, lines = self.connect(where, hello)
            answer = lines.readline()
            self.assertIn("error", json.loads(answer), hello)

    def test_no_more_than_it_can(self):
        where = self.serve(max_sessions=1)
        first, lines = self.connect(where, {"version": 1, "rate": 8000})
        self.assertEqual(json.loads(lines.readline()), {"ready": True})
        self.assertIn("error", json.loads(self.connect(where, {"version": 1, "rate": 8000})[1].readline()))
        lines.close()
        first.close()
        for _ in range(100):
            if "ready" in json.loads(self.connect(where, {"version": 1, "rate": 8000})[1].readline()):
                return
            time.sleep(0.02)
        self.fail("a session that ended keeps its place")

    def test_what_is_late_is_dropped_and_the_rest_is_on_time(self):
        with mock.patch.object(server, "MAX_BEHIND", 3), self.assertLogs("cams.listener", "WARNING") as logs:
            where = self.serve(lambda words, language: Echo(words, language, slow=0.2))
            c, lines = self.connect(where, {"version": 1, "rate": 8000})
            lines.readline()
            for _ in range(20):
                c.sendall(np.zeros(8000, dtype="<i2").tobytes())
            c.shutdown(socket.SHUT_WR)
            told = [json.loads(line)["at_ms"] for line in lines]
        self.assertEqual(told, sorted(set(told)))
        self.assertLess(len(told), 20, told)
        self.assertEqual(told[0], 0)
        self.assertEqual(told[-1], 19000, "the end is there, and at its place")
        self.assertIn("late", logs.output[0])

    def test_this_machine_alone(self):
        for where in ("0.0.0.0:7070", "192.168.1.20:7070", "[::]:7070", "localhost:7070", "7070", "unix:", ""):
            with self.assertRaises(ValueError, msg=where):
                server.bind(where)

    @unittest.skipUnless(hasattr(socket, "AF_UNIX") and hasattr(server.os, "getuid"), "no such sockets here")
    def test_a_socket_of_the_system(self):
        with tempfile.TemporaryDirectory() as d:
            path = Path(d, "listener.sock")
            for _ in range(2):  # the second finds what the first left
                s = server.bind(f"unix:{path}")
                self.assertEqual(path.stat().st_mode & 0o777, 0o660)
                s.close()
            kept = Path(d, "file")
            kept.write_text("not a socket")
            with self.assertRaises(OSError):
                server.bind(f"unix:{kept}")
            self.assertEqual(kept.read_text(), "not a socket")

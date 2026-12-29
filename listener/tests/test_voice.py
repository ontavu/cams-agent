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
import unittest
from collections import deque
from types import SimpleNamespace
from unittest import mock

import numpy as np

from cams_listener import voice
from cams_listener.sound import RATE
from cams_listener.voice import AFTER, BEFORE, HISS, WINDOW, Voice

from .test_sound import hiss, tone


class Detector:
    """Finds a voice wherever it is loud, and hands it over once it has been over
    for 0.6 s, as the real one does."""

    made = 0

    def __init__(self):
        Detector.made += 1
        self.at, self.given, self.said, self.start, self.found = 0, [], [], 0, deque()
        self.quiet = 0

    def accept_waveform(self, samples):
        assert len(samples) == WINDOW
        self.given.append(samples)
        if np.abs(samples).max() > 0.05:
            self.start = self.start if self.said else self.at
            self.said.append(samples)
            self.quiet = 0
        elif self.said:
            self.quiet += WINDOW
            if self.quiet > 0.6 * RATE:
                self.flush()
        self.at += len(samples)

    def flush(self):
        if self.said:
            self.found.append(SimpleNamespace(start=self.start, samples=np.concatenate(self.said).tolist()))
        self.said = []

    def is_speech_detected(self):
        return bool(self.said)

    def empty(self):
        return not self.found

    @property
    def front(self):
        return self.found[0]

    def pop(self):
        self.found.popleft()


def run(v, sound, piece=1000):
    out = []
    for i in range(0, len(sound), piece):
        out += v.push(sound[i: i + piece])
    return out + v.finish()


class TestVoice(unittest.TestCase):
    def test_the_sound_itself_with_a_little_more_around(self):
        sound = hiss(20, 0.001)
        for at in (4, 11):
            sound[at * RATE: (at + 2) * RATE] += tone(300, 2)
        sound[5 * RATE: 5 * RATE + 700] = 0  # a hole
        found = run(Voice(Detector), sound)
        self.assertEqual(len(found), 2)
        for (start, samples), at in zip(found, (4, 11)):
            np.testing.assert_array_equal(samples, sound[start: start + len(samples)])
            self.assertAlmostEqual(start, at * RATE - BEFORE, delta=2 * WINDOW)
            self.assertAlmostEqual(start + len(samples), (at + 2) * RATE + AFTER, delta=2 * WINDOW)

    def test_the_detector_hears_a_hiss_where_a_camera_has_nothing(self):
        v = Voice(Detector)
        run(v, np.zeros(9 * RATE, dtype=np.float32))
        given = np.concatenate(v.detector.given)
        self.assertAlmostEqual(20 * np.log10(given.std()), -60, delta=0.5)
        spectrum = np.abs(np.fft.rfft(given)) ** 2
        self.assertLess(spectrum[: len(spectrum) * 45 // 100].sum(), 0.001 * spectrum.sum())
        self.assertEqual(len(HISS) % WINDOW, 0)

    def test_a_weak_microphone_is_made_louder_for_the_detector_alone(self):
        sound = hiss(20, 0.0002)
        sound[9 * RATE: 11 * RATE] += tone(300, 2, loud=0.01)
        v = Voice(Detector)
        found = run(v, sound)
        self.assertEqual(len(found), 1)
        start, samples = found[0]
        np.testing.assert_array_equal(samples, sound[start: start + len(samples)])
        self.assertAlmostEqual(v.gain, 10, delta=0.1, msg="no more than from the quietest background there is")

        v = Voice(Detector)
        run(v, hiss(20, 0.01))
        self.assertEqual(v.gain, 1, "a loud place is left as it is")

    def test_a_voice_from_the_first_sample_to_the_last(self):
        found = run(Voice(Detector), tone(300, 3))
        self.assertEqual([start for start, _ in found], [0])
        self.assertGreaterEqual(len(found[0][1]), 3 * RATE - WINDOW)

    def test_what_it_holds_is_bounded(self):
        v = Voice(Detector)
        run(v, hiss(60, 0.001))
        self.assertLess(len(v.held), 21 * RATE)

    def test_the_detector_is_made_anew_and_the_time_goes_on(self):
        sound = hiss(40, 0.001)
        for at in (3, 9.5, 21, 33):
            i = int(at * RATE)
            sound[i: i + RATE] += tone(300, 1)
        whole = run(Voice(Detector), sound)
        with mock.patch.object(voice, "RENEWED_AFTER", 10 * RATE):
            before = Detector.made
            cut = run(Voice(Detector), sound)
            self.assertEqual(Detector.made - before, 4)
        self.assertEqual([(s, len(p)) for s, p in cut], [(s, len(p)) for s, p in whole])

        # Somebody who never stops is cut rather than waited for.
        with mock.patch.multiple(voice, RENEWED_AFTER=2 * RATE, RENEWED_BY=5 * RATE):
            before = Detector.made
            run(Voice(Detector), tone(300, 12))
            self.assertEqual(Detector.made - before, 3)

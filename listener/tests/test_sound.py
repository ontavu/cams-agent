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

import numpy as np

from cams_listener.sound import FLOOR_DB, FRAME, RATE, Background, Resampler, loudness, quality


def tone(hertz, seconds, rate=RATE, loud=0.3):
    return (loud * np.sin(2 * np.pi * hertz * np.arange(int(seconds * rate)) / rate)).astype(np.float32)


def hiss(seconds, loud, seed=1):
    return np.random.default_rng(seed).normal(0, loud, int(seconds * RATE)).astype(np.float32)


class TestResampler(unittest.TestCase):
    def test_a_tone_stays_what_it_was(self):
        for rate in (8000, 11025, 16000, 22050, 44100, 48000):
            with self.subTest(rate=rate):
                out = Resampler(rate).push(tone(440, 2, rate))
                self.assertLess(abs(len(out) - 2 * RATE), 70)
                want = tone(440, 2)[: len(out)]
                self.assertLess(np.abs(out - want)[200:-200].max(), 0.01)

    def test_however_it_is_cut(self):
        sound = hiss(1, 0.1)[:44100 // 2]
        whole = Resampler(44100).push(sound)
        cut = Resampler(44100)
        at, pieces = 0, []
        for n in np.random.default_rng(2).integers(1, 700, 200):
            pieces.append(cut.push(sound[at: at + n]))
            at += n
        pieces = np.concatenate(pieces)
        np.testing.assert_allclose(pieces, whole[: len(pieces)], atol=1e-6)
        self.assertEqual(len(pieces), len(whole))

    def test_what_is_too_high_does_not_fold_back(self):
        out = Resampler(48000).push(tone(11000, 1, 48000))
        self.assertLess(np.abs(out[200:]).max(), 0.01)

    def test_a_rate_nobody_records_at(self):
        for rate in (0, -8000, 100, 10**9):
            with self.assertRaises(ValueError):
                Resampler(rate)


class TestQuality(unittest.TestCase):
    def test_background(self):
        b = Background()
        self.assertEqual(b.level, FLOOR_DB)
        b.push(loudness(hiss(10, 0.01)))
        self.assertAlmostEqual(b.level, -40, delta=1)
        b.push(loudness(tone(440, 5)))
        self.assertAlmostEqual(b.level, -40, delta=1, msg="a noise of 5 s is not the background")
        b.push(loudness(tone(440, 40)))
        self.assertGreater(b.level, -15, "one of 40 s is")

    def test_from_the_clear_to_the_worthless(self):
        said = tone(300, 1)
        clear = quality(said, -60)
        self.assertEqual(clear, 100)
        far = quality(said * 0.02, -60)
        self.assertTrue(20 < far < 60, far)
        self.assertEqual(quality(said, -10), 0)
        self.assertEqual(quality(said[: FRAME - 1], -60), 0)

        too_loud = np.clip(said * 10, -1, 1)
        self.assertLess(quality(too_loud, -60), 40)

        holed = said.copy()
        holed[RATE // 4: RATE // 2] = 0
        self.assertTrue(40 <= quality(holed, -60) <= 60)

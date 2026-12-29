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

from cams_listener import noises
from cams_listener.pipeline import Heard, Pipeline, certainty
from cams_listener.sound import RATE

from .test_sound import hiss, tone

QUIET = 0.001


class Tagger:
    """Hears in a piece of sound the class of the tone that is in it."""

    def __init__(self, sure=0.9, **classes):
        self.sure = sure
        self.asked = 0

    def __call__(self, samples):
        self.asked += 1
        heights = np.abs(np.fft.rfft(samples)) / len(samples) * 2
        out = {}
        for hertz, name in ((1000, "Shatter"), (2000, "Smoke detector, smoke alarm"), (3000, "Speech")):
            at = hertz * len(samples) // RATE
            height = heights[at - 3: at + 4].max()
            if height > 0.01:
                out[name] = min(self.sure, float(height) * 4)
        return out


def place(seconds, *sounds):
    """A quiet place in which these sounds are heard, each at its time."""
    out = hiss(seconds, QUIET)
    for at, sound in sounds:
        at = int(at * RATE)
        out[at: at + len(sound)] += sound
    return out


def run(pipeline, sound, piece=RATE // 10):
    out = []
    for i in range(0, len(sound), piece):
        out += [(i + piece, h) for h in pipeline.push(sound[i: i + piece])]
    return out + [(len(sound), h) for h in pipeline.finish()]


class TestNoises(unittest.TestCase):
    def test_a_quiet_place_costs_nothing(self):
        tagger = Tagger()
        self.assertEqual(run(Pipeline(tag=tagger), place(60)), [])
        self.assertLess(tagger.asked, 3)

    def test_glass_is_told_once_where_it_broke(self):
        for at in (5.0, 5.4, 5.9, 6.3):
            with self.subTest(at=at):
                told = run(Pipeline(tag=Tagger()), place(20, (at, tone(1000, 0.6))))
                self.assertEqual([h.noise for _, h in told], ["GLASS_BREAK"])
                when, heard = told[0]
                self.assertAlmostEqual(heard.start / RATE, at, delta=0.05)
                self.assertAlmostEqual(heard.length / RATE, 0.6, delta=0.1)
                self.assertLessEqual(when / RATE - at, 3.2, "told soon")
                self.assertGreater(heard.quality, 90)
                self.assertGreater(heard.confidence, 30)

    def test_an_alarm_that_goes_on_is_told_again(self):
        told = run(Pipeline(tag=Tagger()), place(90, (10, tone(2000, 60))))
        self.assertEqual({h.noise for _, h in told}, {"ALARM"})
        self.assertIn(len(told), (3, 4))

    def test_twice_is_two(self):
        told = run(Pipeline(tag=Tagger()), place(40, (5, tone(1000, 0.5)), (30, tone(1000, 0.5))))
        self.assertEqual([round(h.start / RATE) for _, h in told], [5, 30])
        # A few seconds apart, it is the same window that breaks.
        told = run(Pipeline(tag=Tagger()), place(40, (5, tone(1000, 0.5)), (9, tone(1000, 0.5))))
        self.assertEqual(len(told), 1)

    def test_what_has_no_name_or_is_not_sure_is_not_told(self):
        self.assertEqual(run(Pipeline(tag=Tagger()), place(20, (5, tone(3000, 1)))), [])
        self.assertEqual(run(Pipeline(tag=Tagger(sure=0.2)), place(20, (5, tone(1000, 1)))), [])

    def test_the_last_second_is_told_at_the_end(self):
        told = run(Pipeline(tag=Tagger()), place(12, (11, tone(1000, 0.9))))
        self.assertEqual([h.noise for _, h in told], ["GLASS_BREAK"])

    def test_what_it_holds_is_bounded(self):
        p = Pipeline(tag=Tagger())
        run(p, place(120, (5, tone(1000, 100))))
        self.assertLess(len(p.held), 4 * RATE)

    def test_names(self):
        self.assertEqual(noises.name({"Siren": 0.8}), {"ALARM": 0.8})
        self.assertEqual(noises.name({"Siren": 0.8, "Ambulance (siren)": 0.9}), {})
        self.assertEqual(noises.name({"Bark": 0.5, "Knock": 0.4, "Speech": 0.9}), {"DOG_BARK": 0.5, "KNOCK": 0.4})
        self.assertEqual(len({n.name for n in noises.NOISES}), 9)


class Voice:
    """Somebody speaks wherever it is loud, in pieces of 100 ms."""

    def __init__(self):
        self.at, self.start, self.said = 0, 0, []

    def push(self, samples):
        out = []
        for i in range(0, len(samples), RATE // 10):
            piece = samples[i: i + RATE // 10]
            if np.abs(piece).max() > 0.05:
                self.start = self.start if self.said else self.at
                self.said.append(piece)
            else:
                out += self.finish()
            self.at += len(piece)
        return out

    def finish(self):
        said, self.said = self.said, []
        return [(self.start, np.concatenate(said))] if said else []


class TestWords(unittest.TestCase):
    def pipeline(self, *answers):
        answers = iter(answers)
        return Pipeline(tag=lambda _: {"Speech": 0.8}, voice=Voice(), transcribe=lambda _: next(answers), language="fr")

    def test_words(self):
        p = self.pipeline((" Qui est  là ?", [0.9, 0.9, 0.4]), (" .", [0.1]), ("Moi", [1.0]))
        told = run(p, place(20, (3, tone(300, 1)), (8, tone(300, 0.5)), (19.5, tone(300, 0.5, loud=0.06))))
        self.assertEqual([h.text for _, h in told], ["Qui est là ?", "Moi"])
        who, me = told[0][1], told[1][1]
        self.assertAlmostEqual(who.start / RATE, 3, delta=0.11)
        self.assertEqual(who.confidence, 69)
        self.assertEqual((who.quality, who.language, me.confidence), (100, "fr", 100))
        self.assertLess(me.quality, who.quality + 1)

    def test_what_is_not_a_voice_is_not_transcribed(self):
        def transcribe(_):
            self.fail("words were looked for in a bark")

        p = Pipeline(tag=lambda _: {"Honk": 0.4, "Speech": 0.1}, voice=Voice(), transcribe=transcribe)
        self.assertEqual(run(p, place(10, (3, tone(300, 1)))), [])

    def test_spoken(self):
        for classes, want in (
            ({}, False),
            ({"Speech": 0.1}, True),
            ({"Speech": 0.12, "Siren": 0.5}, False),
            ({"Speech": 0.3, "Music": 0.8}, True),
            ({"Shout": 0.5, "Speech": 0.1}, True),
            ({"Screaming": 0.9}, False),
        ):
            self.assertEqual(noises.spoken(classes), want, classes)

    def test_certainty(self):
        self.assertEqual(certainty([]), 0)
        self.assertEqual(certainty([1.0, 1.0]), 100)
        self.assertEqual(certainty([1.0, 0.0]), 0)
        self.assertLess(certainty([0.99, 0.99, 0.2]), 60)

    def test_lines(self):
        noise = Heard(start=RATE * 3 // 2, length=RATE // 4, confidence=91, quality=64, noise="KNOCK")
        self.assertEqual(noise.line(), {"at_ms": 1500, "duration_ms": 250, "confidence": 91, "quality": 64, "noise": "KNOCK"})
        self.assertEqual(Heard(0, 0, 1, 2, text="Oui", language="fr").line()["text"], "Oui")

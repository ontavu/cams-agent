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

"""Where somebody speaks, in the sound of one camera."""

import numpy as np

from .sound import FRAME, RATE, Background, loudness

# What the detector reads at once, in samples.
WINDOW = 512

# The longest a sentence may be, in seconds, before it is cut.
LONGEST_SENTENCE = 15

# How much is taken before and after what the detector found, in samples: it
# finds a voice once it is there, and the first word is short.
BEFORE = RATE * 3 // 10
AFTER = RATE // 5

# What the detector is given is made louder until the background is this loud, in
# dB, and never quieter: it finds nobody in the sound of a camera whose microphone
# is far or weak. The background is what it goes by, since that is there before
# anybody speaks.
BACKGROUND_DB = -50.0

# The detector counts samples on 32 bits, which 37 hours of sound fill. It is
# made anew at the first silence past an hour, and past a day whatever is said.
RENEWED_AFTER = 3600 * RATE
RENEWED_BY = 24 * 3600 * RATE


def _hiss():
    """Four seconds of hiss above 4 kHz, at -60 dB, that can be put end to end.

    A camera's sound is sampled at 8 kHz, and brought to 16 it holds nothing at
    all above 4. Silero was not taught on that: with a little noise behind a
    voice, it finds no voice any more, where a hiss nobody would hear has it find
    them all.
    """
    n = 4 * RATE
    noise = np.fft.rfft(np.random.default_rng(0).normal(0, 1, n))
    noise[: n // 4] = 0
    noise = np.fft.irfft(noise, n)
    return (noise / noise.std() * 1e-3).astype(np.float32)


HISS = _hiss()


class Voice:
    """detector() makes a detector of sherpa-onnx, of what is kept for the
    longest sentence at least."""

    def __init__(self, detector):
        self.make = detector
        self.detector = detector()
        self.began = 0  # where its sound begins, in the sound of the camera
        self.fed = 0  # up to where it was given it
        self.held = np.zeros(0, dtype=np.float32)
        self.start = 0  # the place of held[0]
        self.background = Background()
        self.measured = 0  # up to where it is known
        self.gain = 1.0

    def push(self, samples):
        """Takes in more sound, and gives each piece in which somebody spoke, as
        its place and its samples."""
        self.held = np.concatenate([self.held, samples])
        out = []
        while self.start + len(self.held) - self.fed >= WINDOW:
            at = self.fed - self.start
            hiss = self.fed % len(HISS)
            louder = np.clip(self.held[at: at + WINDOW] * self.gain, -1, 1)
            self.detector.accept_waveform((louder + HISS[hiss: hiss + WINDOW]).astype(np.float32))
            self.fed += WINDOW
            self._measure()
            out += self._spoken()
        spent = self.fed - self.began
        if spent >= RENEWED_BY or spent >= RENEWED_AFTER and not self.detector.is_speech_detected():
            out += self.finish()
            self.detector, self.began = self.make(), self.fed
        # What a sentence under way may still need.
        keep = self.fed - (LONGEST_SENTENCE + 5) * RATE
        if keep > self.start:
            self.held = self.held[keep - self.start:]
            self.start = keep
        return out

    def _measure(self):
        """Once a second, how much louder the detector has to be given it."""
        if self.fed - self.measured < RATE:
            return
        at, frames = self.measured - self.start, (self.fed - self.measured) // FRAME
        self.background.push(loudness(self.held[at: at + frames * FRAME]))
        self.measured += frames * FRAME
        self.gain = max(1.0, 10 ** ((BACKGROUND_DB - self.background.level) / 20))

    def finish(self):
        self.detector.flush()
        return self._spoken()

    def _spoken(self):
        out = []
        while not self.detector.empty():
            piece = self.detector.front
            start, length = self.began + piece.start, len(piece.samples)
            self.detector.pop()
            # Of the sound itself, and not of what the detector was given.
            first = max(start - BEFORE, self.start)
            out.append((first, self.held[first - self.start: start + length + AFTER - self.start]))
        return out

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


"""What is known of a sound without any model: its rate, its loudness, and what
it was worth."""

import numpy as np

# The rate every model here was trained at.
RATE = 16000

# One frame of loudness, in samples: 20 ms.
FRAME = RATE // 50

# The quietest background there is taken to be, so that a microphone that sends
# pure silence between two sounds does not make a whisper stand out by 90 dB.
FLOOR_DB = -70.0

# How far a sound stands out from the background when it is worth 100.
CLEAR_DB = 25.0


class Resampler:
    """Brings a stream of samples to RATE, piece by piece, by a windowed sinc.

    What comes out does not depend on how the stream was cut into pieces.
    """

    TAPS = 32  # on each side

    def __init__(self, rate):
        if not 4000 <= rate <= 192000:
            raise ValueError(f"{rate} samples a second")
        self.rate = rate
        # Below the lower of the two halves, so that nothing folds back.
        self.cutoff = min(1.0, RATE / rate) * 0.95
        self.held = np.zeros(self.TAPS, dtype=np.float32)
        self.first = -self.TAPS  # the place of held[0] in the stream
        self.done = 0  # how many samples came out

    def push(self, samples):
        if self.rate == RATE:
            return samples
        self.held = np.concatenate([self.held, samples])
        end = self.first + len(self.held)
        # Every output whose taps are all there.
        last = ((end - self.TAPS) * RATE - 1) // self.rate
        n = np.arange(self.done, max(self.done, last + 1), dtype=np.int64)
        if len(n) == 0:
            return np.zeros(0, dtype=np.float32)
        whole, part = np.divmod(n * self.rate, RATE)
        offsets = np.arange(-self.TAPS + 1, self.TAPS + 1)
        x = offsets[None, :] - (part / RATE)[:, None]
        window = 0.5 + 0.5 * np.cos(np.pi * np.clip(x / self.TAPS, -1, 1))
        kernel = self.cutoff * np.sinc(self.cutoff * x) * window
        kernel /= kernel.sum(axis=1, keepdims=True)
        out = (self.held[(whole - self.first)[:, None] + offsets[None, :]] * kernel).sum(axis=1)
        self.done = int(n[-1]) + 1
        keep = self.done * self.rate // RATE - self.TAPS + 1
        if keep > self.first:
            self.held = self.held[keep - self.first:]
            self.first = keep
        return out.astype(np.float32)


def loudness(samples):
    """The loudness of each whole frame, in dB below the loudest there can be."""
    frames = samples[: len(samples) // FRAME * FRAME].reshape(-1, FRAME)
    power = np.mean(frames.astype(np.float64) ** 2, axis=1)
    return 10 * np.log10(np.maximum(power, 1e-12))


class Background:
    """How loud a place is when nothing happens in it: the level that nine frames
    in ten of the last half minute are above."""

    KEPT = 30 * 50

    def __init__(self):
        self.frames = np.zeros(0)

    def push(self, frames):
        self.frames = np.concatenate([self.frames, frames])[-self.KEPT:]

    @property
    def level(self):
        if len(self.frames) == 0:
            return FLOOR_DB
        return max(FLOOR_DB, float(np.percentile(self.frames, 10)))


def quality(samples, background):
    """What a sound was worth, from 0 to 100, whatever it is of.

    Three things take from it: not standing out from the background, being
    louder than the microphone could take, and holes, which are what was lost on
    the way or what the camera cut out itself.
    """
    if len(samples) < FRAME:
        return 0
    frames = loudness(samples)
    # Its louder half: a word has silences in it.
    stands_out = float(np.percentile(frames, 75)) - background
    worth = np.clip(stands_out / CLEAR_DB, 0, 1)
    clipped = float(np.mean(np.abs(samples) >= 0.985))
    worth *= 1 - 0.7 * min(1.0, clipped / 0.05)
    holes = float(np.mean(np.all(samples[: len(frames) * FRAME].reshape(-1, FRAME) == 0, axis=1)))
    worth *= max(0.0, 1 - 2 * holes)
    return int(round(100 * worth))

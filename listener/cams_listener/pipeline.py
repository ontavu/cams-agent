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

"""From the sound of one camera to what is heard in it.

Nothing here knows which models do it: they are handed in, which is also how the
tests do without them.
"""

import math
from dataclasses import dataclass, field

import numpy as np

from . import noises
from .sound import FLOOR_DB, FRAME, RATE, Background, loudness, quality

# A noise is looked for in this much sound, every so often.
WINDOW = 2 * RATE
HOP = RATE

# How far a frame stands out from the background to be worth asking a model
# about, in dB. Most places are quiet most of the time, and cost nothing then.
LOUD_DB = 8.0

# A noise the model is less sure of than this is not told at all.
NOISE_FROM = 0.3

# A noise that goes on is told again this often, in seconds, and one that was
# not heard for as long as the second is another one when it comes back: a dog
# barks all evening, and each bark is not news.
AGAIN_AFTER = 20
OVER_AFTER = 10


@dataclass
class Heard:
    """One thing that was heard, at a place in the sound, in samples of RATE."""

    start: int
    length: int
    confidence: int
    quality: int
    noise: str = ""
    text: str = ""
    language: str = ""

    def line(self):
        out = {
            "at_ms": self.start * 1000 // RATE,
            "duration_ms": self.length * 1000 // RATE,
            "confidence": self.confidence,
            "quality": self.quality,
        }
        if self.text:
            out |= {"text": self.text, "language": self.language}
        else:
            out["noise"] = self.noise
        return out


@dataclass
class _Noise:
    """A noise under way."""

    told: int  # where it was last told
    last: int  # where it was last heard


@dataclass
class Pipeline:
    """The sound of one camera.

    tag(samples) gives the classes of a piece of sound, as {class: probability}.
    voice, when words are wanted, is fed samples and gives back the pieces in
    which somebody speaks, as (start, samples); transcribe(samples) then gives
    the text and the probability of each of its tokens.
    """

    tag: object
    voice: object = None
    transcribe: object = None
    language: str = ""

    background: Background = field(default_factory=Background)

    def __post_init__(self):
        self.held = np.zeros(0, dtype=np.float32)
        self.start = 0  # the place of held[0]
        self.next = WINDOW  # where the next window ends
        self.measured = 0  # up to where the loudness is known
        self.going = {}  # the noises under way, by name
        self.found = {}  # what the window before found, not told yet

    def push(self, samples):
        """Takes in more sound, and gives what is heard in it."""
        self.held = np.concatenate([self.held, samples])
        end = self.start + len(self.held)
        out = []
        while self.next <= end:
            out += self._window(self.next)
            self.next += HOP
        if self.voice is not None:
            for start, spoken in self.voice.push(samples):
                heard = self._words(start, spoken)
                if heard is not None:
                    out.append(heard)
        # The next window and what is not measured yet are all that is needed.
        keep = min(self.next - WINDOW, self.measured)
        if keep > self.start:
            self.held = self.held[keep - self.start:]
            self.start = keep
        return out

    def finish(self):
        """What is still held back at the end of the sound."""
        out = [h for h in self.found.values()]
        self.found = {}
        if self.voice is not None:
            out += [h for h in (self._words(*piece) for piece in self.voice.finish()) if h is not None]
        return out

    def _window(self, end):
        samples = self.held[end - WINDOW - self.start: end - self.start]
        frames = loudness(samples)
        level = self.background.level if self.measured else max(FLOOR_DB, float(np.percentile(frames, 10)))
        loud = np.flatnonzero(frames > level + LOUD_DB)
        fresh = end - self.measured
        self.background.push(frames[-(fresh // FRAME):])
        self.measured = end

        named = {}
        # A noise under way is asked about even once it is the background: an
        # alarm that rings for a minute is one all along.
        if len(loud) or self.going:
            named = {n: p for n, p in noises.name(self.tag(samples)).items() if p >= NOISE_FROM}
        if len(loud):
            first, last = int(loud[0]) * FRAME, (int(loud[-1]) + 1) * FRAME
        else:
            first, last = 0, WINDOW

        out = []
        now = {}
        for name, sure in named.items():
            heard = Heard(
                start=end - WINDOW + first,
                length=last - first,
                confidence=int(round(100 * sure)),
                quality=quality(samples[first:last], level),
                noise=name,
            )
            going = self.going.get(name)
            if name in self.found:
                # The second window it is in holds all of it, or a second more:
                # the surest of the two is told, from where it began.
                before = self.found.pop(name)
                best = max(before, heard, key=lambda h: min(h.confidence, h.quality))
                best.start, best.length = before.start, heard.start + heard.length - before.start
                out.append(best)
                self.going[name] = _Noise(told=end, last=end)
            elif going is None:
                now[name] = heard
            else:
                going.last = end
                if end - going.told >= AGAIN_AFTER * RATE:
                    going.told = end
                    out.append(heard)
        # Found once and gone: a gunshot is no longer than that.
        for name, heard in self.found.items():
            out.append(heard)
            self.going[name] = _Noise(told=end, last=end)
        self.found = now
        self.going = {n: g for n, g in self.going.items() if end - g.last < OVER_AFTER * RATE}
        return out

    def _words(self, start, samples):
        # Asked first: it costs a hundredth of the words.
        if not noises.spoken(self.tag(samples)):
            return None
        text, probabilities = self.transcribe(samples)
        text = " ".join(text.split())
        if not any(c.isalnum() for c in text):
            return None
        return Heard(
            start=start,
            length=len(samples),
            confidence=certainty(probabilities),
            quality=quality(samples, self.background.level),
            text=text,
            language=self.language,
        )


def certainty(probabilities):
    """How sure a model is of a sentence, from 0 to 100: the geometric mean of
    how sure it is of each token, which one bad word lowers more than the
    arithmetic one."""
    if len(probabilities) == 0:
        return 0
    logs = [math.log(min(1.0, max(p, 1e-6))) for p in probabilities]
    return int(round(100 * math.exp(sum(logs) / len(logs))))

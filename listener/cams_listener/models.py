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


"""The models, run by sherpa-onnx on this machine's processor. They are read once,
when the listener starts, and shared by every camera."""

import csv
import math
import threading
from pathlib import Path

import numpy as np

from . import noises
from .pipeline import Pipeline
from .sound import RATE

# How many of the 527 classes an answer names. The one looked for is not always
# the first: glass that breaks is also "Glass", "Crack" and "Inside, small room".
CLASSES_TOLD = 12

# What the voice detector reads at once, in samples.
VOICE_WINDOW = 512

# The longest a sentence may be, in seconds, before it is cut.
LONGEST_SENTENCE = 15


class Models:
    """What is in a directory:

        voice/silero_vad.onnx
        noises/model.int8.onnx, class_labels_indices.csv
        words/encoder.int8.onnx, decoder.int8.onnx, joiner.int8.onnx, tokens.txt
    """

    def __init__(self, directory, threads):
        import sherpa_onnx

        self.sherpa = sherpa_onnx
        directory = Path(directory)
        self.voice = _there(directory / "voice" / "silero_vad.onnx")
        labels = _there(directory / "noises" / "class_labels_indices.csv")
        with open(labels, newline="", encoding="utf-8") as f:
            known = {row["display_name"] for row in csv.DictReader(f)}
        if missing := noises.CLASSES - known:
            raise ValueError(f"{labels} has no {sorted(missing)}")
        self.tagger = sherpa_onnx.AudioTagging(
            sherpa_onnx.AudioTaggingConfig(
                model=sherpa_onnx.AudioTaggingModelConfig(
                    ced=_there(directory / "noises" / "model.int8.onnx"), num_threads=threads
                ),
                labels=labels,
                top_k=CLASSES_TOLD,
            )
        )
        words = directory / "words"
        # A transducer, and not Whisper: it says how sure it is of each token,
        # which is where the confidence of what is heard comes from.
        self.recognizer = sherpa_onnx.OfflineRecognizer.from_transducer(
            encoder=_there(words / "encoder.int8.onnx"),
            decoder=_there(words / "decoder.int8.onnx"),
            joiner=_there(words / "joiner.int8.onnx"),
            tokens=_there(words / "tokens.txt"),
            model_type="nemo_transducer",
            num_threads=threads,
        )
        # One camera at a time for each model, which has all the threads there
        # are to have.
        self.tagging, self.transcribing = threading.Lock(), threading.Lock()
        # Now rather than on the first word somebody says: a model that gives no
        # certainty, or that this processor cannot run, stops the listener here.
        silence = np.random.default_rng(0).normal(0, 1e-3, 2 * RATE).astype(np.float32)
        self.tag(silence)
        self.transcribe(silence)
        self.pipeline(True, "").push(silence)

    def tag(self, samples):
        stream = self.tagger.create_stream()
        stream.accept_waveform(RATE, samples)
        with self.tagging:
            events = self.tagger.compute(stream)
        return {e.name: e.prob for e in events}

    def transcribe(self, samples):
        stream = self.recognizer.create_stream()
        stream.accept_waveform(RATE, samples)
        with self.transcribing:
            self.recognizer.decode_stream(stream)
        result = stream.result
        return result.text, [math.exp(p) for p in result.ys_log_probs]

    def pipeline(self, words, language):
        """The pipeline of one camera."""
        if not words:
            return Pipeline(tag=self.tag)
        return Pipeline(tag=self.tag, voice=_Voice(self.sherpa, self.voice), transcribe=self.transcribe, language=language)


class _Voice:
    """Where somebody speaks, in the sound of one camera."""

    def __init__(self, sherpa, model):
        config = sherpa.VadModelConfig()
        config.silero_vad.model = model
        config.silero_vad.min_silence_duration = 0.6
        config.silero_vad.min_speech_duration = 0.25
        config.silero_vad.max_speech_duration = LONGEST_SENTENCE
        config.silero_vad.window_size = VOICE_WINDOW
        config.sample_rate = RATE
        self.detector = sherpa.VoiceActivityDetector(config, buffer_size_in_seconds=2 * LONGEST_SENTENCE)
        self.rest = np.zeros(0, dtype=np.float32)

    def push(self, samples):
        self.rest = np.concatenate([self.rest, samples])
        while len(self.rest) >= VOICE_WINDOW:
            self.detector.accept_waveform(self.rest[:VOICE_WINDOW])
            self.rest = self.rest[VOICE_WINDOW:]
        return self._spoken()

    def finish(self):
        self.detector.flush()
        return self._spoken()

    def _spoken(self):
        out = []
        while not self.detector.empty():
            piece = self.detector.front
            # Copied before the detector takes its memory back.
            out.append((piece.start, np.array(piece.samples, dtype=np.float32)))
            self.detector.pop()
        return out


def _there(path):
    if not path.is_file():
        raise ValueError(f"no {path}: see the README.md for where the models come from")
    return str(path)

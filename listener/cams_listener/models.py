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

from . import noises, voice
from .pipeline import Pipeline
from .sound import RATE
from .voice import Voice

# How many of the 527 classes an answer names. The one looked for is not always
# the first: glass that breaks is also "Glass", "Crack" and "Inside, small room".
CLASSES_TOLD = 12


class Models:
    """What is in a directory, which README.md lays out."""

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

    def _detector(self):
        config = self.sherpa.VadModelConfig()
        config.silero_vad.model = self.voice
        config.silero_vad.min_silence_duration = 0.6
        config.silero_vad.min_speech_duration = 0.25
        config.silero_vad.max_speech_duration = voice.LONGEST_SENTENCE
        config.silero_vad.window_size = voice.WINDOW
        config.sample_rate = RATE
        return self.sherpa.VoiceActivityDetector(config, buffer_size_in_seconds=2 * voice.LONGEST_SENTENCE)

    def pipeline(self, words, language):
        """The pipeline of one camera."""
        if not words:
            return Pipeline(tag=self.tag)
        return Pipeline(tag=self.tag, voice=Voice(self._detector), transcribe=self.transcribe, language=language)


def _there(path):
    if not path.is_file():
        raise ValueError(f"no {path}: see the README.md for where the models come from")
    return str(path)

# The listener

It says what is heard in the sound of a camera, in words and in names of noises, on the
machine of the agent. The agent reads the sound from the camera and sends it here, over a
local socket; what comes back goes to the hub, which keeps it for the owner of the camera.
**The sound itself goes no further than this program, which writes none of it down.**

It is a program of its own, and in Python, because the models are run by
[sherpa-onnx](https://github.com/k2-fsa/sherpa-onnx), which is C++: the agent stays a Go
binary with no C in it, and one that crashes on a model does not take the cameras with it.

## Running it

Python 3.10 or newer, on Linux, for x86-64 or arm64:

```shell
cd listener
python3 -m venv /opt/cams-listener
/opt/cams-listener/bin/pip install -r requirements.txt
/opt/cams-listener/bin/python -m cams_listener \
    --listen unix:/run/cams/listener.sock --models /var/lib/cams/models
```

`--listen` is a path, or a loopback address and a port, and nothing else: it refuses to
start on an address another machine could reach. The socket is open to its user and its
group, and the agent has to be in that group. `--threads` is how many threads a model has,
half the processor when it is not given.

Then the agent, in its configuration file:

```json
{ "listener": "unix:/run/cams/listener.sock", "language": "fr" }
```

## The models

None is in this repository, and the listener downloads nothing: it stops when one is
missing, and names the file. They are releases of sherpa-onnx, laid out so:

```
voice/silero_vad.onnx
noises/model.int8.onnx, class_labels_indices.csv
words/encoder.int8.onnx, encoder.int8.weights, decoder.int8.onnx, joiner.int8.onnx, tokens.txt
```

| Directory | What for | Archive | Size | Licence |
|---|---|---|---|---|
| `voice` | where somebody speaks | `silero_vad.onnx`, in the release [asr-models](https://github.com/k2-fsa/sherpa-onnx/releases/tag/asr-models) | under 1 MB | MIT |
| `noises` | which noise it is, of the 527 of AudioSet | `sherpa-onnx-ced-mini-audio-tagging-2024-04-19.tar.bz2`, in [audio-tagging-models](https://github.com/k2-fsa/sherpa-onnx/releases/tag/audio-tagging-models) | 47 MB | Apache-2.0 |
| `words` | what is said, in 25 languages, French among them | `sherpa-onnx-nemo-parakeet-tdt-0.6b-v3-int8.tar.bz2`, in asr-models | 488 MB | CC-BY-4.0: whoever sells it names NVIDIA's [parakeet-tdt-0.6b-v3](https://huggingface.co/nvidia/parakeet-tdt-0.6b-v3) |

Another model fits if it is of the same kind. For the words that is a **transducer** of
NeMo: it says how sure it is of each token, which is where the confidence comes from.
Whisper does not, in sherpa-onnx.

## What it is worth

Measured on 2026-12-29, with these models. **The room and the camera were simulated**: 22
sentences of every day in French, said by the synthetic voices of Windows, with the echo of
a room, a steady background, and G.711 at 8 kHz. People who speak over each other, who
mumble or who have an accent do worse, and none was tried.

| Where from | Background, below the voice | Wrong words | Reliability shown, median |
|---|---|---|---|
| close by | 40 dB | 2 % | 98 |
| 3 m, 5 m | 20 dB | 9 % | 89 |
| 3 m, a very weak microphone | 20 dB | 10 % | 56 |
| 5 m | 10 dB | 27 % | 50 |
| 5 m | 5 dB | 58 % | 32 |
| 5 m | as loud as the voice | nothing is heard | |

The reliability is worth something: over all of these, 5 % of the words are wrong in the
lines at 80 and more, 24 % from 50 to 79, and 48 % below.

The recordings that come with the noise model, through the same camera at 2 m: the smoke
alarm, the two sirens, the baby and the dog were named, and nothing was made of the cats,
the water, the whistling, the singing and the laughter, nor of a minute of background.
**Glass, screams, gunshots, knocks, doorbells and doors were not tried**: there was no
recording of them.

On one core of a Ryzen 5 5600: 10 ms for the noises of 2 s, 0.54 s for the words of 5 s,
and 1.4 % of the core for a camera in a quiet place. It holds 920 MB of memory with one
camera; the models are shared by all of them. **No small machine was tried.**

## What it does with the sound

1. It is brought to 16 kHz, one channel.
2. Every second, the last two are looked at. When nothing in them stands out from the
   background by 8 dB, no model is run: a quiet place costs nothing. Otherwise the model
   names the noises, and those of cams-api's `Noise` are kept, from 30 % up
   (`noises.py` says which classes are which noise). A noise is told once, with the surer
   of the two windows it is in, and again every 20 s for as long as it goes on.
3. When words are wanted, and only then, each sentence somebody says is transcribed once
   it is over, or after 15 s. The model of the noises is asked first whether it is a voice:
   words are otherwise made of a dog and of a siren.

Silero, which finds the voices, was not taught on the sound of a camera: at 8 kHz there is
nothing above 4, and with a little noise behind them it then finds nobody at all. What it is
given has a hiss there, at -60 dB, and is made louder where the microphone is weak
(`voice.py`). Neither is in what is transcribed.

Each comes with two numbers, from 0 to 100:

* **confidence**, how sure the model is: its probability for a noise, and the geometric
  mean of those of the tokens for words;
* **quality**, what the sound was worth, which no model has a say in. It is 100 for a
  sound 25 dB above the background, less the closer it is to it, and less again for what
  was too loud for the microphone and for the holes in it.

When the models cannot keep up, the oldest sound is dropped past 30 s, and the log says how
much.

## The protocol

Version 1. A connection is the sound of one camera, and the agent opens it. Lines are JSON,
in UTF-8, 64 KB at most, and either end ignores the fields it does not know.

The agent greets, with what it will send and what it wants to know:

```json
{"version":1,"rate":8000,"words":true,"language":"fr"}
```

`rate` is in samples a second. `words` false asks for the noises alone, and then no word is
transcribed. `language` is a BCP 47 tag, left out when the agent was told none. The
listener answers, and hangs up after an error:

```json
{"ready":true}
{"error":"version 1 is spoken here"}
```

From then on the agent sends samples and nothing else, signed 16-bit, little-endian, one
channel, as they come. What was lost between the camera and the agent is sent as zeros, so
that time goes on. The listener sends a line for each thing it hears:

```json
{"at_ms":1500,"duration_ms":320,"noise":"GLASS_BREAK","confidence":91,"quality":64}
{"at_ms":2000,"duration_ms":1800,"text":"Qui est là ?","language":"fr","confidence":80,"quality":70}
```

`at_ms` counts from the first sample. A noise is named as in cams-api's `Noise`, without
`NOISE_`. To end, the agent closes, for writing alone if it wants what is still held back.

## Tests

```shell
cd listener && python3 -m unittest
```

They need numpy and no model: the pipeline is given its models, and the tests give it
theirs. [ci/check.sh](../ci/check.sh) runs them.

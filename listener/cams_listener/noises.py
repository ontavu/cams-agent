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

"""The noises that have a name in cams-api, and how to find them among the 527
classes of AudioSet that a tagging model knows."""

from dataclasses import dataclass


@dataclass(frozen=True)
class Noise:
    name: str
    # The classes that are this noise: the surest of them counts.
    classes: tuple
    # The classes it is mistaken for: it is not told when one of them is surer.
    unless: tuple = ()


NOISES = (
    Noise("GLASS_BREAK", ("Shatter",)),
    Noise(
        "ALARM",
        ("Smoke detector, smoke alarm", "Fire alarm", "Car alarm", "Civil defense siren", "Siren"),
        # A siren that goes by in the street is not the one of the house.
        ("Emergency vehicle", "Police car (siren)", "Ambulance (siren)", "Fire engine, fire truck (siren)"),
    ),
    Noise("SCREAM", ("Screaming",), ("Singing", "Music")),
    Noise("GUNSHOT", ("Gunshot, gunfire", "Machine gun", "Fusillade"), ("Fireworks", "Firecracker")),
    Noise("KNOCK", ("Knock",)),
    Noise("DOORBELL", ("Doorbell", "Ding-dong")),
    Noise("DOOR_SLAM", ("Slam",)),
    Noise("DOG_BARK", ("Bark",)),
    Noise("BABY_CRY", ("Baby cry, infant cry",)),
)

# The classes that are somebody who speaks. A scream is not: it is told as one.
VOICES = (
    "Speech",
    "Male speech, man speaking",
    "Female speech, woman speaking",
    "Child speech, kid speaking",
    "Conversation",
    "Narration, monologue",
    "Shout",
    "Yell",
    "Children shouting",
    "Whispering",
)

# How sure a model has to be that somebody speaks, when something else is surer.
VOICE_FROM = 0.2

CLASSES = frozenset(c for n in NOISES for c in n.classes + n.unless) | frozenset(VOICES)


def spoken(classes):
    """Whether somebody speaks, in what a model answered: a dog and a siren pass
    for a voice, and words are then made of them."""
    surest = max(classes.get(c, 0.0) for c in VOICES)
    return surest >= VOICE_FROM or surest > max((p for c, p in classes.items() if c not in VOICES), default=0.0)


def name(classes):
    """The noises in what a model answered, as {name: probability}."""
    out = {}
    for noise in NOISES:
        surest = max(classes.get(c, 0.0) for c in noise.classes)
        if surest > max((classes.get(c, 0.0) for c in noise.unless), default=0.0):
            out[noise.name] = surest
    return out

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

CLASSES = frozenset(c for n in NOISES for c in n.classes + n.unless)


def name(classes):
    """The noises in what a model answered, as {name: probability}."""
    out = {}
    for noise in NOISES:
        surest = max(classes.get(c, 0.0) for c in noise.classes)
        if surest > max((classes.get(c, 0.0) for c in noise.unless), default=0.0):
            out[noise.name] = surest
    return out

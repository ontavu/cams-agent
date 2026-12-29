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


import argparse
import logging
import os
import signal
import sys

from .server import bind, serve


def main():
    parser = argparse.ArgumentParser(
        prog="cams_listener",
        description="Says what is heard in the sound cams-agent sends it, in words and in names of noises. "
        "Nothing is written down, and nothing leaves this machine.",
    )
    parser.add_argument("--listen", required=True, metavar="WHERE", help="unix:<path>, or a loopback address and a port")
    parser.add_argument("--models", required=True, metavar="DIR", help="the directory of the models")
    parser.add_argument(
        "--threads", type=int, default=max(1, (os.cpu_count() or 2) // 2), help="for each model; half the processor when not given"
    )
    args = parser.parse_args()
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s", stream=sys.stderr)

    from .models import Models

    try:
        models = Models(args.models, args.threads)
        server = bind(args.listen)
    except (ValueError, OSError) as err:
        sys.exit(f"cams_listener: {err}")
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
    logging.info("listening on %s", args.listen)
    try:
        serve(server, models.pipeline)
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()

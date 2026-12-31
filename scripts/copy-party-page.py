"""Copies the party queue's guest page from band3's repository, for band3-party to serve.

    python scripts/copy-party-page.py ../band3_recomp

Run it when web/party.html, party.js or party.css there has changed, then the tests.
The page works against band3s older than itself: what it's sent only ever gains things.
"""

import pathlib
import sys

FILES = ("party.html", "party.js", "party.css")


def main():
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    source = pathlib.Path(sys.argv[1]) / "web"
    target = pathlib.Path(__file__).resolve().parent.parent / "internal" / "party" / "web"
    for name in FILES:
        data = (source / name).read_bytes().replace(b"\r\n", b"\n")
        changed = not (target / name).exists() or (target / name).read_bytes() != data
        (target / name).write_bytes(data)
        print(f"{name}: {'copied' if changed else 'the same'}")


if __name__ == "__main__":
    main()

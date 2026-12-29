#!/usr/bin/env python3
"""Give every tracked file a modification time derived from its content.

`go test` reuses a cached result only when every file the tests opened has the same size and
modification time as in the cached run. A fresh checkout stamps every file with the time of the
checkout, so any package whose tests read a file (testdata, a config example) runs again on every
CI run, even when nothing changed. This sets each tracked file's mtime from its git blob hash:
the same content gets the same time on every checkout, and changed content gets another time.
Directories get one fixed time: what `go test` hashes for a listed directory is its entries.

Run from the root of the repository, after the checkout and before `go test`.
"""

import os
import subprocess

EPOCH = 946684800  # 2000-01-01T00:00:00Z: far enough in the past for Go's "file too new" check.
SPAN = 20 * 365 * 24 * 3600  # Spread the times over twenty years.


def main() -> None:
    listing = subprocess.run(
        ["git", "ls-files", "--stage", "-z"], capture_output=True, check=True
    ).stdout
    dirs = set()
    for record in listing.split(b"\0"):
        if not record:
            continue
        meta, path = record.split(b"\t", 1)
        mode, blob, _stage = meta.split()
        # Symbolic links and submodules: the time of a link would land on its target.
        if mode in (b"120000", b"160000") or not os.path.isfile(path):
            continue
        stamp = EPOCH + int(blob[:12], 16) % SPAN
        os.utime(path, (stamp, stamp))
        parent = os.path.dirname(path)
        while parent and parent not in dirs:
            dirs.add(parent)
            parent = os.path.dirname(parent)
    for directory in dirs | {b"."}:
        os.utime(directory, (EPOCH, EPOCH))


if __name__ == "__main__":
    main()

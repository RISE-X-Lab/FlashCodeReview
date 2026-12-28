#!/usr/bin/env python3
"""Restore Git metadata from checksum-pinned AACR-Bench repository archives."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from hashlib import file_digest
import os
from pathlib import Path, PurePosixPath
import re
import subprocess
import tarfile
from tempfile import TemporaryDirectory
from urllib.parse import quote
from urllib.request import getproxies, urlopen


SNAPSHOT_REVISION = "6f0a49005a246a3df5369731c7445968052801e2"
REPOS = f"https://huggingface.co/datasets/Alibaba-Aone/aacr-bench-repos/resolve/{SNAPSHOT_REVISION}/repos/"


def restore(cache, name, checksum):
    destination = cache / name
    if destination.is_dir():
        return destination
    archive = cache / f".{name}.tar.gz.part"
    env = os.environ.copy()
    proxy = getproxies().get("https")
    if proxy:
        env["https_proxy"] = proxy
    for _ in range(4):
        result = subprocess.run(["curl", "--silent", "--show-error", "--fail", "--location",
                                 "--connect-timeout", "30", "--continue-at", "-", "--output", str(archive),
                                 REPOS + quote(name + ".tar.gz")], env=env, check=False)
        if archive.is_file():
            with archive.open("rb") as payload:
                if file_digest(payload, "sha256").hexdigest() == checksum:
                    break
        if result.returncode == 0:
            raise ValueError(f"Snapshot checksum mismatch: {name}")
    else:
        raise ValueError(f"Snapshot download incomplete: {name}")
    with TemporaryDirectory(dir=cache, prefix=f".{name}.") as scratch:
        path = Path(scratch)
        with tarfile.open(archive, "r:gz") as bundle:
            members = []
            for entry in bundle:
                parts = PurePosixPath(entry.name).parts
                if len(parts) >= 2 and parts[1] == ".git":
                    members.append(entry)
            if not members or len({PurePosixPath(m.name).parts[0] for m in members}) != 1:
                raise ValueError(f"Snapshot has no single Git directory: {name}")
            if not all(m.isdir() or m.isfile() for m in members):
                raise ValueError(f"Snapshot contains non-regular Git metadata: {name}")
            bundle.extractall(path, members=members, filter="data")
        source = path / PurePosixPath(members[0].name).parts[0]
        source.rename(destination)
    archive.unlink()
    return destination


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("cache", type=Path)
    parser.add_argument("repos", nargs="+", metavar="owner/repo")
    args = parser.parse_args()
    if not all(re.fullmatch(r"[\w.-]+/[\w.-]+", repo) for repo in args.repos):
        parser.error("Expected owner/repo names")
    names = list(dict.fromkeys(repo.replace("/", "__") for repo in args.repos))
    with urlopen(REPOS + "SHA256SUMS", timeout=30) as response:
        checksums = {name: digest for digest, name in re.findall(
            r"(?m)^([0-9a-f]{64})\s+\*?(\S+)\.tar\.gz$", response.read().decode())}
    missing = set(names) - checksums.keys()
    if missing:
        parser.error("No official archive for " + ", ".join(sorted(missing)))
    args.cache.mkdir(parents=True, exist_ok=True)
    with ThreadPoolExecutor(max_workers=3) as workers:
        for path in workers.map(lambda name: restore(args.cache, name, checksums[name]), names):
            print(path, flush=True)


if __name__ == "__main__":
    main()

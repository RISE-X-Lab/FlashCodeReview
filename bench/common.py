"""Shared I/O for frozen benchmark inputs."""

from functools import cache
import hashlib
import json
import os
from pathlib import Path
import re
from shutil import copyfileobj
import subprocess
from tempfile import NamedTemporaryFile
from time import sleep
from urllib.request import urlopen

AACR = "aacr-bench-v2"
SWE = "Lego-X/SWE-Review-Bench"
SWE_PR = "swe-prbench"
LEGO = "legoreview-bench"
DEEPSEEK = "https://api.deepseek.com/v1"
REPOSITORY = Path(__file__).resolve().parents[1]
KEY_FILE = Path.home() / ".config/reviewpr/deepseek-api-key"


def load(path):
    return json.loads(path.read_bytes())


def save(path, value):
    with NamedTemporaryFile(dir=path.parent, delete=False, mode="w", encoding="utf-8") as stream:
        temp = Path(stream.name)
        try:
            json.dump(value, stream, indent=2, ensure_ascii=False)
            stream.write("\n")
            stream.close()
            temp.replace(path)
        finally:
            temp.unlink(missing_ok=True)


def digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def fetch_file(path, url, checksum=None):
    path.parent.mkdir(parents=True, exist_ok=True)
    if path.is_file() and (checksum is None or digest(path) == checksum):
        return
    with NamedTemporaryFile(dir=path.parent, delete=False) as output:
        temporary = Path(output.name)
        try:
            for attempt in range(3):
                try:
                    output.seek(0)
                    output.truncate()
                    with urlopen(url, timeout=60) as response:
                        copyfileobj(response, output)
                    break
                except OSError:
                    if attempt == 2:
                        raise
                    sleep(2 ** attempt)
            output.close()
            if checksum is not None and digest(temporary) != checksum:
                raise ValueError(f"Source checksum mismatch for {path.name}")
            temporary.replace(path)
        finally:
            temporary.unlink(missing_ok=True)


def pr_background(title, body):
    text = "\n\n".join(value.strip() for value in (title, body) if value and value.strip()).encode()
    if not text:
        raise ValueError("Missing PR context")
    if len(text) <= 16384:
        return text, False
    marker = b"\n\n[PR description truncated to fit the review context input.]"
    return text[:16384 - len(marker)].decode("utf-8", errors="ignore").encode() + marker, True


def git(repo, *args):
    env = {**os.environ, "LC_ALL": "C", "GIT_TERMINAL_PROMPT": "0",
           "GIT_NO_LAZY_FETCH": "1", "GIT_NO_REPLACE_OBJECTS": "1"}
    return subprocess.run(["git", "-C", str(repo), *args], env=env, capture_output=True,
                          check=True, timeout=120).stdout


def benchmark_manifest(dataset, count=None, split=None):
    stored = load(dataset / "manifest.json")
    if isinstance(stored, list) and load(dataset / "summary.json").get("dataset") == AACR:
        if split is not None:
            raise ValueError("--split is unavailable for AACR-Bench")
        benchmark, rows = AACR, stored[:count]
    elif isinstance(stored, dict) and stored.get("dataset") == SWE:
        benchmark = SWE
        rows = [
            dict(row, case_id=row["id"], nwo=row["repo"], merge_base=row.get("merge_base", row["base"]))
            for row in stored["cases"] if split is None or row["split"] == split
        ][:count]
    elif isinstance(stored, dict) and stored.get("dataset") in (SWE_PR, LEGO):
        benchmark = stored["dataset"]
        rows = stored["cases"][:count] if split is None or split == stored["split"] else []
    else:
        raise ValueError("Expected a prepared AACR-Bench, SWE-Review-Bench, SWE-PRBench or LegoReview-Bench dataset")
    ids = set()
    for row in rows:
        key = row["case_id"]
        if not re.fullmatch(r"[a-zA-Z0-9_.-]+", key) or key in {".", ".."} or key in ids:
            raise ValueError(f"Invalid or repeated case ID {key!r}")
        for field in ("base", "head", "merge_base"):
            if not re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", row[field]):
                raise ValueError(f"Invalid {field} in {key}")
        if benchmark == SWE:
            for field in ("patch_sha256", "diff_sha256"):
                if not re.fullmatch(r"[0-9a-f]{64}", row[field]):
                    raise ValueError(f"Invalid {field} in {key}")
        if benchmark in (SWE_PR, LEGO):
            for field in ("diff_sha256", "background_sha256"):
                if not re.fullmatch(r"[0-9a-f]{64}", row[field]):
                    raise ValueError(f"Invalid {field} in {key}")
        ids.add(key)
    if not rows or (count is not None and len(rows) != count):
        raise ValueError("The dataset does not contain the requested number of cases")
    return benchmark, rows


def manifest(dataset, count=None):
    benchmark, rows = benchmark_manifest(dataset, count)
    if benchmark != AACR:
        raise ValueError("The AACR scoring adapter requires AACR-Bench v2 evaluation inputs")
    return rows


def pr_run_results(run, benchmark):
    settings = load(run / "run.json")
    if settings["schema_version"] != 1 or settings["benchmark"] != benchmark:
        raise ValueError(f"Expected a completed {benchmark} run")
    dataset = Path(settings["dataset"])
    kind, rows = benchmark_manifest(dataset, len(settings["case_ids"]))
    if kind != benchmark or [row["case_id"] for row in rows] != settings["case_ids"] or (
        digest(dataset / "manifest.json") != settings["manifest_sha256"]
    ):
        raise ValueError("Recorded case IDs or dataset digest changed")
    cost = load(run / "summary.json")
    if cost["attempted"] != len(rows):
        raise ValueError("Expected terminal results for all recorded cases")
    results = []
    for row in rows:
        result = load(run / "reviews" / f"{row['case_id']}.json")
        if result["case_id"] != row["case_id"] or result["status"] not in ("complete", "partial", "error", "timeout"):
            raise ValueError(f"Unexpected review output for {row['case_id']}")
        if result["status"] in ("complete", "partial") and not isinstance(result["report"], dict):
            raise ValueError(f"Missing review report for {row['case_id']}")
        results.append((row, result))
    return settings, cost, results


def snapshot(dataset, row):
    folder = dataset / "inputs" / row["case_id"]
    return folder / "repo"


@cache
def is_bare(repository):
    return git(repository, "rev-parse", "--is-bare-repository").strip() == b"true"


def frozen_diff(repo, merge_base, head, full_index=False):
    flags = ["--no-ext-diff", "--no-textconv", "--find-renames", "--binary"]
    if full_index:
        flags.extend(("--full-index", "--no-color"))
    return git(repo, "diff", *flags, merge_base, head)


def verify(dataset, row, benchmark=AACR):
    repo = snapshot(dataset, row)
    base, head, merge_base = (row[key] for key in ("base", "head", "merge_base"))
    if not is_bare(repo.resolve()):
        if git(repo, "rev-parse", "HEAD").decode().strip() != head or git(repo, "status", "--porcelain"):
            raise ValueError(f"Unexpected checkout state for {row['case_id']}")
    if git(repo, "merge-base", base, head).decode().strip() != merge_base:
        raise ValueError(f"Unexpected merge base for {row['case_id']}")
    actual = frozen_diff(repo, merge_base, head, full_index=benchmark in (SWE_PR, LEGO))
    if not actual or actual != repo.with_name("diff.patch").read_bytes():
        raise ValueError(f"Frozen patch differs for {row['case_id']}")
    if benchmark == SWE:
        if hashlib.sha256(actual).hexdigest() != row["diff_sha256"] or digest(repo.with_name("candidate.patch")) != row["patch_sha256"]:
            raise ValueError(f"Candidate patch checksum mismatch for {row['case_id']}")
        if base != merge_base or git(repo, "rev-parse", f"{head}^").decode().strip() != base:
            raise ValueError(f"Candidate is not a direct child of its base in {row['case_id']}")
    if benchmark in (SWE_PR, LEGO) and hashlib.sha256(actual).hexdigest() != row["diff_sha256"]:
        raise ValueError(f"Frozen diff checksum mismatch for {row['case_id']}")
    if benchmark in (SWE, SWE_PR, LEGO):
        context = repo.with_name("background.txt").read_bytes()
        context.decode("utf-8")
        if not context.strip() or len(context) > 16384 or (
            "background_sha256" in row and hashlib.sha256(context).hexdigest() != row["background_sha256"]
        ):
            raise ValueError(f"Invalid frozen review context in {row['case_id']}")


def read_key(path):
    if not path.is_file():
        return ""
    value = path.read_text(encoding="utf-8-sig").strip()
    if len(value.split()) != 1:
        raise ValueError(f"Expected one API key in {path}")
    return value

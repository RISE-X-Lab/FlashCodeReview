"""Request Git evidence and model replies from the parent reviewer over stdio."""

import json
import sys
from concurrent.futures import Future
from itertools import count
from threading import Lock, Thread
from time import monotonic


class SourceError(OSError):
    pass


class Transport:
    def __init__(self):
        self.lock = Lock()
        self.pending = {}
        self.ids = count(1)
        self.closed = False
        self.reader = Thread(target=self.receive, daemon=True)
        self.reader.start()

    def receive(self):
        try:
            for line in sys.stdin:
                reply = json.loads(line)
                with self.lock:
                    self.pending.pop(reply["id"]).set_result(reply)
        finally:
            with self.lock:
                self.closed = True
                for future in self.pending.values():
                    future.set_exception(OSError("FlashCodeReview stopped responding"))
                self.pending.clear()

    def request(self, **message):
        future = Future()
        with self.lock:
            if self.closed:
                raise OSError("FlashCodeReview connection is closed")
            request_id = next(self.ids)
            self.pending[request_id] = future
            emit({"id": request_id, **message})
        return future.result()

    def evidence(self, field="source", **parameters):
        try:
            response = self.request(git=parameters)
            if response.get("error"):
                raise SourceError("Git could not read the requested review evidence")
            return response[field]
        except (OSError, KeyError) as error:
            raise SourceError(str(error)) from error

    def diff(self, mode, path="", lines=0):
        return self.evidence(mode=mode, path=path, lines=lines)

    def source(self, side, path):
        return self.evidence(mode="source", side=side, path=path)

    def grep(self, symbols):
        return self.evidence(field="matches", mode="search", symbols=symbols) or []


def emit(message):
    print(json.dumps(message, ensure_ascii=True), flush=True)


def empty_usage():
    return {
        "requests": 0,
        "requests_without_usage": 0,
        "input_tokens": 0,
        "output_tokens": 0,
        "api_milliseconds": 0,
        "errors": [],
    }


def query(model, prompt, data, usage, max_tokens=1800):
    usage["requests"] += 1
    started = monotonic()
    seen = False
    try:
        reply = model.request(
            prompt=prompt,
            data=json.dumps(data, ensure_ascii=False),
            max_tokens=max_tokens,
        )
        tokens = reply.get("usage")
        if tokens is not None:
            usage["input_tokens"] += tokens["prompt_tokens"]
            usage["output_tokens"] += tokens["completion_tokens"]
            seen = True
        if reply.get("error") or reply.get("finish_reason") != "stop":
            raise ValueError("Incomplete answer")
        answer = json.loads(reply["text"])
        if not isinstance(answer, dict):
            raise TypeError("Expected a JSON object")
        return answer
    except (OSError, ValueError, KeyError, IndexError, TypeError) as error:
        usage["errors"].append(type(error).__name__)
        return {}
    finally:
        usage["api_milliseconds"] += round((monotonic() - started) * 1000)
        usage["requests_without_usage"] += not seen


def add_stage(row, name, stage):
    row["report"]["stages"][name] = {
        key: value
        for key, value in stage.items()
        if key not in {"errors", "elapsed_seconds"}
    }
    row["elapsed_seconds"] += stage["elapsed_seconds"]
    row["report"]["elapsed_seconds"] += stage["elapsed_seconds"]

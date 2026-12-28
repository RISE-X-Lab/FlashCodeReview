"""Adapt the pinned AACR evaluator's request options for the DeepSeek API."""

from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import secrets
from threading import Thread
from urllib.error import HTTPError, URLError
from urllib.request import HTTPRedirectHandler, Request, build_opener

from common import DEEPSEEK


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


@contextmanager
def deepseek_judge(key):
    token = secrets.token_urlsafe(32)

    class Relay(BaseHTTPRequestHandler):
        def log_message(self, *_args):
            pass

        def do_POST(self):
            if self.path != "/v1/chat/completions":
                self.send_error(404)
                return
            if self.headers.get("Authorization") != f"Bearer {token}":
                self.send_error(401)
                return
            try:
                length = int(self.headers.get("Content-Length", "0"))
                if not 0 < length <= 1 << 20:
                    self.send_error(413)
                    return
                payload = json.loads(self.rfile.read(length))
                payload.pop("chat_template_kwargs", None)
                payload["thinking"] = {"type": "disabled"}
            except (AttributeError, ValueError):
                self.send_error(400)
                return

            request = Request(f"{DEEPSEEK}/chat/completions", data=json.dumps(payload).encode(), headers={
                "Authorization": f"Bearer {key}", "Content-Type": "application/json",
            })
            try:
                with build_opener(NoRedirect()).open(request, timeout=600) as response:
                    data = response.read((4 << 20) + 1)
            except HTTPError as error:
                self.send_error(error.code)
                return
            except (URLError, OSError):
                self.send_error(502)
                return
            if len(data) > 4 << 20:
                self.send_error(502)
                return
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

    with ThreadingHTTPServer(("127.0.0.1", 0), Relay) as relay:
        worker = Thread(target=relay.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True)
        worker.start()
        try:
            yield f"http://127.0.0.1:{relay.server_port}/v1", token
        finally:
            relay.shutdown()
            worker.join()

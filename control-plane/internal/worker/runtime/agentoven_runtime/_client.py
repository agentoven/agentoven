"""The worker's side of the protocol with the control plane (ADR-0064 part 7). Standard library only."""

import json
import os
import threading
import time
import urllib.error
import urllib.request

_TIMEOUT = float(os.environ.get("AGENTOVEN_WORKER_HTTP_TIMEOUT", "120"))


class ControlPlaneError(RuntimeError):
    def __init__(self, status, body):
        super().__init__(f"control plane answered {status}: {body}")
        self.status = status
        self.body = body


class Client:
    def __init__(self):
        self.url = os.environ["AGENTOVEN_URL"].rstrip("/")
        self.run_id = os.environ["AGENTOVEN_RUN_ID"]
        self.token = os.environ["AGENTOVEN_RUN_TOKEN"]
        self._base = f"{self.url}/api/v1/internal/runs/{self.run_id}"

    def _call(self, method, url, body=None, raw=None, ok=(200, 201, 204), timeout=None):
        data = raw if raw is not None else (json.dumps(body).encode() if body is not None else None)
        req = urllib.request.Request(url, data=data, method=method, headers={
            "Authorization": "Bearer " + self.token, "Content-Type": "application/json"})
        try:
            with urllib.request.urlopen(req, timeout=timeout or _TIMEOUT) as resp:
                text = resp.read()
                status = resp.status
        except urllib.error.HTTPError as e:
            text, status = e.read(), e.code
        if status == 404 and method == "GET":
            return None
        if status not in ok:
            raise ControlPlaneError(status, text.decode(errors="replace")[:500])
        return json.loads(text) if text else {}

    # effects and state (the run record)
    # The control plane computes the arguments' digest; the worker sends the arguments themselves.
    def record_effect(self, position, kind, name, args, status, response=None, usage=None, idempotent=False):
        body = {"position": position, "kind": kind, "name": name, "status": status, "idempotent": idempotent}
        if args is not None:
            body["args"] = args
        if response is not None:
            body["response"] = response
        if usage:
            body["usage"] = usage
        return self._call("POST", self._base + "/effects", body)

    def find_effect(self, position, args):
        body = {"position": position}
        if args is not None:
            body["args"] = args
        out = self._call("POST", f"{self._base}/effects/lookup", body, ok=(200, 404))
        return (out or {}).get("effect")

    def put_state(self, name, value):
        self._call("PUT", f"{self._base}/state/{name}", raw=json.dumps(value).encode())

    def get_state(self, name):
        return self._call("GET", f"{self._base}/state/{name}")

    # tools go through the control plane's broker
    def call_tool(self, position, name, arguments, call_id=""):
        body = {"call_id": call_id or f"p{position}", "name": name, "arguments": arguments or {}, "position": position}
        return self._call("POST", f"{self.url}/api/v1/internal/tool-calls", body)

    # the step's end
    def outcome(self, status, output="", error=""):
        self._call("POST", self._base + "/outcome", {"status": status, "output": output, "error": error})

    def heartbeat(self):
        try:
            self._call("POST", self._base + "/heartbeat", {}, timeout=10)
        except Exception:
            pass


class Heartbeat(threading.Thread):
    """Tells the control plane the step is alive; a worker that stops sending loses its step."""

    def __init__(self, client, every=10.0):
        super().__init__(daemon=True)
        self.client, self.every = client, every
        self._stop = threading.Event()

    def run(self):
        while not self._stop.wait(self.every):
            self.client.heartbeat()

    def stop(self):
        self._stop.set()


def now_iso():
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())

#!/usr/bin/python3
"""Deterministic local ACP fixture for the KVM Agent candidate scenario."""

import json
import re
from queue import Empty, Queue
import sys
from threading import Thread
from pathlib import Path
from uuid import uuid4


def send(**fields):
    print(json.dumps({"jsonrpc": "2.0", **fields}), flush=True)


def serve(gates=Path("/tmp/m05-agent-fixture")):
    gates.mkdir(mode=0o700, exist_ok=True)
    lines = Queue()
    def read_input():
        for line in sys.stdin:
            lines.put(line)
        lines.put(None)
    Thread(target=read_input, daemon=True).start()
    session = uuid4().hex
    prompt = None

    def reply(ident, **fields):
        send(id=ident, result=fields)

    def chunk(label, text):
        send(method="session/update", params={"sessionId": session, "update": {
            "sessionUpdate": "agent_message_chunk", "messageId": label,
            "content": {"type": "text", "text": text},
        }})

    while True:
        try:
            line = lines.get(timeout=0.05 if prompt else None)
        except Empty:
            line = ""
        if line is None:
            return
        if line:
            frame = json.loads(line)
            ident, method, params = frame.get("id"), frame["method"], frame.get("params", {})
            if method == "initialize":
                reply(ident, protocolVersion=1, agentInfo={"name": "Antigravity ACP Server", "version": "1.5.18"},
                      agentCapabilities={"sessionCapabilities": {"close": {}}}, authMethods=[])
            elif method == "session/new":
                reply(ident, sessionId=session, models={"currentModelId": "fixture",
                      "availableModels": [{"modelId": "fixture"}]})
            elif method == "session/prompt":
                if prompt is not None:
                    raise RuntimeError("Fixture received a concurrent prompt")
                content = "".join(part.get("text", "") for part in params["prompt"])
                match = re.fullmatch(r"fixture (hold|reply) ([a-z0-9-]+)", content)
                if not match:
                    raise RuntimeError(f"Unexpected fixture prompt {content!r}")
                mode, label = match.groups()
                chunk(label, f"progress {label}\n")
                if mode == "hold":
                    prompt = (ident, label)
                else:
                    chunk(label, f"answer {label}")
                    reply(ident, stopReason="end_turn")
            elif method == "session/cancel":
                if prompt:
                    reply(prompt[0], stopReason="cancelled")
                    prompt = None
            elif method == "session/close":
                reply(ident)
                return
            else:
                send(id=ident, error={"code": -32601, "message": f"Unsupported fixture method {method}"})
        if prompt and (gates / (prompt[1] + ".release")).is_file():
            ident, label = prompt
            chunk(label, f"answer {label}")
            reply(ident, stopReason="end_turn")
            prompt = None


if __name__ == "__main__":
    if sys.argv[1:] == ["--version"]:
        print("1.5.18")
    elif sys.argv[1:] == ["acp", "--stdio", "--disable-telemetry"]:
        serve()
    else:
        raise SystemExit("expected --version or acp --stdio --disable-telemetry")

#!/usr/bin/env python3
"""Use the packaged Claude TUI against a loopback Anthropic Messages fixture."""
import base64
import fcntl
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import pty
import selectors
import signal
import struct
import subprocess
import sys
import tempfile
import termios
import threading
import time
import zlib


def png():
    def chunk(kind, value):
        return struct.pack("!I", len(value)) + kind + value + struct.pack("!I", zlib.crc32(kind+value))
    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack("!IIBBBBB", 2, 2, 8, 2, 0, 0, 0)) +
            chunk(b"IDAT", zlib.compress(b"\x00\x22\x55\x99\x11\x33\x55"*2)) + chunk(b"IEND", b""))


def verify(binary, mode, managed=False):
    image = png()
    received = threading.Event()
    requests = []

    class Handler(BaseHTTPRequestHandler):
        def do_POST(self):
            body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            if not self.path.startswith("/v1/messages"):
                self.send_error(404)
                return
            user = next(message for message in reversed(body["messages"]) if message["role"] == "user")
            content = user["content"]
            if isinstance(content, str):
                content = [{"type": "text", "text": content}]
            requests.append(content)
            received.set()
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            events = [
                ("message_start", {"message": {"id": "msg_paste_fixture", "type": "message", "role": "assistant",
                  "model": body["model"], "content": [], "stop_reason": None, "stop_sequence": None,
                  "usage": {"input_tokens": 13, "output_tokens": 1}}}),
                ("content_block_start", {"index": 0, "content_block": {"type": "text", "text": ""}}),
                ("content_block_delta", {"index": 0, "delta": {"type": "text_delta", "text": "clipboard matched"}}),
                ("content_block_stop", {"index": 0}),
                ("message_delta", {"delta": {"stop_reason": "end_turn", "stop_sequence": None}, "usage": {"output_tokens": 3}}),
                ("message_stop", {}),
            ]
            for event, payload in events:
                self.wfile.write(f"event: {event}\ndata: {json.dumps(dict(type=event, **payload))}\n\n".encode())
            self.wfile.flush()

        def log_message(self, *_):
            pass

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    worker = threading.Thread(target=server.serve_forever, daemon=True)
    worker.start()
    with tempfile.TemporaryDirectory(prefix="claude-native-paste-") as folder:
        root = Path(folder)
        home = root / "home"
        home.mkdir()
        workspace = root / "workspace"
        workspace.mkdir()
        config = root / "config"
        config.mkdir()
        for file in (home / ".claude.json", config / ".claude.json"):
            file.write_text(json.dumps({
                "hasCompletedOnboarding": True, "theme": "dark",
                "projects": {str(workspace): {"hasTrustDialogAccepted": True, "hasCompletedProjectOnboarding": True}},
            }))
        env = {
            "HOME": str(home),
            "TERM": "xterm-256color", "LANG": "C.UTF-8",
            "SANDBOX_GUEST_BRIDGE_SOURCE_PROOF": "ssh.fixture-stream",
            "CLAUDE_CONFIG_DIR": str(config), "PASTE_FIXTURE": folder,
            "ANTHROPIC_API_KEY": "sk-ant-fixture-local-paste",
            "ANTHROPIC_BASE_URL": f"http://127.0.0.1:{server.server_port}",
            "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "DISABLE_TELEMETRY": "1", "DISABLE_ERROR_REPORTING": "1",
        }
        text_payload = b"terminal clipboard text"
        if managed:
            proof = os.environ["SANDBOX_GUEST_BRIDGE_SOURCE_PROOF"]
            assert proof.startswith("ssh.")
            env["SANDBOX_GUEST_BRIDGE_SOURCE_PROOF"] = proof
            env["PATH"] = os.environ["PATH"]
        else:
            tool = root / "bin"
            tool.mkdir()
            (root / "image.png").write_bytes(image)
            wrapper = Path(__file__).resolve().parents[2] / "guest/templates/guest-identity/clipboard/xclip"
            system_xclip = tool / "system-xclip"
            system_xclip.write_text("""#!/bin/sh
case "$*" in
    "-selection clipboard -o -t TARGETS") printf '%s\\n' UTF8_STRING text/plain;;
    "-selection clipboard -o -t UTF8_STRING") printf '%s' 'terminal clipboard text';;
    *) exit 1;;
esac
""")
            guest_cli = tool / "sandboxctl"
            guest_cli.write_text("""#!/bin/sh
[ "$*" = 'guest local clipboard read --current' ] || exit 2
printf '%s\\n' fresh-PNG >> "$PASTE_FIXTURE/requests"
cat "$PASTE_FIXTURE/image.png"
""")
            (tool / "xclip").write_text(wrapper.read_text().replace("/usr/bin/xclip", str(system_xclip))
                                        .replace("/usr/local/bin/sandboxctl", str(guest_cli)))
            for command in (tool / "xclip", system_xclip, guest_cli):
                command.chmod(0o755)
            env["PATH"] = str(tool) + ":/usr/bin:/bin"
            # Standard clipboard text targets still reach the system command.
            assert subprocess.check_output(
                [tool / "xclip", "-selection", "clipboard", "-o", "-t", "UTF8_STRING"], env=env) == text_payload
        master, slave = pty.openpty()
        fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 38, 120, 0, 0))
        process = subprocess.Popen([binary, "--setting-sources", "", "--model", "claude-sonnet-4-6"],
                                   cwd=workspace, env=env, stdin=slave, stdout=slave, stderr=slave, start_new_session=True)
        os.close(slave)
        capture = bytearray()
        try:
            with selectors.DefaultSelector() as poll:
                poll.register(master, selectors.EVENT_READ)
                start = time.monotonic()
                pressed = False
                entered = False
                approved = False
                while not received.is_set() and process.poll() is None and time.monotonic() - start < 20:
                    for _, _ in poll.select(.15):
                        try:
                            capture.extend(os.read(master, 65536))
                        except OSError:
                            break
                    if not approved and b"fixture-local-paste" in capture:
                        os.write(master, b"\x1b[A\r")
                        approved = True
                    if not pressed and approved and b"Claude Code" in capture and b"Sonnet 4.6" in capture:
                        if mode != "plain":
                            os.write(master, b"\x16")
                        pressed = time.monotonic()
                    ready = mode == "plain" or (root / "requests").exists() or (
                        managed and pressed and time.monotonic() - pressed >= 3)
                    if pressed and not entered and ready:
                        time.sleep(.25)
                        if mode in {"plain", "mixed"}:
                            os.write(master, b"\x1b[200~" + text_payload + b"\x1b[201~")
                        else:
                            os.write(master, b"Describe the attached fixture")
                        time.sleep(.2)
                        os.write(master, b"\r")
                        entered = True
            if not received.is_set():
                print(bytes(capture[-3500:]).decode(errors="replace"), flush=True)
            assert received.is_set(), f"Claude made no model request for {mode} clipboard"
            assert len(requests) == 1, len(requests)
            texts = [part["text"] for part in requests[0] if part["type"] == "text"]
            pictures = [(part["source"]["media_type"], base64.b64decode(part["source"]["data"]))
                        for part in requests[0] if part["type"] == "image"]
            if mode in {"plain", "mixed"}:
                assert any(text_payload.decode() in part for part in texts), texts
            if mode == "plain":
                assert pictures == [] and not (root / "requests").exists()
            else:
                assert pictures == [("image/png", image)], [(mime, len(data)) for mime, data in pictures]
                if not managed:
                    assert (root / "requests").read_text().splitlines() == ["fresh-PNG"]
            print(f"Claude native {mode} clipboard matched the expected model input", flush=True)
        finally:
            if process.poll() is None:
                os.killpg(process.pid, signal.SIGTERM)
                process.wait(timeout=5)
            os.close(master)
            server.shutdown()


if __name__ == "__main__":
    for scenario in ("image", "plain", "mixed"):
        verify(str(Path(sys.argv[1]).resolve()), scenario, "--managed" in sys.argv[2:])

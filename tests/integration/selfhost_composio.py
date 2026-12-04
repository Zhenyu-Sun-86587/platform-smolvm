"""Exercise first authorization and tools on a freshly installed Control Plane."""

import argparse
from contextlib import ExitStack
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import ssl
import subprocess
import tempfile
from threading import Thread
from urllib.parse import urlencode
from urllib.request import urlopen

from boxd_plan_cli_live import API
from m07_app_tools import ACCOUNT, AppProvider, KEY, SCHEMA, TOOL


def offer_consent(stack, provider):
    class ConsentHandler(BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path != "/consent" or not provider.authorization:
                self.send_error(404)
                return
            provider.account_active = True
            self.send_response(204)
            self.end_headers()

        def log_message(self, *_args):
            pass

    root = Path(stack.enter_context(tempfile.TemporaryDirectory(prefix="selfhost-composio-tls-")))
    cert, key = root / "cert.pem", root / "key.pem"
    subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                    "-subj", "/CN=127.0.0.1", "-addext", "subjectAltName=IP:127.0.0.1",
                    "-out", cert, "-keyout", key], check=True, capture_output=True)
    server = stack.enter_context(ThreadingHTTPServer(("127.0.0.1", 0), ConsentHandler))
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(cert, key)
    server.socket = tls.wrap_socket(server.socket, server_side=True)
    thread = Thread(target=server.serve_forever, daemon=True)
    thread.start()
    stack.callback(thread.join)
    stack.callback(server.shutdown)
    provider.account_active = False
    provider.consent_url = f"https://127.0.0.1:{server.server_port}/consent"
    return ssl.create_default_context(cafile=str(cert))


def verify(api, provider, consent):
    base = "integrations/composio"
    project = api.change("PUT", f"{base}/project", {"api_key": KEY, "base_url": provider.base_url})
    assert project["api_key_configured"] and project["base_url"] == provider.base_url, project
    conn = api.change("POST", f"{base}/connections", {"toolkit": "github", "alias": "fixture"}, statuses=(202,))
    assert conn["status"] == "pending" and conn["redirect_url"] == provider.consent_url, conn
    assert provider.authorization == {"toolkit": "github", "alias": "fixture", "callback_url": api.url + "/"}, provider.authorization
    connection_path = f"{base}/connections/{conn['id']}"
    assert api.get(connection_path)["status"] == "pending"

    with urlopen(conn["redirect_url"], context=consent, timeout=5) as response:
        assert response.status == 204
    active = api.get(connection_path)
    assert active["status"] == "active" and active["connected_account_id"] == ACCOUNT, active
    print("Verified public POST authorization, HTTPS consent and public GET refresh", flush=True)

    query = urlencode({"toolkit": "github", "connection": conn["id"]})
    catalogue = api.get(f"{base}/catalogue?{query}")
    tool, = catalogue["tools"]
    assert tool["slug"] == TOOL and tool["input_schema"] == SCHEMA["input_parameters"], tool
    args = {"repo": "selfhost-release", "limit": 5}
    result = api.change("POST", f"{base}/tools/{TOOL}/execute",
                        {"toolkit": "github", "connection": conn["id"], "schema_hash": tool["schema_hash"], "arguments": args})
    assert result["state"] == "completed" and result["data"] == {"seen": args}, result
    assert provider.inputs == [args], provider.inputs
    print("Verified catalogue schema, tool execution and provider arguments through the installed SDK", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--origin", required=True)
    parser.add_argument("--password-file", type=Path, required=True)
    parser.add_argument("--ca-file")
    options = parser.parse_args()
    api = API(options.origin, None, options.ca_file).owner_session("owner", options.password_file.read_text().strip())
    with ExitStack() as stack:
        provider = AppProvider()
        consent = offer_consent(stack, provider)
        provider.start(stack)
        verify(api, provider, consent)


if __name__ == "__main__":
    main()

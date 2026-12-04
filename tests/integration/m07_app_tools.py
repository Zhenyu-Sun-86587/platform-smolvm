"""Offline Composio HTTP provider and Guest app-tool contract for M07."""

from contextlib import closing
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import sqlite3
from threading import Thread
from urllib.parse import urlsplit
from urllib.request import Request, urlopen


TOOL = "GITHUB_LOOKUP_FIXTURE"
ACCOUNT = "ca_m07"
CONNECTION = "appconn_m07"
KEY = "m07-offline-composio"
SCHEMA = {
    "slug": TOOL,
    "name": "Look up a repository fixture",
    "toolkit": {"slug": "github", "name": "GitHub", "logo": "https://example.invalid/github.svg"},
    "version": "m07",
    "input_parameters": {
        "type": "object",
        "required": ["repo", "limit"],
        "properties": {
            "repo": {"type": "string", "description": "Repository name"},
            "limit": {"type": "integer", "description": "Result limit"},
        },
    },
}


class AppProvider(ThreadingHTTPServer):
    def __init__(self):
        super().__init__(("127.0.0.1", 0), AppHandler)
        self.inputs = []
        self.account_active = True
        self.consent_url = None
        self.authorization = None

    @property
    def base_url(self):
        return f"http://127.0.0.1:{self.server_port}"

    def start(self, stack):
        thread = Thread(target=self.serve_forever, daemon=True)
        thread.start()
        stack.callback(self.server_close)
        stack.callback(thread.join)
        stack.callback(self.shutdown)


class AppHandler(BaseHTTPRequestHandler):
    def reply(self, value, status=200):
        data = json.dumps(value).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def dispatch(self):
        if self.headers.get("X-API-Key") != KEY:
            return self.reply({"message": "Wrong fixture API key"}, 401)
        path = urlsplit(self.path).path.removeprefix("/api/v3.1")
        if path == f"/connected_accounts/{ACCOUNT}":
            if self.command == "DELETE":
                self.server.account_active = False
                return self.reply({"success": True})
            return self.reply({
                "id": ACCOUNT, "toolkit": {"slug": "github"},
                "auth_config": {"id": "ac_m07", "is_disabled": False},
                "status": "ACTIVE" if self.server.account_active else ("INITIATED" if self.server.authorization else "INACTIVE"),
                "is_disabled": False,
            })
        if path == "/tools":
            return self.reply({"items": [SCHEMA], "total_pages": 1, "current_page": 1, "total_items": 1})
        if path == f"/tools/{TOOL}":
            return self.reply(SCHEMA)
        if path == "/triggers_types":
            return self.reply({"items": [], "total_pages": 1})
        session = "/tool_router/session"
        if path == f"{session}/trs_m07/link" and self.command == "POST" and self.server.consent_url:
            self.server.authorization = self.body()
            return self.reply({"connected_account_id": ACCOUNT, "redirect_url": self.server.consent_url})
        if path in (session, f"{session}/trs_m07"):
            if self.command == "POST":
                body = self.body()
                accounts = body.get("connected_accounts")
                authorizing = self.server.consent_url and not self.server.account_active
                if (authorizing and accounts) or (not authorizing and accounts != {"github": [ACCOUNT]}):
                    return self.reply({"message": "Wrong session account"}, 400)
            return self.reply({
                "session_id": "trs_m07", "mcp": {"type": "http", "url": self.server.base_url + "/mcp"},
                "tool_router_tools": [], "config": {"user_id": "usr_m07"},
            }, 201 if self.command == "POST" else 200)
        if path == f"{session}/trs_m07/execute":
            body = self.body()
            if not self.server.account_active or body.get("tool_slug") != TOOL or body.get("account") != ACCOUNT:
                return self.reply({"message": "Wrong execution account or tool"}, 400)
            args = body["arguments"]
            self.server.inputs.append(args)
            return self.reply({"result_type": "completed", "data": {"seen": args}, "error": None, "log_id": "log_m07"})
        return self.reply({"message": f"Unexpected fixture path {path}"}, 404)

    def body(self):
        return json.loads(self.rfile.read(int(self.headers["Content-Length"])))

    do_GET = do_POST = do_DELETE = dispatch

    def log_message(self, *_args):
        pass


def authorize_fixture(platform):
    platform.change("integrations/composio/project", "m07-app-project", {"api_key": KEY}, method="PUT", status=200)
    # Seed an already authorized personal connection. Provider requests from
    # catalogue through revocation still go through the bundled Composio worker.
    db_path = platform.root / "platform/platform.db"
    with closing(sqlite3.connect(db_path, timeout=5)) as db, db:
        db.execute("""
            INSERT INTO composio_connections
             (id,organization_id,principal_id,provider_user_id,toolkit,alias,status,connected_account_id,
              authorize_key,authorize_request,expires_at,updated_at)
            SELECT ?,o.organization_id,i.principal_id,'usr_m07','github','fixture','active',?,'m07','{}',0,unixepoch()*1000
            FROM installation_owner i JOIN organization_members o ON o.principal_id=i.principal_id WHERE i.singleton=1""", (CONNECTION, ACCOUNT))


def verify_app_tools(platform, machine, ref, provider, workspace, install, write_guest):
    cli = ["/usr/local/bin/sandboxctl", "guest", "run"]
    run_path = f"{workspace}/lookup.run.ts"
    listed = platform.guest(ref, cli + ["tools", "search", "repository fixture"]).decode()
    assert TOOL in listed, listed
    help_text = platform.guest(ref, cli + ["tools", "tool", "github", TOOL, "--help"]).decode()
    assert "--repo" in help_text and "--limit" in help_text and "JSON integer, required" in help_text, help_text
    direct = platform.guest(ref, cli + ["tools", "tool", "github", TOOL, "--repo", "cli", "--limit", "3"])
    assert json.loads(direct)["seen"] == {"repo": "cli", "limit": 3}, direct

    write_guest(platform, ref, "lookup.run.ts", """
import { github } from "@sandbox-platform/tools/github"
const result = await github.lookupFixture({ repo: "script", limit: 7 })
console.log(result)
""")
    write_guest(platform, ref, "typecheck.ts", """
import { github } from "@sandbox-platform/tools/github"
void github.lookupFixture({ repo: "typed", limit: 2 })
// @ts-expect-error Typed schema requires a number.
void github.lookupFixture({ repo: "typed", limit: "two" })
""")
    platform.guest(ref, cli + ["tools", "types", workspace])
    platform.guest(ref, [f"{install}/bin/node", f"{install}/node_modules/typescript/lib/tsc.js", "--noEmit",
                         "--strict", "--skipLibCheck", "--target", "ES2022", "--module", "ESNext",
                         "--moduleResolution", "bundler", f"{workspace}/typecheck.ts"])
    scripted = platform.guest(ref, cli + [run_path])
    assert b"script" in scripted and b"limit: 7" in scripted, scripted
    assert provider.inputs == [{"repo": "cli", "limit": 3}, {"repo": "script", "limit": 7}], provider.inputs

    # The platform's /cancel API cancels pending authorizations. Disconnect
    # the active account at the provider, then observe the platform's refresh.
    revoke = Request(f"{provider.base_url}/api/v3.1/connected_accounts/{ACCOUNT}",
                     headers={"X-API-Key": KEY}, method="DELETE")
    with urlopen(revoke, timeout=5) as response:
        assert response.status == 200
    status = platform.app(f"integrations/composio/connections/{CONNECTION}")
    assert status["status"] == "expired" and not provider.account_active, status
    for args in (["tools", "tool", "github", TOOL, "--repo", "denied", "--limit", "1"], [run_path]):
        denied = platform.guest(ref, ["/bin/sh", "-ec", 'if "$@" 2>&1; then exit 7; fi', "expect-denial", *cli, *args])
        assert b"composio bind" in denied and machine.encode() in denied, denied
    assert len(provider.inputs) == 2, provider.inputs
    print("Verified Guest discovery, schema, Spec binding, typed script, exact provider arguments and revocation", flush=True)

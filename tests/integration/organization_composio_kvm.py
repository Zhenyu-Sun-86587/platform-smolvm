"""Authorize a named shared provider account and use it from a real Guest."""

import json
from urllib.parse import urlencode
from urllib.request import urlopen

from guest_automatic_identity_kvm import guest_request
from m07_app_tools import ACCOUNT, KEY, SCHEMA, TOOL
from managed_system_vsock import vsock_probe_binary, wait_for
from organization_fixture import organization_fixture


def exercise(platform, provider, consent):
    f = organization_fixture(platform)
    base = "integrations/composio"
    f.owner.change(f"{base}/project", {"api_key": KEY, "base_url": provider.base_url}, method="PUT", organization=f.primary)
    shared = f.admin.change(f"{base}/connections?scope=shared", {"toolkit": "github", "alias": "billing"},
                           organization=f.primary, status=202)
    assert shared["shared"] and shared["status"] == "pending", shared
    with urlopen(shared["redirect_url"], context=consent, timeout=5) as approved:
        assert approved.status == 204
    item = f.member.app(f"{base}/connections/{shared['id']}?scope=shared", organization=f.primary)
    assert item["connected_account_id"] == ACCOUNT and item["status"] == "active", item
    path = f"{base}/catalogue?" + urlencode({"toolkit": "github", "connection": "shared:billing"})
    f.member.app(path, organization=f.secondary, status=404)

    op = f.owner.change("machines", {
        "name": "organization-composio-shared", "template_id": "t_system", "boot_mode": "system",
        "runtime_instance_id": platform.serve_id, "start": True, "visibility": "shared",
        "resources": {"cpu_count": 1, "memory_mib": 512},
    }, organization=f.primary, status=202)
    mid = platform.complete(op)["machine_id"]
    _, execution = platform.context(mid)
    from types import SimpleNamespace
    binary = vsock_probe_binary(SimpleNamespace(probe=None, cc="cc"), platform.root)
    probe = platform.place_probe(execution, binary)
    wait_for((platform.relay_dir / (execution["incarnation_id"] + ".sock")).is_socket)

    def guest(method, path, expected=200, **options):
        status, raw = guest_request(platform, execution, probe, method, path, **options)
        assert status == expected, (path, status, expected)
        return json.loads(raw)

    token = guest("POST", "guest/credential", body={"action": "automation.run"})["token"]
    guest("GET", "guest/tools/catalogue?toolkit=github&connection=wrong", expected=404, token=token)
    catalogue = guest("GET", "guest/tools/catalogue?toolkit=github&connection=billing", token=token)
    tool, = catalogue["tools"]
    assert tool["slug"] == TOOL and tool["input_schema"] == SCHEMA["input_parameters"]
    args = {"repo": "organization-script", "limit": 7}
    executed = guest("POST", f"guest/tools/{TOOL}/execute", token=token, headers={
        "If-Control-Epoch": platform.epoch, "Idempotency-Key": "organization-composio-guest",
    }, body={"toolkit": "github", "connection": "billing", "schema_hash": tool["schema_hash"], "arguments": args})
    assert executed["state"] == "completed" and executed["data"] == {"seen": args}, executed
    assert provider.inputs == [args], provider.inputs
    f.admin.change(f"{base}/connections/{shared['id']}/cancel?scope=shared", {}, organization=f.primary)
    guest("GET", "guest/tools/catalogue?toolkit=github&connection=billing", expected=409, token=token)
    print("Organization 15 verified the named account, actual Guest tool execution, cross-organization denial and revocation")

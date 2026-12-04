"""Authorize a named shared provider account and use it from a real Guest."""

from base64 import b64decode
import json
from urllib.parse import urlencode
from urllib.request import urlopen

from m07_app_tools import ACCOUNT, KEY, TOOL
from managed_system_vsock import wait_for
from organization_fixture import organization_fixture, wait_for_organization_execution


def read_tool_output(exit_code, streams, denied=None):
    if denied is not None:
        assert exit_code != 0 and streams["stderr"], streams
        fault = json.loads(streams["stderr"])
        assert (fault.get("status"), fault["error"]["code"]) == denied, streams
        return None

    assert exit_code == 0, streams
    return json.loads(streams["stdout"])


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

    def shared_machine(organization, name):
        op = f.owner.change("machines", {
            "name": name, "template_id": "t_system", "boot_mode": "system",
            "runtime_instance_id": platform.serve_id, "start": True, "visibility": "shared",
            "resources": {"cpu_count": 1, "memory_mib": 512},
        }, organization=organization, status=202)
        result = f.owner.app(f"operations/{op['operation_id']}/wait?until=terminal",
                             organization=organization, timeout=175)
        assert result["state"] == "succeeded", result
        machine = result["machine_id"]
        execution = wait_for_organization_execution(platform, f.member, organization, machine)
        wait_for((platform.relay_dir / (execution["incarnation_id"] + ".sock")).is_socket, timeout=45)
        return machine

    def run_tool(organization, machine, connection, arguments, *, denied=None):
        machine_path = f"machines/{machine}"
        current = f.member.app(machine_path, organization=organization)
        script = 'exec /usr/local/bin/sandboxctl --json guest run tools tool --connection "$1" github "$2" --repo "$3" --limit "$4"'
        started = f.member.change(machine_path + "/execs", {
            "argv": ["/usr/sbin/runuser", "-u", "sandbox", "--", "/bin/sh", "-ec", script, "composio-fixture",
                     connection, TOOL, arguments["repo"], str(arguments["limit"])],
            "cwd": "/home/sandbox", "wait_seconds": 10, "timeout_seconds": 60,
        }, organization=organization, headers={"If-Match": f'"{current["revision"]}"'})
        output = f"execs/{started['exec_id']}/output"
        result = wait_for(lambda: value if (value := f.member.app(output, organization=organization))["done"] else None,
                          timeout=70)
        streams = {name: b"".join(b64decode(row["data"]) for row in result["output"] if row["stream"] == name)
                   for name in ("stdout", "stderr")}
        return read_tool_output(result["exit_code"], streams, denied)

    home = shared_machine(f.primary, "organization-composio-shared")
    foreign = shared_machine(f.secondary, "organization-composio-foreign")
    args = {"repo": "organization-script", "limit": 7}
    run_tool(f.primary, home, "wrong", args, denied=(404, "NOT_FOUND"))
    run_tool(f.secondary, foreign, "billing", args, denied=(404, "NOT_FOUND"))
    data = run_tool(f.primary, home, "billing", args)
    assert data == {"seen": args}, data
    assert provider.inputs == [args], provider.inputs
    revoked = f.admin.change(f"{base}/connections/{shared['id']}/cancel?scope=shared", {}, organization=f.primary)
    assert revoked["status"] == "canceled" and not provider.account_active, revoked
    run_tool(f.primary, home, "billing", args, denied=(409, "COMPOSIO_REAUTH_REQUIRED"))
    assert provider.inputs == [args], provider.inputs
    print("Organization 15 verified the named account, actual Guest tool execution, cross-organization denial and revocation")

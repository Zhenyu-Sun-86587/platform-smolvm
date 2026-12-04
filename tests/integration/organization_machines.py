"""Identity and machine visibility checks for managed_system_vsock's KVM fixture."""

import json
import os
import subprocess
from pathlib import Path

from managed_system_vsock import request
from organization_fixture import organization_fixture


def organization_machine_case(platform):
    f = organization_fixture(platform)
    ctl = platform.args.sandboxctl

    def create(account, name, organization, owner=None, visibility=None):
        body = dict(name=name, spec=dict(base="t_system"), boot_mode="system", start=True,
                    resources=dict(cpu_count=1, memory_mib=512), runtime_instance_id=platform.serve_id)
        if owner is not None:
            body["owner_principal_id"] = owner
        if visibility is not None:
            body["visibility"] = visibility
        op = account.change("machines", body, organization=organization, status=202)
        return complete(account, organization, op)["machine_id"]

    def complete(account, organization, op):
        result = account.app("operations/" + op["operation_id"] + "/wait", organization=organization, timeout=175)
        assert result["state"] == "succeeded", result
        return result

    def ids(account, org=None):
        return {item["machine_id"] for item in account.app("machines", organization=org)["items"]}

    def bearer(token, path, status=200):
        return request(platform.api_connection(), "GET", "/v1/" + path,
                       headers={"Authorization": "Bearer " + token}, status=status)[0]

    def fork(account, source, name, visibility=None):
        item = account.app("machines/" + source, organization=f.primary)
        body = dict(child_name=name, expected_generation=item["binding_generation"], require_independent=True)
        if visibility is not None:
            body["visibility"] = visibility
        op = account.change("machines/" + source + "/forks", body, organization=f.primary, status=202,
                            headers={"If-Match": f'"{item["revision"]}"'})
        result = complete(account, f.primary, op)
        return result["children"][0]["machine_id"]

    def paths(machine):
        return f"machines/{machine}"

    private = create(f.admin, "delegated-private", f.primary, owner=f.member.principal_id)
    outside = create(f.outsider, "outside-shared", f.secondary, visibility="shared")
    own = f.member.app(paths(private), organization=f.primary)
    assert own["owner_principal_id"] == f.member.principal_id and own["visibility"] == "private"
    f.admin.app(paths(private), organization=f.primary, status=404)
    f.owner.app(paths(private), organization=f.primary, status=404)
    f.outsider.app(paths(private), organization=f.secondary, status=404)
    f.admin.change(paths(private) + "/execs", {"argv": ["/bin/true"]}, organization=f.primary, status=404)
    f.admin.app(paths(private) + "/files?path=/etc/hostname", organization=f.primary, status=404)
    f.member.change(paths(private) + "/execs", {"argv": ["/bin/true"]}, organization=f.primary)

    execution = platform.native("/machines/" + own["runtime_name"] + "/execution")
    profile = "/home/sandbox/.codex/auth.json"
    platform.guest(execution, ["/bin/sh", "-ec", 'install -d -o sandbox -g sandbox /home/sandbox/.codex; printf "{}" >"$1"', "profile", profile])
    f.member.change(paths(private) + "/visibility", {"visibility": "shared"}, method="PATCH", organization=f.primary)
    platform.guest(execution, ["/usr/bin/test", "!", "-e", profile])
    assert private in ids(f.admin, f.primary) and private in ids(f.owner, f.primary)
    assert private not in ids(f.outsider, f.secondary)

    child_private = fork(f.admin, private, "private-fork")
    child_shared = fork(f.admin, private, "shared-fork", "shared")
    assert {private, child_private, child_shared} <= ids(f.admin, f.primary)
    assert {private, child_shared} <= ids(f.member, f.primary) and child_private not in ids(f.member, f.primary)
    assert ids(f.outsider, f.secondary) == {outside}
    for child in (child_private, child_shared):
        view = f.admin.app(paths(child), organization=f.primary)
        child_exec = platform.native("/machines/" + view["runtime_name"] + "/execution")
        platform.guest(child_exec, ["/usr/bin/test", "!", "-e", profile])

    # A machine assigned to the member becomes a shared Guest under that
    # member's own authority when the member opts in through the normal API.
    f.member.change(paths(private) + "/guest-access", {"enabled": True}, organization=f.primary)
    guest_source = """
import sys
from sandbox_platform import GuestClient, PlatformError
allowed, private, outside = sys.argv[1:]
with GuestClient() as guest:
    guest.exec(allowed, ["/bin/true"])
    for blocked in (private, outside):
        try:
            guest.exec(blocked, ["/bin/true"])
        except PlatformError as error:
            assert error.status in (401, 403, 404), error
        else:
            raise AssertionError("guest reached a machine outside its grants")
"""
    platform.guest(execution, ["/opt/sandbox-automation/python/bin/python3", "-c", guest_source,
                               child_shared, child_private, outside])

    key = f.admin.change(f"organizations/{f.primary}/keys", {"label": "READ", "access": "read"})
    bearer(key["token"], paths(child_shared))
    bearer(key["token"], paths(child_private), 404)
    bearer(key["token"], paths(outside), 404)

    if ctl is not None:
        cli_token = f.member.change("tokens", {"label": "fixture-cli", "scope": {"access": "manage"}})["token"]
        env = dict(os.environ, SANDBOX_TOKEN=cli_token)

        def cli(*args):
            return json.loads(subprocess.check_output([ctl, "--url", platform.origin, "--json", *args], env=env))

        organization_name = next(item["name"] for item in f.member.app("organizations")["items"]
                                 if item["organization_id"] == f.secondary)
        cli("organization", "use", organization_name)
        assert {item["machine_id"] for item in cli("machines", "list")["items"]} == {outside}
        assert private in {item["machine_id"] for item in cli("--organization", f.primary, "machines", "list")["items"]}
        assert cli("organization", "current")["organization_id"] == f.secondary
        assert private in ids(f.member_device)
        payload = dict(origin=platform.origin, token=cli_token, primary=f.primary, outside=outside, shared=private,
                       secondaryName=organization_name, username=f.member_username, password=f.member.password)
        if python := os.environ.get("ORGANIZATION_SDK_PYTHON"):
            script = """
import json, sys
from sandbox_platform import Client
data = json.load(sys.stdin)
with Client(data["origin"], data["token"]) as client, client.with_organization(data["primary"]) as scoped:
    def ids(c): return {item["machine_id"] for item in c.machines.list()}
    assert ids(client) == {data["outside"]}
    assert data["shared"] in ids(scoped)
    assert ids(client) == {data["outside"]}
"""
            subprocess.run([python, "-c", script], input=json.dumps(payload), text=True, check=True, timeout=60)
        if node := os.environ.get("ORGANIZATION_SDK_NODE"):
            driver = Path(__file__).with_name("organization-clients.mjs")
            for mode, required in (("sdk", ("ORGANIZATION_TS_SDK",)), ("web", ("PLAYWRIGHT_CORE", "CHROMIUM"))):
                if all(os.environ.get(key) for key in required):
                    subprocess.run([node, driver, mode], input=json.dumps(payload), text=True, check=True, timeout=180)


    f.member.change(paths(private) + "/visibility", {"visibility": "private"}, method="PATCH", organization=f.primary)
    f.admin.app(paths(private), organization=f.primary, status=404)
    f.member.app(paths(private), organization=f.primary)
    platform.guest(execution, ["/opt/sandbox-automation/python/bin/python3", "-c", """
import sys
from sandbox_platform import GuestClient, PlatformError
with GuestClient() as guest:
    try:
        guest.exec(sys.argv[1], ["/bin/true"])
    except PlatformError as error:
        assert error.status in (401, 403, 404), error
    else:
        raise AssertionError("the private source kept its shared access")
""", child_shared])
    f.owner.change(f"organizations/{f.primary}/members/{f.admin.principal_id}", method="DELETE")
    bearer(key["token"], paths(child_shared))
    f.owner.change(f"organizations/{f.primary}/keys/{key['token_id']}", method="DELETE")
    bearer(key["token"], paths(child_shared), 401)
    print("Verified delegated ownership, private and shared Fork, Guest SDK authority, key revocation and device selection.")

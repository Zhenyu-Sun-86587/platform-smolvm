"""Organization variables, machine-bound secrets, and personal Agent login in real guests."""

from base64 import b64decode
from uuid import uuid4

from managed_system_vsock import wait_for
from organization_fixture import organization_fixture


def exercise(platform):
    f = organization_fixture(platform)
    run = uuid4().hex[:8]

    def complete(actor, org, op):
        result = actor.app(f"operations/{op['operation_id']}/wait?until=terminal", organization=org, timeout=175)
        assert result["state"] == "succeeded", result
        return result

    def create(actor, org, label, visibility="private"):
        return complete(actor, org, actor.change("machines", {
            "name": f"access-{run}-{label}", "template_id": "t_system", "boot_mode": "system",
            "runtime_instance_id": platform.serve_id, "start": True, "visibility": visibility,
            "resources": {"cpu_count": 1, "memory_mib": 512},
        }, organization=org, status=202))["machine_id"]

    def command(actor, org, machine, shell, *, expected=200):
        path = f"machines/{machine}"
        current = actor.app(path, organization=org)
        reply = actor.change(path + "/execs", {"argv": ["/bin/sh", "-ec", shell], "wait_seconds": 10},
                             organization=org, headers={"If-Match": f'"{current["revision"]}"'}, status=expected)
        if expected != 200:
            return None
        output = f"execs/{reply['exec_id']}/output"
        result = wait_for(lambda: value if (value := actor.app(output, organization=org))["done"] else None)
        assert result["exit_code"] == 0, result
        return b"".join(b64decode(row["data"]) for row in result["output"] if row["stream"] == "stdout")

    def entry(reference, value=None):
        before = f.admin.app("environment", organization=f.primary)["revision"]
        return f.admin.change("environment/" + reference, {"value": value} if value is not None else None,
                              method="PUT" if value is not None else "DELETE", organization=f.primary,
                              headers={"If-Match": f'"{before}"'})

    shared = create(f.admin, f.primary, "shared", "shared")
    private = create(f.member, f.primary, "private")
    foreign = create(f.member, f.secondary, "foreign")
    entry("env/shared/ORG_TEST_COLOR", "green")
    secret = f"organization-test-secret-{run}"
    entry("secret/unattached/ORG_TEST_KEY", secret)
    env_path = f"machines/{shared}/environment"
    view = f.admin.app(env_path, organization=f.primary)
    f.admin.change(env_path, {"bindings": {"ORG_TEST_KEY": {
        "kind": "secret", "name": "ORG_TEST_KEY", "scope": "unattached",
    }}}, method="PUT", organization=f.primary, headers={"If-Match": f'"{view["revision"]["machine"]}"'})
    probe = 'printf "%s|%s" "${ORG_TEST_COLOR-absent}" "${ORG_TEST_KEY-absent}"'
    assert command(f.member, f.primary, shared, probe) == f"green|{secret}".encode()
    assert command(f.member, f.primary, private, probe) == b"absent|absent"
    assert command(f.member, f.secondary, foreign, probe) == b"absent|absent"
    f.member.app(f"machines/{shared}", organization=f.secondary, status=404)
    f.member.app("environment", organization=f.primary, status=403)
    assert secret not in str(f.admin.app("environment", organization=f.primary))
    assert f.owner.app("environment", organization=f.secondary)["items"] == []
    entry("secret/unattached/ORG_TEST_KEY", secret + "-rotated")
    assert command(f.member, f.primary, shared, probe) == f"green|{secret}-rotated".encode()
    entry("secret/unattached/ORG_TEST_KEY")
    assert command(f.member, f.primary, shared, probe) == b"green|absent"

    payload = {"method": "import", "credentials_json": {
        "tokens": {"id_token": "fixture", "access_token": run, "refresh_token": "fixture", "account_id": "fixture"},
    }}
    f.member.change("agent-accounts/codex/complete", payload, organization=f.primary)
    auth_path = "/home/sandbox/.codex/auth.json"
    login = f"test ! -e {auth_path} || grep -q {run} {auth_path} && printf '%s' \"$(test -s {auth_path} && echo login || echo empty)\""
    assert command(f.member, f.primary, private, login) == b"login"
    assert command(f.member, f.primary, shared, login) == b"empty"
    assert command(f.member, f.secondary, foreign, login) == b"empty"
    status = f.member.app("agent-accounts", organization=f.secondary)["items"]
    assert all(not row["connected"] for row in status)
    patch = {"visibility": "shared"}
    f.member.change(f"machines/{private}/visibility", patch, organization=f.primary, method="PATCH")
    assert command(f.admin, f.primary, private, login) == b"empty"

    source = f"machines/{shared}"
    metadata = f.member.app(source, organization=f.primary)
    fork = f.member.change(source + "/fork", {
        "child_name": f"access-{run}-fork", "expected_generation": metadata["binding_generation"],
    }, organization=f.primary, headers={"If-Match": f'"{metadata["revision"]}"'}, status=202)
    result = complete(f.member, f.primary, fork)
    child = result["result"]["child_machine_id"]
    assert command(f.member, f.primary, child, login) == b"login"
    f.admin.app(f"machines/{child}", organization=f.primary, status=404)
    print("Organization 13, 14 and 17: shared variables, exact secret grants, rotation, revocation and private Agent login")

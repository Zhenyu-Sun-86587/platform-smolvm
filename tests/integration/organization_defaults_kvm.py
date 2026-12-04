"""Organization policy checks on two organizations in one isolated KVM installation."""

from concurrent.futures import ThreadPoolExecutor
import json
import socket

from authorized_services_kvm import SERVICE_PORT, wait_for
from organization_fixture import organization_fixture
from sdk_bot_ingress_fixture import GUEST_HTTP, navigation


def scenario(platform, quota=False):
    fixture = organization_fixture(platform)
    primary, secondary = fixture.primary, fixture.secondary
    owner, member = fixture.owner, fixture.member

    def accepted(operation, org=primary, account=member):
        result = account.app(f"operations/{operation['operation_id']}/wait?until=terminal", organization=org, timeout=175)
        assert result["state"] == "succeeded", result
        return result

    def launch(name, org=primary, *, resources=None, lifecycle=None, start=True, wait=True):
        body = {
            "name": name, "template_id": "t_system", "boot_mode": "system",
            "runtime_instance_id": platform.serve_id, "start": start,
        }
        if resources is not None:
            body["resources"] = resources
        if lifecycle is not None:
            body["lifecycle_policy"] = lifecycle
        op = member.change("machines", body, organization=org, status=202)
        if wait:
            accepted(op, org)
        return op

    def machine(mid, org=primary):
        return member.app(f"machines/{mid}", organization=org)

    def lifecycle(mid, org=primary):
        return member.app(f"machines/{mid}/lifecycle", organization=org)

    def defaults(org, **values):
        return owner.change(f"organizations/{org}/defaults", values, method="PATCH", organization=org)

    def revision(value):
        return {"If-Match": f'"{value}"'}

    def execution(mid, org=primary):
        return platform.native(f"/machines/{machine(mid, org)['runtime_name']}/execution")

    def snapshots(mid, alias, org=primary, marker=None):
        if marker is not None:
            platform.guest(execution(mid, org), ["/bin/sh", "-c", 'printf %s "$1" >/run/org-snapshot-marker', "marker", marker])
        view = machine(mid, org)
        completed = accepted(member.change(f"machines/{mid}/snapshots",
            {"name": alias, "purpose": "clone", "capture_mode": "vm", "expected_generation": view["binding_generation"]},
            organization=org, status=202, headers=revision(view["revision"])), org)
        return completed["result"]["snapshot_id"]

    primary_defaults = dict(cpu_count=2, memory_mib=768, idle_ignore_outbound=True, keep_snapshot_versions=2)
    defaults(primary, **primary_defaults, bot_protection="on")
    defaults(secondary, cpu_count=1, memory_mib=512, idle_ignore_outbound=False, keep_snapshot_versions=1)
    first = launch("org-default-machine")["machine_id"]
    custom = launch("org-override-machine", resources={"cpu_count": 1, "memory_mib": 640},
                    lifecycle={"activity": {"protect_outbound_connections": True}})["machine_id"]
    other = launch("other-org-machine", secondary)["machine_id"]
    for mid, org, cpu, memory, protected in (
        (first, primary, 2, 768, False), (custom, primary, 1, 640, True), (other, secondary, 1, 512, True),
    ):
        view = machine(mid, org)
        assert (view["resources"]["cpu_count"], view["resources"]["memory_mib"]) == (cpu, memory), view
        status = wait_for(lambda: (p := lifecycle(mid, org))["applied_revision"] == p["desired_revision"] and p)
        assert status["applied"]["activity"]["protect_outbound_connections"] is protected, status

    # A private capture remains private after sharing the source.
    private = snapshots(first, "private-dev")
    team = owner.change(f"organizations/{primary}/teams", {"name": "Development"}, organization=primary)["team_id"]
    team_path = f"organizations/{primary}/teams/{team}"
    owner.change(f"{team_path}/members/{member.principal_id}", {"role": "member"}, method="PUT", organization=primary)
    denied = owner.change(team_path + "/default-snapshot", {"snapshot_name": "private-dev"},
                          method="PUT", organization=primary, status=404)
    assert denied["error"]["code"] == "NOT_FOUND", denied
    for mid, org in ((first, primary), (other, secondary)):
        view = machine(mid, org)
        member.change(f"machines/{mid}/visibility", {"visibility": "shared"}, method="PATCH",
                      organization=org, headers=revision(view["revision"]))
    sources = [snapshots(first, "dev-base", marker=f"source-{n}") for n in range(3)]
    second_sources = [snapshots(other, "dev-base", secondary) for _ in range(2)]
    owner.change(team_path + "/default-snapshot", {"snapshot_name": "dev-base"}, method="PUT", organization=primary)
    fixture.admin.app(f"snapshots/{private}", organization=primary, status=404)
    member.app(f"snapshots/{sources[-1]}", organization=secondary, status=404)

    def retained(org, versions):
        observed = member.app("snapshot-names/dev-base/versions", organization=org)
        ids = {item["snapshot_id"] for item in observed["items"]}
        return observed["current_snapshot_id"] == versions[-1] and ids == set(versions)

    wait_for(lambda: retained(primary, sources[-2:]) and retained(secondary, second_sources[-1:]), timeout=150)
    for name, fields, marker in (
        ("org-team-default", {}, b"source-2"),
        ("org-team-override", {"from_snapshot": "dev-base@" + sources[-2]}, b"source-1"),
    ):
        op = accepted(member.change("machines", {"name": name, **fields}, organization=primary, status=202))
        assert platform.guest(execution(op["machine_id"]), ["cat", "/run/org-snapshot-marker"]) == marker, op

    defaults(primary, cpu_count=3, idle_ignore_outbound=False)
    assert machine(first)["resources"]["cpu_count"] == 2
    status = wait_for(lambda: (p := lifecycle(first))["applied_revision"] == p["desired_revision"] and p)
    assert status["applied"]["activity"]["protect_outbound_connections"] is True, status

    # Hold a TCP socket from each Guest to the host-side private gateway while
    # both machines use the same idle window. Only the per-machine override
    # should keep its Guest running once the organization ignores outbound.
    refs = {first: execution(first), custom: execution(custom)}
    endpoint = json.loads(platform.guest(refs[first], ["ip", "-4", "-j", "route", "show", "default"]))
    gateway = endpoint[0]["gateway"]
    with socket.create_server((gateway, 0)) as listener:
        listener.settimeout(25)
        ports = []
        for mid, label in ((first, "inherit"), (custom, "override")):
            platform.guest(refs[mid], ["systemd-run", "--unit=org-outbound-"+label, "/usr/bin/perl",
                "-MIO::Socket::INET", "-e", '$s=IO::Socket::INET->new(PeerAddr=>$ARGV[0],PeerPort=>$ARGV[1],Proto=>"tcp") or die $!; sleep 120',
                gateway, str(listener.getsockname()[1])])
            connection, _ = listener.accept()
            ports.append(connection)
        try:
            defaults(primary, idle_ignore_outbound=True)
            for mid in (first, custom):
                observed = machine(mid)
                applied = lifecycle(mid)
                accepted(member.change(f"machines/{mid}", {"expected_generation": observed["binding_generation"],
                    "expected_policy_revision": applied["desired_revision"],
                    "lifecycle_policy": {"auto_standby": True, "standby_after_seconds": 12, "min_running_after_wake_seconds": 0,
                                         "auto_hibernate": False}},
                    method="PATCH", organization=primary, status=202, headers=revision(observed["revision"])))
            wait_for(lambda: machine(first)["power_state"] == "standby", timeout=80)
            assert machine(custom)["power_state"] == "running"
        finally:
            for connection in ports:
                connection.close()
    # Re-enter running without relying on the denied HTTPS request below.
    observed = machine(first)
    accepted(member.change(f"machines/{first}/resume", {"expected_generation": observed["binding_generation"]},
                           organization=primary, status=202, headers=revision(observed["revision"])))
    observed = machine(first)
    applied = lifecycle(first)
    accepted(member.change(f"machines/{first}", {"expected_generation": observed["binding_generation"],
        "expected_policy_revision": applied["desired_revision"], "lifecycle_policy": {"auto_standby": False}},
        method="PATCH", organization=primary, status=202, headers=revision(observed["revision"])))

    # The configured mode is used by the same default HTTPS route that
    # forwards to the Guest service.
    target = f"machines/{first}"
    _, guest = platform.context(first)
    platform.guest(guest, ["systemd-run", "--unit=org-default-http", "/usr/bin/perl", "-e", GUEST_HTTP, str(SERVICE_PORT)])
    wait_for(lambda: f":{SERVICE_PORT:04X}".encode() in platform.guest(guest, ["cat", "/proc/net/tcp"]))
    host = f"vm-{first.removeprefix('m_')}.{platform.gateway['apps_domain']}"
    settings = member.app(target + "/ingress", organization=primary)["settings"]
    member.change(target + "/ingress/settings", {"https_mode": "manual", "https_port": SERVICE_PORT, "https_protocol": "http"},
                  method="PUT", organization=primary, headers=revision(settings["revision"]))
    assert navigation(platform, host, "org-on")[:2] == (503, "not_started")
    defaults(primary, bot_protection="sleep_only")
    assert navigation(platform, host, "org-running")[0] == 200
    observed = machine(first)
    accepted(member.change(target + "/standby", {"expected_generation": observed["binding_generation"]},
                           organization=primary, status=202, headers=revision(observed["revision"])))
    assert navigation(platform, host, "org-sleep")[:2] == (503, "not_started")
    assert machine(first)["power_state"] == "standby"
    defaults(primary, bot_protection="off")
    assert navigation(platform, host, "org-off")[0] == 200
    settings = member.app(target + "/ingress", organization=primary)["settings"]
    member.change(target + "/ingress/settings", {"bot_protection": "off"}, method="PUT",
                  organization=primary, headers=revision(settings["revision"]))
    defaults(primary, bot_protection="on")
    assert navigation(platform, host, "org-override")[0] == 200

    backup_path = f"machines/{custom}/backups"
    member.change(backup_path + "/schedule", {"interval_seconds": 120, "retention_seconds": 600}, method="PUT", organization=primary)
    defaults(primary, backup_schedule={"interval_seconds": 10, "retention_seconds": 300})
    assert member.app(backup_path + "/schedule", organization=primary)["interval_seconds"] == 120
    assert not member.app(f"machines/{other}/backups/schedule", organization=secondary)["enabled"]

    def scheduled():
        result = member.app(target + "/backups", organization=primary)
        return any(item["trigger"] == "schedule" and item["state"] == "succeeded" for item in result["items"])

    wait_for(scheduled, timeout=150)
    defaults(primary, backup_schedule=None)
    print(json.dumps({"case": "organization-defaults", "checks": [7, 22, 23, 24, 25, 26]}), flush=True)

    if quota:
        quota_scenario(fixture, launch, accepted, machine)


def quota_scenario(fixture, launch, accepted, machine):
    primary, owner, member = fixture.primary, fixture.owner, fixture.member
    path = f"organizations/{primary}/machine-quota"
    observed = member.app(path, organization=primary)
    for number in range(observed["limit"] - observed["used"] - 1):
        launch(f"quota-stopped-{number}", start=False)
    body = {"template_id": "t_system", "boot_mode": "system", "runtime_instance_id": fixture.owner.platform.serve_id, "start": False}

    def compete(n):
        from uuid import uuid4
        platform = fixture.owner.platform
        headers = {"Origin": platform.origin, "Cookie": member.cookie, "X-CSRF-Token": member.csrf,
                   "X-Sandbox-Organization": primary, "If-Control-Epoch": platform.epoch,
                   "Idempotency-Key": str(uuid4())}
        with platform.api_connection() as conn:
            conn.request("POST", "/v1/machines", json.dumps({**body, "name": f"quota-race-{n}"}),
                         {"Content-Type": "application/json", **headers})
            response = conn.getresponse()
            return response.status, json.load(response)

    with ThreadPoolExecutor(max_workers=2) as pool:
        race = dict(pool.map(compete, (1, 2)))
    assert set(race) == {202, 429}, race
    final = accepted(race[202])
    assert race[429]["error"]["used"] == race[429]["error"]["limit"] == observed["limit"]
    mid = final["machine_id"]
    view = machine(mid)
    accepted(member.change(f"machines/{mid}", {"expected_generation": view["binding_generation"]}, method="DELETE",
                           organization=primary, status=202, headers={"If-Match": f'"{view["revision"]}"'}))
    launch("quota-freed", start=False)
    increase = owner.change(path + "/requests", {"requested_limit": observed["limit"] + 1}, organization=primary)
    owner.change(f"operator/{path}/requests/{increase['id']}/decision", {"approve": True}, organization=primary)
    launch("quota-approved", start=False)
    updated = member.app(path, organization=primary)
    assert updated["used"] == updated["limit"] == observed["limit"] + 1, updated
    print(json.dumps({"case": "organization-quota", "checks": [29], "used": updated["used"], "limit": updated["limit"]}), flush=True)

"""Organization policies and quota on fresh KVM installations."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
import json
import sqlite3
from uuid import uuid4

from authorized_services_kvm import SERVICE_PORT, wait_for
from organization_fixture import ORGANIZATION_HEADER, organization_fixture
from sdk_bot_ingress_fixture import GUEST_HTTP, navigation


def revision(value):
    return {"If-Match": f'"{value}"'}


def machine(account, organization, mid):
    return account.app(f"machines/{mid}", organization=organization)


def accepted(account, organization, operation):
    result = account.app(f"operations/{operation['operation_id']}/wait?until=terminal",
                         organization=organization, timeout=175)
    assert result["state"] == "succeeded", result
    return result


def launch(platform, account, organization, name, *, resources=None, policy=None, start=True):
    body = {
        "name": name, "template_id": "t_system", "boot_mode": "system",
        "runtime_instance_id": platform.serve_id, "start": start,
        "lifecycle_policy": {"auto_standby": False, "auto_hibernate": False, **(policy or {})},
    }
    if resources is not None:
        body["resources"] = resources
    op = account.change("machines", body, organization=organization, status=202)
    return accepted(account, organization, op)["machine_id"]


def mutate_machine(account, organization, mid, method, suffix="", **body):
    view = machine(account, organization, mid)
    operation = account.change(f"machines/{mid}{suffix}", {
        **body, "expected_generation": view["binding_generation"],
    }, method=method, organization=organization, status=202, headers=revision(view["revision"]))
    return accepted(account, organization, operation)


def execution(platform, account, organization, mid):
    view = machine(account, organization, mid)
    return platform.native(f"/machines/{view['runtime_name']}/execution")


def effective_policy(account, organization, mid):
    def applied():
        status = account.app(f"machines/{mid}/lifecycle", organization=organization)
        if status.get("applied") and status["applied_revision"] == status["desired_revision"]:
            return status
    return wait_for(applied, timeout=45)


def set_lifecycle(account, organization, mid, **patch):
    prior = effective_policy(account, organization, mid)
    mutate_machine(account, organization, mid, "PATCH",
                   expected_policy_revision=prior["desired_revision"], lifecycle_policy=patch)
    return effective_policy(account, organization, mid)


def check_compute(account, organization, mid, cpu, memory, protects_outbound):
    view = machine(account, organization, mid)
    assert (view["resources"]["cpu_count"], view["resources"]["memory_mib"]) == (cpu, memory), view
    status = effective_policy(account, organization, mid)
    assert status["applied"]["activity"]["protect_outbound_connections"] is protects_outbound, status


LISTENER = r'''
use strict;
use IO::Socket::INET;
my $server = IO::Socket::INET->new(LocalPort => $ARGV[0], Listen => 1, Proto => "tcp", ReuseAddr => 1) or die $!;
alarm 240;
my $peer = $server->accept() or die $!;
my $challenge = <$peer>;
die "unexpected handshake" unless defined($challenge) && $challenge eq "organization-outbound\n";
syswrite($peer, "receipt\n") == 8 or die $!;
sleep 220;
'''

CLIENT = r'''
use strict;
use IO::Socket::INET;
my $peer = IO::Socket::INET->new(PeerAddr => $ARGV[0], PeerPort => $ARGV[1], Proto => "tcp", Timeout => 8) or die $!;
alarm 240;
syswrite($peer, "organization-outbound\n") == 22 or die $!;
my $receipt = <$peer>;
die "unexpected receipt" unless defined($receipt) && $receipt eq "receipt\n";
chomp $receipt;
open(my $file, ">", $ARGV[2]) or die $!;
print {$file} $receipt;
close($file);
sleep 220;
'''


def outbound_check(platform, member, organization, first, custom, defaults):
    refs = {mid: execution(platform, member, organization, mid) for mid in (first, custom)}
    port = SERVICE_PORT + 5
    marker = "/run/organization-outbound-connected"

    def endpoint(mid):
        record = member.app(f"machines/{mid}/network", organization=organization)
        if record.get("state") == "published":
            return record.get("private_ipv4")

    addresses = {mid: wait_for(lambda: endpoint(mid), timeout=45) for mid in refs}
    assert addresses[first] != addresses[custom], addresses
    for ref in refs.values():
        platform.guest(ref, ["systemd-run", "--unit=organization-idle-listener", "/usr/bin/perl", "-e", LISTENER, str(port)])
        wait_for(lambda: f":{port:04X} ".encode() in platform.guest(ref, ["cat", "/proc/net/tcp"]))
    for source, target in ((first, custom), (custom, first)):
        platform.guest(refs[source], ["systemd-run", "--unit=organization-idle-client",
                       "/usr/bin/perl", "-e", CLIENT, addresses[target], str(port), marker])
        wait_for(lambda: platform.guest(refs[source], ["cat", marker]) == b"receipt",
                 timeout=20, retry=(RuntimeError, OSError))

    # Both machines have one established inbound and one outbound TCP socket.
    # Ignore inbound as an idle criterion so the outbound rule decides.
    for mid in refs:
        set_lifecycle(member, organization, mid, auto_standby=True, standby_after_seconds=12,
                      min_running_after_wake_seconds=0, activity={"protect_inbound_connections": False})

    def protects(mid):
        status = member.app(f"machines/{mid}/lifecycle", organization=organization)
        blockers = status.get("effective_blockers") or []
        return any(blocker in blockers for blocker in ("guest:outbound", "host:outbound"))

    wait_for(lambda: protects(first) and protects(custom), timeout=35)
    defaults(organization, idle_ignore_outbound=True)
    status = effective_policy(member, organization, first)
    assert status["applied"]["activity"]["protect_outbound_connections"] is False, status
    wait_for(lambda: machine(member, organization, first)["power_state"] == "standby", timeout=60)
    assert machine(member, organization, custom)["power_state"] == "running" and protects(custom)
    set_lifecycle(member, organization, first, auto_standby=False)
    mutate_machine(member, organization, first, "POST", "/wake")
    awake = machine(member, organization, first)
    assert awake["power_state"] == "running", awake


def scenario(platform, quota=False):
    fixture = organization_fixture(platform)
    if quota:
        quota_scenario(platform, fixture)
        return

    primary, secondary = fixture.primary, fixture.secondary
    owner, member = fixture.owner, fixture.member

    def defaults(org, **values):
        return owner.change(f"organizations/{org}/defaults", values, method="PATCH", organization=org)

    def capture(mid, org, alias, marker=None):
        ref = execution(platform, member, org, mid)
        if marker is not None:
            platform.guest(ref, ["/bin/sh", "-c", 'printf %s "$1" >/run/org-snapshot-marker', "marker", marker])
        return mutate_machine(member, org, mid, "POST", "/snapshots", name=alias, purpose="clone",
                              capture_mode="vm")["result"]["snapshot_id"]

    def share(mid, org):
        view = machine(member, org, mid)
        member.change(f"machines/{mid}/visibility", {"visibility": "shared"}, method="PATCH",
                      organization=org, headers=revision(view["revision"]))

    defaults(primary, cpu_count=2, memory_mib=768, idle_ignore_outbound=True, keep_snapshot_versions=2, bot_protection="on")
    defaults(secondary, cpu_count=1, memory_mib=512, idle_ignore_outbound=False, keep_snapshot_versions=1)
    first = launch(platform, member, primary, "org-default-machine")
    check_compute(member, primary, first, 2, 768, False)
    private = capture(first, primary, "private-dev")
    team = owner.change(f"organizations/{primary}/teams", {"name": "Development"}, organization=primary)["team_id"]
    team_path = f"organizations/{primary}/teams/{team}"
    owner.change(f"{team_path}/members/{member.principal_id}", {"role": "member"}, method="PUT", organization=primary)
    denied = owner.change(team_path + "/default-snapshot", {"snapshot_name": "private-dev"},
                          method="PUT", organization=primary, status=404)
    assert denied["error"]["code"] == "NOT_FOUND", denied
    share(first, primary)
    sources = [capture(first, primary, "dev-base", marker=f"source-{n}") for n in range(3)]
    other = launch(platform, member, secondary, "other-org-machine")
    check_compute(member, secondary, other, 1, 512, True)
    share(other, secondary)
    second_sources = [capture(other, secondary, "dev-base") for _ in range(2)]
    owner.change(team_path + "/default-snapshot", {"snapshot_name": "dev-base"}, method="PUT", organization=primary)
    fixture.admin.app(f"snapshots/{private}", organization=primary, status=404)
    member.app(f"snapshots/{sources[-1]}", organization=secondary, status=404)

    def retained(org, versions):
        observed = member.app("snapshot-names/dev-base/versions", organization=org)
        ids = {item["snapshot_id"] for item in observed["items"]}
        return observed["current_snapshot_id"] == versions[-1] and ids == set(versions)

    wait_for(lambda: retained(primary, sources[-2:]) and retained(secondary, second_sources[-1:]), timeout=150)
    print(json.dumps({"case": "organization-defaults", "snapshot_versions_by_organization": [2, 1]}), flush=True)

    backup_path = f"machines/{first}/backups"
    defaults(primary, backup_schedule={"interval_seconds": 25, "retention_seconds": 300})
    assert not member.app(f"machines/{other}/backups/schedule", organization=secondary)["enabled"]

    def scheduled():
        result = member.app(backup_path, organization=primary)
        return any(item["trigger"] == "schedule" and item["state"] == "ready" for item in result["items"])

    wait_for(scheduled, timeout=150)
    member.change(backup_path + "/schedule", {"interval_seconds": 120, "retention_seconds": 600}, method="PUT", organization=primary)
    defaults(primary, backup_schedule={"interval_seconds": 40, "retention_seconds": 300})
    assert member.app(backup_path + "/schedule", organization=primary)["interval_seconds"] == 120
    defaults(primary, backup_schedule=None)
    member.change(backup_path + "/schedule", {}, method="DELETE", organization=primary)

    def backups_idle():
        result = member.app(backup_path, organization=primary)
        return all(item["state"] in ("ready", "deleted", "failed", "cancelled") for item in result["items"])

    wait_for(backups_idle, timeout=120)
    mutate_machine(member, secondary, other, "DELETE")

    # Reclaim each working copy before starting the next. A retained
    # StatePoint stays independently available after the copy is deleted.
    for name, fields, marker in (
        ("org-team-default", {}, b"source-2"),
        ("org-team-override", {"from_snapshot": "dev-base@" + sources[-2]}, b"source-1"),
    ):
        op = accepted(member, primary, member.change("machines", {"name": name, **fields}, organization=primary, status=202))
        copy = op["machine_id"]
        ref = execution(platform, member, primary, copy)
        wait_for(lambda: platform.guest(ref, ["cat", "/run/org-snapshot-marker"]) == marker,
                 timeout=30, retry=(RuntimeError, OSError))
        mutate_machine(member, primary, copy, "DELETE")

    defaults(primary, cpu_count=3, idle_ignore_outbound=False)
    check_compute(member, primary, first, 2, 768, True)
    custom = launch(platform, member, primary, "org-override-machine", resources={"cpu_count": 1, "memory_mib": 640},
                    policy={"activity": {"protect_outbound_connections": True}})
    check_compute(member, primary, custom, 1, 640, True)
    outbound_check(platform, member, primary, first, custom, defaults)
    mutate_machine(member, primary, custom, "DELETE")

    target = f"machines/{first}"
    guest = execution(platform, member, primary, first)
    platform.guest(guest, ["systemd-run", "--unit=org-default-http", "/usr/bin/perl", "-e", GUEST_HTTP, str(SERVICE_PORT)])
    wait_for(lambda: f":{SERVICE_PORT:04X} ".encode() in platform.guest(guest, ["cat", "/proc/net/tcp"]))
    host = f"vm-{first.removeprefix('m_')}.{platform.gateway['apps_domain']}"
    ingress = member.app(target + "/ingress", organization=primary)
    assert ingress["bot_protection_available"], ingress
    member.change(target + "/ingress/settings", {
        "https_public": True, "https_mode": "manual", "https_port": SERVICE_PORT, "https_protocol": "http",
    }, method="PUT", organization=primary, headers=revision(ingress["settings"]["revision"]))

    def challenged(receipt):
        status, forwarding, body = navigation(platform, host, receipt)
        assert (status, forwarding) == (503, "not_started") and b"Browser check" in body, (status, forwarding, body)

    def forwarded(receipt):
        status, forwarding, body = navigation(platform, host, receipt)
        assert status == 200 and body == (receipt + "\n").encode(), (status, forwarding, body)

    challenged("org-on")
    defaults(primary, bot_protection="sleep_only")
    forwarded("org-running")
    member.app(target + "/wait?until=capability&capability=lifecycle.standby", organization=primary, timeout=35)
    mutate_machine(member, primary, first, "POST", "/standby")
    challenged("org-sleep")
    assert machine(member, primary, first)["power_state"] == "standby"
    defaults(primary, bot_protection="off")
    forwarded("org-off")
    settings = member.app(target + "/ingress", organization=primary)["settings"]
    member.change(target + "/ingress/settings", {"bot_protection": "off"}, method="PUT",
                  organization=primary, headers=revision(settings["revision"]))
    defaults(primary, bot_protection="on")
    forwarded("org-override")
    mutate_machine(member, primary, first, "DELETE")
    print(json.dumps({"case": "organization-defaults", "checks": [7, 22, 23, 24, 25, 26]}), flush=True)


def quota_scenario(platform, fixture):
    primary, secondary = fixture.primary, fixture.secondary
    owner, member = fixture.owner, fixture.member
    path = f"organizations/{primary}/machine-quota"
    other = f"organizations/{secondary}/machine-quota"
    assert member.app(path, organization=primary) == {"used": 0, "limit": 50}
    assert member.app(other, organization=secondary) == {"used": 0, "limit": 50}

    # Set only the initial cap for this fresh fixture organization. Fifty
    # copies of the ordinary system image can hit Worker limits first.
    database = platform.root / "platform" / "platform.db"
    with closing(sqlite3.connect(database.as_uri() + "?mode=rw", uri=True, timeout=10)) as registry:
        with registry:
            registry.execute("PRAGMA foreign_keys=ON")
            registry.execute("INSERT INTO organization_defaults(organization_id,machine_limit) VALUES(?,1)", (primary,))
    assert member.app(path, organization=primary) == {"used": 0, "limit": 1}
    body = {"template_id": "t_system", "boot_mode": "system", "runtime_instance_id": platform.serve_id, "start": False}

    def compete(n):
        headers = {"Origin": platform.origin, "Cookie": member.cookie, "X-CSRF-Token": member.csrf,
                   ORGANIZATION_HEADER: primary, "If-Control-Epoch": platform.epoch, "Idempotency-Key": str(uuid4())}
        with closing(platform.api_connection()) as conn:
            conn.request("POST", "/v1/machines", json.dumps({**body, "name": f"quota-race-{n}"}),
                         {"Content-Type": "application/json", **headers})
            response = conn.getresponse()
            return response.status, json.load(response)

    with ThreadPoolExecutor(max_workers=2) as pool:
        race = dict(pool.map(compete, (1, 2)))
    assert set(race) == {202, 429}, race
    final = accepted(member, primary, race[202])
    error = race[429]["error"]
    assert error["code"] == "ORGANIZATION_MACHINE_LIMIT" and error["used"] == error["limit"] == 1, error
    mutate_machine(member, primary, final["machine_id"], "DELETE")
    assert member.app(path, organization=primary) == {"used": 0, "limit": 1}
    replacement = launch(platform, member, primary, "quota-freed", start=False)
    increase = owner.change(path + "/requests", {"requested_limit": 2}, organization=primary)
    owner.change(f"operator/{path}/requests/{increase['id']}/decision", {"approve": True}, organization=primary)
    extra = launch(platform, member, primary, "quota-approved", start=False)
    updated = member.app(path, organization=primary)
    assert updated["used"] == updated["limit"] == 2 and updated["request"]["approved"] is True, updated
    assert member.app(other, organization=secondary) == {"used": 0, "limit": 50}
    for mid in (extra, replacement):
        mutate_machine(member, primary, mid, "DELETE")
    print(json.dumps({"case": "organization-quota", "checks": [29], "default_limit": 50,
                      "used_after_approval": updated["used"], "approved_limit": updated["limit"]}), flush=True)

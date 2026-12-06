"""Exercise the same sandboxctl Fork command for four System source states."""

import json
import secrets

from boxd_plan_cli_live import CommandFailure, error_code, require
from managed_system_vsock import wait_for


FORK_NETWORK = {"network_id": "fork-network", "route_domain_id": "fork-domain", "cidr": "10.44.80.0/24"}
FORK_POWERS = ("running", "standby", "hibernated", "stopped")


def exercise_fork_states(fixture, platform):
    for power, authorized in (("running", False), ("standby", False), ("hibernated", False), ("hibernated", True), ("stopped", False)):
        if platform.args.fork_power and power != platform.args.fork_power:
            continue
        try:
            fork_from(fixture, platform, power, authorized)
        finally:
            # Product deletion requires a cold stop. First bring back only exact,
            # newly created fixture machines whose source state we just checked.
            for name, recorded in fixture.machines.items():
                if recorded is None or fixture.find(name) != recorded:
                    continue
                state = fixture.api.get(f"machines/{recorded}")["power_state"]
                if state == "standby":
                    fixture.cli("--json", "machines", "wake", recorded)
                elif state == "hibernated":
                    fixture.cli("--json", "machines", "start", recorded)
            fixture.cleanup()
            fixture.machines.clear()


def report_fork_failure(fixture, platform, power, error):
    evidence = {"source_power": power}
    try:
        receipt = json.loads(error.stdout) if error.stdout else {}
        operation = receipt.get("operation_id") or error.operation
        if operation:
            evidence["operation"] = operation
            for key in ("state", "stage", "effect", "error", "source_disposition"):
                evidence[key] = receipt.get(key)
            current = fixture.api.get("operations/" + operation)
            for key in ("state", "stage", "effect", "error", "source_disposition"):
                if key in current:
                    evidence[key] = current[key]
            suffix = {"hibernated": "-saved", "stopped": "-cold"}.get(power, "")
            try:
                worker = platform.native("/operations/" + operation + suffix)
                evidence["worker"] = {key: worker.get(key) for key in ("operation_id", "kind", "phase", "decision")}
                point = worker.get("statepoint")
                if point:
                    evidence["worker"]["statepoint"] = {key: point.get(key) for key in (
                        "capture_id", "stage", "activation_decision", "error_code", "error")}
            except RuntimeError as worker_error:
                detail = worker_error.args[0]
                if isinstance(detail, tuple) and len(detail) == 3:
                    status, payload = detail[1:]
                    evidence["worker"] = {"status": status}
                    worker_fault = json.loads(payload).get("error")
                    if isinstance(worker_fault, dict):
                        evidence["worker"].update({key: worker_fault.get(key) for key in ("code", "message")})
                    elif isinstance(worker_fault, str):
                        evidence["worker"]["message"] = worker_fault
                else:
                    raise
    except (OSError, RuntimeError, ValueError, AttributeError) as observation_error:
        evidence["observation_error"] = str(observation_error)
    print("Fork failure " + json.dumps(evidence).replace(fixture.token, "<redacted>"), flush=True)


def join_fork_network(platform, machine, *, isolated):
    path = f"machines/{machine}/networks"
    revision = platform.app(path)["policy_revision"]
    networks = [FORK_NETWORK["network_id"]]
    updated = platform.app(path, "PUT", {"networks": networks}, {
        "If-Control-Epoch": platform.epoch, "Idempotency-Key": secrets.token_hex(16), "If-Match": f'"{revision}"',
    })
    require(updated["isolated"] == isolated and updated["networks"] == networks and updated["status"] == "applied",
            "the fixture machine did not join its explicit private network")


def fork_from(fixture, platform, power, authorized):
    peer = None
    case = power + ("-authorized" if authorized else "")
    explicit_isolation = power in ("hibernated", "stopped") and not authorized
    if authorized or explicit_isolation:
        peer_id = fixture.new("peer-" + case)
        fixture.ready(peer_id)
        if authorized:
            join_fork_network(platform, peer_id, isolated=False)

        def published_peer():
            value = fixture.api.get(f"machines/{peer_id}/network")
            return value if value.get("state") == "published" and value.get("dns_name") else None

        peer = wait_for(published_peer)
        peer_name = peer.get("machine_dns_name") or peer["dns_name"]
        print(json.dumps({"case": case, "dns_name": peer["dns_name"],
                          "machine_dns_name": peer.get("machine_dns_name"), "lookup": peer_name}), flush=True)
    if authorized:
        name = fixture.machine_name("fork-isolated-parent")
        reply = fixture.cli("--json", "new", name, "--template", fixture.args.template, "--size", fixture.args.size,
                            "--no-connect", "--isolated")
        source = fixture.record_machine(name, reply.stdout)
    else:
        source = fixture.new("fork-" + power)
    fixture.ready(source)
    path = "machines/" + source
    if authorized:
        join_fork_network(platform, source, isolated=True)
    token = secrets.token_hex(20)
    disk = "/home/pock/fork-source-marker"
    memory = "/dev/shm/fork-source-marker"
    boot_file = "/proc/sys/kernel/random/boot_id"
    boot = fixture.exec(source, "/bin/cat", boot_file).stdout
    pid = fixture.exec(source, "/bin/sh", "-ec", '''
        printf %s "$1" > "$2"
        printf %s "$1" > "$3"
        sync
        nohup /bin/sleep 600 </dev/null >/tmp/fork-source-sleep.log 2>&1 &
        echo "$!"
    ''', "seed", token, disk, memory).stdout.strip().decode()
    require(pid.isdigit(), "did not start the fixture's memory witness")

    if power == "standby":
        platform.wait_capability(path, "lifecycle.standby")
        fixture.cli("--json", "machines", "standby", source)
    elif power == "hibernated":
        platform.wait_capability(path, "state.hibernate")
        fixture.cli("--json", "machines", "hibernate", source)
    elif power == "stopped":
        view = fixture.api.get(path)
        fixture.wait_stop_capability(view["name"], source, view)
        fixture.cli("--json", "machines", "stop", source)

    before = fixture.api.get(path)
    require(before["power_state"] == power, "the source did not reach its requested power state")
    if power in ("running", "standby"):
        platform.wait_capability(path, "state.independent_fork")
    if power == "hibernated":
        denied_name = fixture.machine_name("refused-" + case)
        denied = fixture.cli("--json", "fork", source, denied_name, "--memory-fork-backend", "kernel_cow", expected=1)
        error_code(denied, "MEMORY_FORK_UNAVAILABLE", status=409)
        require(fixture.find(denied_name) is None, "a refused memory backend created a machine")

    name = fixture.machine_name("child-" + case)
    args = ("--isolated",) if explicit_isolation else ()
    try:
        result = fixture.cli("--json", "fork", source, name, *args)
    except CommandFailure as error:
        report_fork_failure(fixture, platform, power, error)
        raise
    receipt = json.loads(result.stdout)
    require(receipt["state"] == "succeeded", "fork did not succeed")
    child = receipt["result"]["child_machine_id"]
    require(child.startswith("m_") and child != source, "fork did not publish an independent child")
    fixture.machines[name] = child
    after = fixture.api.get(path)
    require(after["power_state"] == power and after["binding_generation"] == before["binding_generation"] and
            after["binding"]["execution_epoch"] == before["binding"]["execution_epoch"], "fork changed the source execution")
    fixture.ready(child)
    if peer:
        check = ('getent ahostsv4 "$1" | awk "{print \\$1}" | sort -u | grep -Fxq "$2"; ' if authorized else
                 'if timeout 4 getent ahostsv4 "$1" >/dev/null; then exit 1; fi; ')
        first = fixture.exec(child, "/bin/sh", "-ec", check + 'cat "$3"', "first-fork-exec", peer_name, peer["private_ipv4"], disk)
    else:
        first = fixture.exec(child, "/bin/cat", disk)
    require(first.stdout == token.encode(), "fork did not keep the exact disk bytes")
    child_boot = fixture.exec(child, "/bin/cat", boot_file).stdout
    if power == "stopped":
        require(child_boot != boot, "the stopped-machine fork did not cold boot")
        fixture.exec(child, "/usr/bin/test", "!", "-e", memory)
    else:
        require(child_boot == boot, "the saved execution did not resume in the child")
        require(fixture.exec(child, "/bin/cat", memory).stdout == token.encode(), "fork lost the live-memory witness")
        require(fixture.exec(child, "/bin/cat", f"/proc/{pid}/comm").stdout == b"sleep\n", "fork lost the existing process")
    if explicit_isolation or authorized:
        spec = fixture.api.get(f"machines/{child}/spec")
        require(spec["current"]["isolated"] is True, "the child did not keep the requested isolation")
        policy = fixture.api.get(f"machines/{child}/networks")
        expected_networks = [FORK_NETWORK["network_id"]] if authorized else []
        require(policy["isolated"] and policy["networks"] == expected_networks and policy["status"] == "applied" and
                policy["applied_revision"] == policy["policy_revision"],
                "the child's first execution did not have the requested Worker network policy")
    if power == "stopped":
        fixture.exec(child, "/bin/sh", "-ec", 'printf %s "$1" > "$2"; sync', "write-child", token + "-child", disk)
        fixture.wait_stop_capability(name, child, fixture.api.get(f"machines/{child}"))
        fixture.cli("--json", "machines", "reboot", child)
        fixture.ready(child)
        require(fixture.exec(child, "/bin/cat", disk).stdout == (token + "-child").encode(),
                "the cold fork lost its own disk writes after reboot")
    if power in ("hibernated", "stopped"):
        fixture.cli("--json", "machines", "start", source)
        fixture.ready(source)
        require(fixture.exec(source, "/bin/cat", disk).stdout == token.encode(), "fork changed the source disk")
        if power == "hibernated":
            require(fixture.exec(source, "/bin/cat", memory).stdout == token.encode(),
                    "fork consumed the source machine's retained memory")
    print(f"Fork from {power}: exact disk, expected memory and process, and unchanged source verified.", flush=True)

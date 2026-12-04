#!/usr/bin/env python3
"""Exercise automatic Guest identity and scoped management in an isolated KVM fixture."""

import argparse
import base64
from contextlib import ExitStack
from datetime import datetime, timedelta, timezone
from http.client import HTTPResponse
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
from urllib.parse import urlencode

from managed_system_vsock import Platform, ResponseBytes, wait_for


def guest_request(platform, execution, probe, method, path, *, token=None, body=None, headers=None):
    envelope = {"Host": "guest-relay", "Connection": "close", **(headers or {})}
    if token is not None:
        envelope["Authorization"] = "Bearer " + token
    payload = "" if body is None else json.dumps(body)
    if body is not None:
        envelope.update({"Content-Type": "application/json", "Content-Length": str(len(payload.encode()))})
    head = f"{method} /v1/{path} HTTP/1.1\r\n" + "".join(f"{k}: {v}\r\n" for k, v in envelope.items())
    result = platform.guest(execution, [probe], head + "\r\n" + payload)
    response = HTTPResponse(ResponseBytes(result))
    response.begin()
    return response.status, response.read()


def exercise_rename(platform, source, execution):
    path = "machines/" + source
    renamed = "M01 Renamed guest"
    change = platform.change(path, "m01-rename", {"name": renamed}, platform.app(path), method="PATCH")
    receipt = platform.complete(change)["result"]
    assert receipt["name"] == renamed and receipt["guest_hostname"] == "m01-renamed-guest", receipt
    assert receipt["guest_hostname_status"] in ("pending", "applied"), receipt
    view = wait_for(lambda: current if (current := platform.app(path)).get("guest_hostname_status") == "applied" else None)
    assert view["name"] == renamed
    ready = platform.app(path + "/wait?until=exec", timeout=35)
    run = platform.app(path + "/execs", "POST", {"argv": ["/bin/hostname"], "wait_seconds": 5}, {
        "If-Control-Epoch": platform.epoch, "Idempotency-Key": "m01-check-hostname",
        "If-Match": f'"{ready["revision"]}"',
    })
    output = wait_for(lambda: current if (current := platform.app("execs/" + run["exec_id"] + "/output"))["done"] else None)
    stdout = b"".join(base64.b64decode(chunk["data"]) for chunk in output["output"] if chunk["stream"] == "stdout")
    assert output["exit_code"] == 0 and stdout == b"m01-renamed-guest\n", output
    assert platform.context(source)[1] == execution
    print(json.dumps({"machine_id": source, "hostname": stdout.decode().strip(),
                      "execution_epoch": execution["execution_epoch"], "operation_id": change["operation_id"]}), flush=True)


def exercise(platform, probe_binary, check_installed_cli, rename_only=False):
    source = platform.complete(platform.change("machines", "m01-source", {
        "name": "M01 Guest source", "template_id": "t_system", "boot_mode": "system",
        "runtime_instance_id": platform.serve_id, "start": True,
        "resources": {"cpu_count": 1, "memory_mib": 768},
    }))["machine_id"]
    _, execution = platform.context(source)
    wait_for(lambda: platform.guest(execution, ["cat", "/proc/1/comm"]) == b"systemd\n",
             retry=(RuntimeError, OSError))
    if rename_only:
        exercise_rename(platform, source, execution)
        return
    probe = platform.place_probe(execution, probe_binary)
    wait_for((platform.relay_dir / (execution["incarnation_id"] + ".sock")).is_socket)

    def guest(method, path, **kwargs):
        return guest_request(platform, execution, probe, method, path, **kwargs)

    def checked(method, path, status=200, **kwargs):
        actual, data = guest(method, path, **kwargs)
        assert actual == status, (method, path, actual, status, data)
        return json.loads(data)

    def policy(action, scope=None, **fields):
        expires = (datetime.now(timezone.utc) + timedelta(minutes=15)).isoformat()
        spec = {"source_machine_id": source, "action": action, "automatic": True,
                "expires_at": expires, "maximum_uses": 20, "maximum_concurrent": 2, **fields}
        if scope is not None:
            spec["scope"] = scope
        return platform.change("guest-grants", "m01-policy-" + action, spec, status=200)

    def credential(action=None, target=None, *, operation=None):
        body = {"operation_id": operation} if operation else {"action": action}
        if target:
            body["target_machine_id"] = target
        return checked("POST", "guest/credential", body=body)

    def mutation(method, route, action, key, body, target=None):
        headers = {"Idempotency-Key": key, "If-Control-Epoch": platform.epoch}
        machine = target["machine_id"] if target else None
        if target:
            headers["If-Match"] = f'"{target["revision"]}"'
            body = {**body, "expected_generation": target["binding_generation"]}
        grant = credential(action, machine)
        accepted = checked(method, route, 202, token=grant["token"], body=body, headers=headers)
        return accepted, grant

    def operation(accepted):
        op = accepted["operation_id"]
        receipt = None

        def terminal():
            nonlocal receipt
            if receipt is None:
                receipt = credential(operation=op)
            result = checked("GET", "operations/" + op, token=receipt["token"])
            assert result["state"] not in ("failed", "cancelled", "recovery_required"), result
            return result if result["state"] == "succeeded" else None

        return wait_for(terminal, timeout=175, retry=(RuntimeError, OSError))

    # A real source with a verified transport still cannot mint authority without owner approval.
    denied = guest("POST", "guest/credential", body={"action": "machine.create"})
    assert denied[0] in (401, 403), denied[0]
    policy("machine.list", "self_and_created")
    policy("machine.read", "self_and_created")
    policy("machine.create", limits={"max_children": 2, "max_total_memory_mib": 1536, "child_identity_uses": 5,
           "create": {"template_id": "t_system", "runtime_instance_id": platform.serve_id,
                      "cpu_count": 1, "memory_mib": 768}})
    policy("machine.fork", "self", limits={"max_children": 2, "max_total_memory_mib": 1536, "child_identity_uses": 5})
    for action in ("machine.task", "machine.exec", "machine.files", "machine.delete"):
        policy(action, "created")

    identity = checked("GET", "guest/identity")
    assert identity["machine_id"] == source and identity["execution_epoch"] == execution["execution_epoch"], identity
    cli = "/usr/local/bin/sandboxctl"
    if check_installed_cli:
        cli_identity = json.loads(platform.guest(execution, [cli, "guest", "identity", "--json"]))
        assert cli_identity["binding_id"] == identity["binding_id"], cli_identity
    create, _ = mutation("POST", "machines", "machine.create", "m01-create", {"name": "M01 delegated create"})
    created = operation(create)["machine_id"]

    source_view = platform.wait_capability("machines/" + source, "state.independent_fork")
    fork_route = f"machines/{source}/forks"
    fork_body = {"child_name": "M01 delegated Fork"}
    fork, inherited = mutation("POST", fork_route, "machine.fork", "m01-fork", fork_body, source_view)
    child, = operation(fork)["children"]
    fork_replay, _ = mutation("POST", fork_route, "machine.fork", "m01-fork", fork_body, source_view)
    assert fork_replay["operation_id"] == fork["operation_id"]
    child_id = child["machine_id"]
    _, child_execution = platform.context(child_id)
    wait_for((platform.relay_dir / (child_execution["incarnation_id"] + ".sock")).is_socket)
    inherited_status, _ = guest_request(platform, child_execution, probe, "GET", "operations/" + fork["operation_id"],
                                        token=inherited["token"])
    assert inherited_status == 401, inherited_status
    child_status, child_body = guest_request(platform, child_execution, probe, "GET", "guest/identity")
    assert child_status == 200 and json.loads(child_body)["machine_id"] == child_id, (child_status, child_body)
    assert json.loads(child_body)["actions"] == ["machine.read"], child_body
    if check_installed_cli:
        cli_identity = json.loads(platform.guest(child_execution, [cli, "guest", "identity", "--json"]))
        assert cli_identity["machine_id"] == child_id, cli_identity
    list_grant = credential("machine.list")
    listed = checked("GET", "machines", token=list_grant["token"])
    assert {item["machine_id"] for item in listed["items"]} == {source, created, child_id}, listed
    print("M01 real Guest: create, Fork, same-key receipt, fresh child identity and bounded list", flush=True)

    # Validate the byte stream from the target instead of relying on the command's exit code alone.
    target = f"machines/{child_id}"
    path = "/tmp/m01-guest-proof"
    marker = "M01 verified cross-machine file\n"
    exec_credential = credential("machine.exec", child_id)
    result = checked("POST", target + "/exec", token=exec_credential["token"],
                     body={"command": ["sh", "-ec", 'printf %s "$1" > "$2"', "m01", marker, path]})
    assert result["exit_code"] == 0, result
    download = credential("machine.files", child_id)
    status, data = guest("GET", target + "/files?" + urlencode({"path": path}), token=download["token"])
    assert (status, data) == (200, marker.encode()), (status, data)
    if check_installed_cli:
        destination = "/tmp/m01-cli-download"
        platform.guest(execution, [cli, "guest", "files", "get", child_id, path, destination])
        assert platform.guest(execution, ["cat", destination]) == marker.encode()
        uploaded = "/tmp/m01-cli-upload"
        platform.guest(execution, [cli, "guest", "files", "put", child_id, destination, uploaded])
        assert guest("GET", target + "/files?" + urlencode({"path": uploaded}),
                     token=download["token"]) == (200, marker.encode())

    def task_ready():
        view = platform.app(target)
        return view if view.get("task_metadata_status") == "complete" else None

    task, task_credential = mutation("POST", target + "/tasks", "machine.task", "m01-task",
                                     {"argv": ["/bin/echo", "m01-durable-task"]}, wait_for(task_ready))
    task_id = operation(task)["result"]["task_id"]
    def task_output():
        output = checked("GET", f"tasks/{task_id}/output", token=task_credential["token"])
        return base64.b64decode(output["data_base64"])

    assert wait_for(task_output) == b"m01-durable-task\n"
    print("M01 real Guest: exec, file stream and durable Task with output", flush=True)

    platform.restart()

    def reconnected_identity():
        status, reply = guest("GET", "guest/identity")
        return json.loads(reply) if status == 200 else None

    assert wait_for(reconnected_identity, timeout=30, retry=(RuntimeError, OSError))["machine_id"] == source
    renewed = credential("machine.files", child_id)
    assert renewed["token"] != download["token"]
    assert guest("GET", target + "/files?" + urlencode({"path": path}),
                 token=renewed["token"]) == (200, marker.encode())
    assert operation(fork)["operation_id"] == fork["operation_id"]
    lookup_query = urlencode({"method": "POST", "path": "/v1/" + fork_route})
    looked_up = checked("GET", "guest/operation?" + lookup_query,
                        headers={"If-Control-Epoch": platform.epoch, "Idempotency-Key": "m01-fork"})
    assert looked_up["operation_id"] == fork["operation_id"], looked_up

    for machine in (child_id, created):
        view = platform.app("machines/" + machine)
        if check_installed_cli and machine == child_id:
            stop = json.loads(platform.guest(execution, [cli, "guest", "stop", machine, "--json", "--no-wait"]))
        else:
            stop, _ = mutation("POST", f"machines/{machine}/stop", "machine.delete", "m01-stop-" + machine, {}, view)
        operation(stop)
        view = platform.app("machines/" + machine)
        deletion, _ = mutation("DELETE", "machines/" + machine, "machine.delete", "m01-delete-" + machine, {}, view)
        operation(deletion)
    print("M01 real Guest: restart and renewal, old receipt lookup, scoped cleanup",
          platform.bundle_id, flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("bundle", "platformd", "system-image"):
        parser.add_argument("--" + name, type=lambda path: Path(path).resolve(strict=True), required=True)
    parser.add_argument("--probe", type=lambda path: Path(path).resolve(strict=True))
    parser.add_argument("--rename-only", action="store_true", help="exercise platform rename and guest hostname through Exec")
    parser.add_argument("--work-dir", type=Path, default=Path("/var/tmp"))
    parser.add_argument("--check-installed-cli", action="store_true")
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if not args.rename_only and args.probe is None:
        parser.error("--probe is required for the Guest identity suite")
    if os.geteuid() != 0 or not Path("/dev/kvm").exists():
        parser.error("requires KVM and privileges to create isolated mount and network namespaces")
    if not args.isolated:
        subprocess.run(["unshare", "--mount", "--propagation", "private", "--net", "--", sys.executable, "-B",
                        __file__, *sys.argv[1:], "--isolated"], check=True)
        return
    with tempfile.TemporaryDirectory(prefix="m01-kvm-", dir=args.work_dir) as tmp, ExitStack() as stack:
        root = Path(tmp)
        root.chmod(0o755)
        if args.rename_only:
            unit = f"smolvmhostname{os.getpid()}_{os.urandom(4).hex()}.slice"
            subprocess.run(["busctl", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
                            "org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))",
                            unit, "fail", "1", "MemoryAccounting", "b", "true", "0"],
                           check=True, stdout=subprocess.DEVNULL)
            stack.callback(subprocess.run, ["systemctl", "stop", unit], check=False)
            os.environ["SMOLVM_WORKER_SLICE_NAME"] = unit
        platform = Platform(args, root, stack, use_installation=args.rename_only)
        try:
            platform.start()
            exercise(platform, args.probe, args.check_installed_cli, args.rename_only)
        except BaseException:
            for log in ("platform.log", "serve.log", "worker.log"):
                path = root / log
                if path.exists():
                    print(log, path.read_text(errors="replace")[-4000:], file=sys.stderr)
            raise


if __name__ == "__main__":
    main()

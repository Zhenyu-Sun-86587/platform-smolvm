#!/usr/bin/env python3
"""Exercise Guest Agent workflows with deterministic local provider fixtures."""

import argparse
from contextlib import ExitStack
from datetime import datetime
from http import HTTPStatus
import json
import os
from pathlib import Path
import signal
import sqlite3
import subprocess
import sys
import tarfile
import tempfile
import time

from m05_agent_candidate import (
    AGENT_FIXTURE, exercise_candidate, exercise_candidate_relay, exercise_idle_reclaim, exercise_recovery,
)
from managed_system_vsock import Platform, digest, wait_for
from m05_rex_guest_kvm import copy_image, inject_binary


CODEX_CONFIG = '''model = "gpt-6.2-sol"
model_provider = "m05_fixture"
approval_policy = "never"
sandbox_mode = "danger-full-access"

[model_providers.m05_fixture]
name = "M05 isolated loopback"
base_url = "http://127.0.0.1:18051/v1"
wire_api = "responses"
supports_websockets = false
request_max_retries = 0
stream_max_retries = 0

[analytics]
enabled = false
'''


def create_machine(platform):
    candidate = platform.args.scenario in ("candidate", "candidate-relay", "candidate-parallel", "candidate-recovery", "candidate-idle")
    accepted = platform.change("machines", "m05-agents-create", {
        "template_id": "t_system", "name": "M05 Agent root fixture", "boot_mode": "system",
        "runtime_instance_id": platform.serve_id, "start": True,
        "resources": {"cpu_count": 1, "memory_mib": 768} if candidate else {"cpu_count": 2, "memory_mib": 1536},
    })
    machine = platform.complete(accepted)["machine_id"]

    def ready():
        view, ref = platform.context(machine)
        return (view, ref) if view.get("task_metadata_status") == "complete" else None

    _, ref = wait_for(ready)
    return machine, ref, accepted["operation_id"]


def setup_guest(platform, ref):
    platform.guest(ref, ["/bin/sh", "-ec", '''
        umask 077
        mkdir -p /root/.codex /tmp/m05-provider /run/m05-rex-state /run/user/0/rex
        cat > /root/.codex/config.toml
        nohup /usr/local/bin/m05provider /tmp/m05-provider > /tmp/m05-provider/provider.log 2>&1 < /dev/null &
        touch /run/m05-rex-state/init.lua
        nohup /usr/local/bin/rex server run --listen unix:///run/user/0/rex/server.sock --state-dir /run/m05-rex-state \
            --config /run/m05-rex-state/init.lua --restore=false \
            > /run/m05-rex-state/server.log 2>&1 < /dev/null &
    '''], CODEX_CONFIG)
    version = platform.guest(ref, ["/usr/local/bin/codex", "--version"]).decode().strip()
    assert version == "codex-cli 0.172.0", version
    rex = wait_for(lambda: json.loads(platform.guest(ref, rex_command("api", "call", "server.version"))),
                   retry=(OSError, RuntimeError))
    assert rex["api_revision"] == 19, rex
    return version


def rex_command(*args):
    return ["rex", "--autostart=false", "--server", "unix:///run/user/0/rex/server.sock", *args]


def remove_machine(platform, machine):
    path = f"machines/{machine}"
    view = platform.app(path)
    if view["power_state"] == "hibernated":
        platform.complete(platform.change(path + "/start", "m05-agents-wake-cleanup-" + machine,
                                          {"expected_power_state": "hibernated"}, view))
        view = platform.app(path)
    if view["power_state"] != "stopped":
        before = platform.wait_capability(path, "lifecycle.stop", timeout=40)
        platform.complete(platform.change(path + "/stop", "m05-agents-stop-" + machine, {}, before))
        view = platform.app(path)
    removed = platform.change(path, "m05-agents-delete-" + machine, {}, view, method="DELETE")
    platform.complete(removed)
    return removed["operation_id"]


def guest_file(platform, ref, name):
    try:
        return platform.guest(ref, ["cat", f"/tmp/m05-provider/{name}"]).decode().strip()
    except RuntimeError:
        return None


class Session:
    def __init__(self, platform, machine, *, request="root-agent-start", fork=None):
        self.platform = platform
        before = platform.app(f"machines/{machine}")
        path = f"machines/{machine}/agents"
        spec = {"guest_account": True, "request_id": request}
        if fork:
            spec.update({"fork_operation_id": fork[0], "source_session_id": fork[1]})
        else:
            spec.update({"harness": "codex", "model": "gpt-6.2-sol", "effort": "medium", "cwd": "/root"})
        key = "m05-start-" + request
        started = platform.change(path, key, spec, before)
        replay = platform.change(path, key, spec, before)
        assert started["operation_id"] == replay["operation_id"], (started, replay)
        platform.complete(started)
        self.operation = started["operation_id"]
        index_path = path + "/by-request/" + request
        def ready():
            row = platform.app(index_path)
            if row.get("state") in {"failed", "closed"}:
                raise RuntimeError(row)
            return row if row.get("state") == "idle" else None

        initial = wait_for(ready, timeout=40)
        self.initial = initial
        self.id = initial["session_id"]
        self.task = initial["task_id"]
        self.path = f"agents/{self.id}"
        self.rex = initial.get("rex_session_id")

    def check(self, path, predicate):
        try:
            row = self.platform.app(path)
        except RuntimeError as error:
            detail = error.args[0]
            if isinstance(detail, tuple) and detail[1] == HTTPStatus.NOT_FOUND:
                return None
            raise
        return row if predicate(row) else None

    def wait(self, part, predicate, *, timeout=40):
        path = self.path + part
        return wait_for(lambda: self.check(path, predicate), timeout=timeout)

    def send(self, request, prompt, when="next"):
        try:
            return self.platform.change(self.path + "/messages", "m05-send-" + request, {
                "input": prompt, "when": when, "request_id": request,
            }, status=200)
        except RuntimeError as error:
            detail = error.args[0]
            if not isinstance(detail, tuple) or detail[1] != HTTPStatus.ACCEPTED:
                raise
        return self.wait("/requests/" + request, lambda row: row["queue_state"] not in {"pending", "sending"})

    def message_turn(self, request):
        accepted = self.wait("/requests/" + request, lambda row: row.get("target_turn_id"))
        return accepted["target_turn_id"]

    def finish(self, turn):
        return self.wait("/turns/" + turn, lambda row: bool(row.get("finished_at")))

    def change(self, command, request, body):
        return self.platform.change(f"{self.path}/{command}", "m05-" + request, body, status=200)


def exercise_session(platform, machine, ref):
    harnesses = platform.app(f"machines/{machine}/agent-harnesses")
    print("Harness descriptor verified by the Guest route", json.dumps(harnesses), flush=True)
    session = Session(platform, machine)
    first = session.send("first", "m05 hold first")
    assert first["delivery"] == "started", first
    first_turn = session.message_turn("first")
    wait_for(lambda: guest_file(platform, ref, "request-1") == "m05 hold first")
    assert session.send("first", "m05 hold first")["message_id"] == first["message_id"]

    before = platform.app(session.path + "/events?after_seq=0")
    assert before["items"] and not before["gap"], before
    steer = session.send("steer", "m05 steer active", "now")
    assert steer["delivery"] == "joined" and steer["target_turn_id"] == first_turn, steer
    queued = session.send("queued", "m05 queued next")
    assert queued["delivery"] == "queued" and not queued.get("target_turn_id"), queued
    platform.guest(ref, ["touch", "/tmp/m05-provider/release-response"])

    first_result = session.finish(first_turn)
    assert first_result["finish_reason"] == "done" and first_result["last_reply"], first_result
    second_turn = session.message_turn("queued")
    assert second_turn != first_turn
    second_result = session.finish(second_turn)
    assert second_result["finish_reason"] == "done" and "m05 queued next" in second_result["last_reply"], second_result
    state = platform.app(session.path)
    rex_session = state.get("rex_session_id")
    if rex_session:
        def rex_observed():
            output = platform.guest(ref, rex_command("capture", "-s", rex_session, "--trim"))
            return b"m05 queued next" in output

        try:
            wait_for(rex_observed, timeout=10)
        except TimeoutError:
            print("Rex pane capture", repr(platform.guest(ref, rex_command("capture", "-s", rex_session, "--trim"))), flush=True)
            page = platform.app(session.path + "/events?after_seq=0")
            print("Published Session event types", [event["type"] for event in page["items"]], flush=True)
            raise
    else:
        page = platform.app(session.path + "/events?after_seq=0")
        print("Rex adapter diagnostics", [item for item in page["items"] if item["type"] == "rex.unavailable"], flush=True)

    after_seq = before["next_after_seq"]
    after = platform.app(session.path + f"/events?after_seq={after_seq}")
    seqs = [item["seq"] for item in after["items"]]
    assert seqs and seqs == sorted(set(seqs)) and min(seqs) > after_seq and not after["gap"], after

    waiting = session.send("interrupted-turn", "m05 wait for interrupt")
    assert waiting["delivery"] == "started", waiting
    interrupted = session.message_turn("interrupted-turn")
    close = session.change("close", "request-close", {"when_done": True})
    assert close["close_when_done"] and close["state"] == "running", close
    during_close = session.send("pending-close", "m05 accepted during close")
    assert during_close["delivery"] == "queued", during_close
    session.change("interrupt", "interrupt-specific", {"turn_id": interrupted})
    final = session.message_turn("pending-close")
    final_result = session.finish(final)
    assert final_result["finish_reason"] == "done" and "m05 accepted during close" in final_result["last_reply"], final_result
    interrupted_result = session.finish(interrupted)
    assert interrupted_result["finish_reason"] == "interrupted", interrupted_result
    session.wait("", lambda row: row.get("state") == "closed")

    def completed_runs():
        rows = platform.app(f"agent-runs?machine_id={machine}")["items"]
        return rows if {first_turn, second_turn, interrupted, final} <= {row["turn_id"] for row in rows} else None

    runs = wait_for(completed_runs, timeout=30)
    assert all("last_reply" not in row and "input" not in row for row in runs), runs
    return {"session": session.id, "task": session.task, "rex_session": rex_session,
            "operation": session.operation, "turns":
            [first_turn, second_turn, interrupted, final], "first_seq": after_seq, "resumed_through": seqs[-1]}


def assert_managed_fork(platform, machine, source):
    session = Session(platform, machine, request="gate-parent")
    session.send("boundary", "m05 completed branch boundary")
    boundary_turn = session.message_turn("boundary")
    completed = session.finish(boundary_turn)
    assert completed["finish_reason"] == "done", completed

    session.send("gated", "m05 run gated tool")
    active = session.message_turn("gated")
    wait_for(lambda: guest_file(platform, source, "tool-ready") is not None, timeout=25)
    assert session.platform.app(session.path)["active_turn_id"] == active
    platform.guest(source, ["sync"])

    path = f"machines/{machine}"
    started = platform.change(path + "/fork-batches", "m05-managed-fork", {
        "children": [{"name": "M05 managed child"}], "require_independent": True,
        "managed_agent_sessions": True,
    }, platform.wait_capability(path, "state.fork_batch"))
    try:
        operation = platform.complete(started)
    except (RuntimeError, TimeoutError):
        catalog = (platform.root / "catalog/catalog.sqlite").as_uri() + "?mode=ro"
        with sqlite3.connect(catalog, uri=True) as db:
            print("Managed Fork Worker receipt", db.execute(
                "SELECT stage,error,source_released FROM managed_fork_batches WHERE operation_id=?",
                (started["operation_id"],)).fetchall(), flush=True)
        raise
    result = operation["result"]
    child, = operation["children"]
    assert child["state"] == "ready" and operation["source_lock_released"], operation
    recorded = next(row for row in result["managed_agent_sessions"] if row["session_id"] == session.id)
    boundary, capture = recorded["boundary"], result["vm_capture"]
    assert boundary["source_machine_id"] == machine and boundary["provider_turn_id"] == completed["provider_turn_id"], recorded
    assert datetime.fromisoformat(boundary["completed_at"]) < datetime.fromisoformat(capture["observed_at"])

    child_path = f"machines/{child['machine_id']}"
    _, target = platform.context(child["machine_id"])
    assert guest_file(platform, target, "tool-ready") is not None, "the child did not inherit the active workspace"
    for ref in (target, source):
        platform.guest(ref, ["touch", "/tmp/m05-provider/release-tool"])
    assert session.finish(active)["finish_reason"] == "done"
    assert guest_file(platform, source, "tool-wrote") == "ran" and guest_file(platform, source, "tool-called") == "called"

    wait_for(lambda: platform.app(child_path).get("task_metadata_status") == "complete", timeout=30)
    branched = Session(platform, child["machine_id"], request="managed-child", fork=(started["operation_id"], session.id))
    assert branched.id != session.id and branched.task != session.task and not branched.initial.get("active_turn_id")
    assert branched.initial["state"] == "idle", branched.initial
    assert branched.initial["vm_capture_id"] == result["capture_id"] and branched.initial["boundary"] == boundary
    assert branched.initial["provider_session_id"] != boundary["provider_session_id"], branched.initial
    for _ in range(5):
        assert guest_file(platform, target, "tool-wrote") is None and guest_file(platform, target, "tool-called") is None
        time.sleep(0.2)
    branched.change("close", "close-child", {"when_done": False})
    session.change("close", "close-parent", {"when_done": False})
    return {"machine": child["machine_id"], "operation": started["operation_id"], "capture": capture,
            "boundary": boundary, "source_session": session.id, "source_active_turn": active,
            "child_session": branched.id, "child_session_operation": branched.operation,
            "delete_operation": remove_machine(platform, child["machine_id"])}


def assert_raw_fork(platform, machine, source):
    platform.guest(source, ["/bin/sh", "-ec", '''
        nohup /bin/sh -ec '
            touch /tmp/m05-provider/raw-ready
            while test ! -f /tmp/m05-provider/raw-release; do sleep 0.1; done
            echo copied > /tmp/m05-provider/raw-wrote
        ' > /dev/null 2>&1 < /dev/null &
    '''])
    wait_for(lambda: guest_file(platform, source, "raw-ready") is not None)
    path = f"machines/{machine}"
    view = platform.wait_capability(path, "state.fork_batch")
    started = platform.change(path + "/fork-batches", "m05-ordinary-fork", {
        "children": [{"name": "M05 ordinary child"}], "require_independent": True,
    }, view)
    result = platform.complete(started)
    child, = result["children"]
    assert child["state"] == "ready" and result["source_lock_released"], result
    _, copied = platform.context(child["machine_id"])
    for ref in (source, copied):
        platform.guest(ref, ["touch", "/tmp/m05-provider/raw-release"])
        assert wait_for(lambda: guest_file(platform, ref, "raw-wrote"), timeout=15) == "copied"
    return {"machine": child["machine_id"], "capture": result["result"]["capture_id"],
            "operation": started["operation_id"], "delete_operation": remove_machine(platform, child["machine_id"])}


def assert_cli_run(platform, machine):
    token = platform.change("tokens", "m05-cli-token", {
        "label": "M05 isolation fixture CLI", "scope": {"access": "manage"},
    }, status=200)["token"]
    env = {**os.environ, "SANDBOX_URL": platform.origin, "SANDBOX_TOKEN": token,
           "SANDBOXCTL_CONFIG_DIR": str(platform.root / "cli-profile")}
    command = [platform.args.sandboxctl, "--json", "--wait-timeout", "40s", "agent", "run", machine]
    output = subprocess.check_output(command + ["m05 cli new run", "--harness", "codex", "--cwd", "/root",
                                                "--guest-account", "--start-request-id", "cli-new",
                                                "--request-id", "cli-new-message"], env=env, text=True, timeout=90)
    run = json.loads(output)
    assert not run["kept"] and "m05 cli new run" in run["reply"], run
    path = f"agents/{run['session_id']}"
    wait_for(lambda: platform.app(path)["state"] == "closed", timeout=20)

    limited = json.loads(subprocess.check_output(command + ["m05 run gated tool", "--harness", "codex", "--cwd", "/root",
        "--guest-account", "--keep", "--start-request-id", "cli-capped", "--request-id", "cli-capped-tool",
        "--max-steps", "1"], env=env, text=True, timeout=90))
    assert limited["reason"] == "max_steps", limited
    same_session = limited["session_id"]
    continued = json.loads(subprocess.check_output(command + ["m05 after capped tool", "--session", same_session,
        "--request-id", "cli-after-cap"], env=env, text=True, timeout=90))
    assert continued["reason"] == "done" and continued["session_id"] == same_session, continued
    assert "m05 after capped tool" in continued["reply"], continued
    subprocess.check_output([*command[:-2], "close", same_session], env=env, timeout=20)

    owner = Session(platform, machine, request="cli-reuse-owner")
    owner.send("owner-active", "m05 wait for interrupt")
    active = owner.message_turn("owner-active")
    args = command + ["m05 cli queued navigation", "--session", owner.id, "--request-id", "cli-queued"]
    waiting = subprocess.Popen(args, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    try:
        owner.wait("/requests/cli-queued", lambda row: row.get("delivery") == "queued")
        waiting.send_signal(signal.SIGINT)
        _, feedback = waiting.communicate(timeout=15)
        assert waiting.returncode != 0, feedback
        owner.wait("/requests/cli-queued", lambda row: row.get("queue_state") in {"cancelled", "withdrawn"})
        state = platform.app(owner.path)
        assert state["state"] == "running" and state["active_turn_id"] == active, state
    finally:
        if waiting.poll() is None:
            waiting.kill()
            waiting.communicate()
        owner.change("interrupt", "cli-owner-interrupt", {"turn_id": active})
        owner.change("close", "cli-owner-close", {"when_done": False})
    return {"closed_session": run["session_id"], "preserved_session": owner.id, "preserved_turn": active,
            "capped_turn": limited["turn"]["turn_id"], "capped_reason": limited["reason"],
            "continued_turn": continued["turn"]["turn_id"], "continued_reason": continued["reason"]}


def exercise_delegation(platform, source):
    def guest_cli(*args):
        # Every call is a fresh process with only the source VM's identity.
        raw = platform.guest(source, ["/usr/local/bin/sandboxctl", "--json", "guest", *args])
        if args[:2] == ("agent", "events"):
            return [json.loads(event) for event in raw.splitlines()]
        return json.loads(raw)

    identity = guest_cli("identity")
    assert "agent.session" in identity["actions"], identity
    child_op = guest_cli("create", "m05-agent-child")
    child = child_op["machine_id"]
    def child_ready():
        view, ref = platform.context(child)
        if view.get("task_metadata_status") == "complete":
            platform.guest(ref, ["/bin/true"])
            return ref
    try:
        child_ref = wait_for(child_ready, retry=(RuntimeError, OSError))
        setup_guest(platform, child_ref)
        start = guest_cli("agent", "start", child, "--harness", "codex", "--cwd", "/root")
        session = start["session_id"]
        sent = guest_cli("agent", "send", session, "m05 delegated reply")
        turn = guest_cli("agent", "wait", session, sent["request_id"])
        assert turn["finish_reason"] == "done" and "m05 delegated reply" in turn["last_reply"], turn
        events = guest_cli("agent", "events", session)
        assert events, events
        guest_cli("agent", "close", session, "--when-done")
        wait_for(lambda: any(row["session_id"] == session for row in guest_cli("agent", "runs", "--machine", child)["items"]))
        return dict(child=child, session=session, turn=turn["turn_id"])
    finally:
        remove_machine(platform, child)


def parallel_sdk_archive(path, python_dependencies):
    tests = Path(__file__).resolve().parent
    repo = tests.parent.parent

    def filter_cache(member):
        return None if "__pycache__" in member.name.split("/") else member

    with tarfile.open(path, "w:gz") as archive:
        archive.add(tests / "m05_agent_parallel.py", arcname="fixture.py")
        archive.add(tests / "m05_agent_parallel.mjs", arcname="fixture.mjs")
        archive.add(repo / "sdk/typescript/dist", arcname="ts/dist")
        archive.add(repo / "sdk/typescript/package.json", arcname="ts/package.json")
        archive.add(repo / "sdk/python/sandbox_platform", arcname="py/sandbox_platform", filter=filter_cache)
        for name in ("anyio", "certifi", "h11", "httpcore", "httpx", "idna", "typing_extensions.py"):
            archive.add(python_dependencies / name, arcname=f"py/{name}", filter=filter_cache)


def exercise_parallel_sdk(platform, source):
    root = "/tmp/m05-parallel-sdk"
    node = "/opt/sandbox-automation/bin/node"
    python = "/opt/sandbox-automation/python/bin/python3"
    platform.guest(source, ["/bin/sh", "-ec", """
        umask 077
        mkdir -p "$1/node_modules"
        tar -xzf /usr/local/share/m05-sdk-fixture.tar.gz -C "$1"
        ln -s /opt/sandbox-automation/node_modules/undici "$1/node_modules/undici"
    """, "m05", root])
    results = {}
    for language, command in (
        ("python", ["/usr/bin/env", f"PYTHONPATH={root}/py", python, "-B", f"{root}/fixture.py"]),
        ("typescript", [node, f"{root}/fixture.mjs"]),
    ):
        report = json.loads(platform.guest(source, command))
        turns = report["turns"]
        assert len(turns) == 2 and len({row["session"] for row in turns}) == 2, report
        assert len({row["operation"] for row in turns}) == 2 and report["denied"] == 403, report
        assert platform.app("operations/" + report["deleted"])["state"] == "succeeded", report
        results[language] = report
    return results


def exercise(platform):
    machine, ref, operation = create_machine(platform)
    scenario = platform.args.scenario
    report = {"bundle": platform.bundle_id, "fixture_image": digest(platform.args.system_image),
              "machine": machine, "create_operation": operation}
    if scenario in ("candidate", "candidate-relay", "candidate-parallel", "candidate-recovery", "candidate-idle"):
        report["fixture_acp"] = platform.guest(ref, ["/usr/local/bin/agy", "--version"]).decode().strip()
        if scenario == "candidate":
            report["candidate"] = exercise_candidate(platform, machine, ref)
        elif scenario == "candidate-relay":
            report["candidate_relay"] = exercise_candidate_relay(platform, ref, remove_machine)
        elif scenario == "candidate-parallel":
            report["candidate_parallel"] = exercise_parallel_sdk(platform, ref)
        elif scenario == "candidate-recovery":
            report["candidate_recovery"] = exercise_recovery(platform, machine, ref)
        else:
            report["candidate_idle"] = exercise_idle_reclaim(platform, machine, ref)
    else:
        report["codex"] = setup_guest(platform, ref)
    if platform.args.scenario == "delegation":
        report["delegation"] = exercise_delegation(platform, ref)
    if platform.args.scenario in ("all", "sessions"):
        report["agent"] = exercise_session(platform, machine, ref)
        print("Session lifecycle", json.dumps(report["agent"]), flush=True)
        if platform.args.sandboxctl:
            report["cli_run"] = assert_cli_run(platform, machine)
            print("CLI run", json.dumps(report["cli_run"]), flush=True)
    if platform.args.scenario in ("all", "forks"):
        report["managed_fork"] = assert_managed_fork(platform, machine, ref)
        print("Managed Fork", json.dumps(report["managed_fork"]), flush=True)
        report["raw_fork"] = assert_raw_fork(platform, machine, ref)
        print("Raw Live Fork", json.dumps(report["raw_fork"]), flush=True)
    removed = remove_machine(platform, machine)
    assert not platform.app("machines")["items"]
    print(json.dumps({**report, "delete_operation": removed}), flush=True)
    if "agent" in report:
        assert report["agent"]["rex_session"], "managed Rex pane did not become available"


def stop_candidate_slice(unit):
    cgroup = Path("/sys/fs/cgroup") / unit
    if cgroup.exists():
        subprocess.run(["systemctl", "stop", unit], check=True)
        wait_for(lambda: not cgroup.exists(), timeout=10)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    def existing_path(value):
        return Path(value).resolve(strict=True)

    for name in ("bundle", "system-image", "platformd", "agent", "taskd", "taskctl", "task-runner"):
        parser.add_argument("--" + name, required=True, type=existing_path)
    for name in ("sandboxctl", "node", "codex", "rex", "provider"):
        parser.add_argument("--" + name, type=existing_path)
    parser.add_argument("--scenario", choices=("all", "sessions", "forks", "delegation", "candidate", "candidate-relay", "candidate-parallel", "candidate-recovery", "candidate-idle"), default="all")
    parser.add_argument("--guest-python-deps", type=existing_path)
    parser.add_argument("--work-dir", default="/var/tmp", type=Path)
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    candidate = args.scenario in ("candidate", "candidate-relay", "candidate-parallel", "candidate-recovery", "candidate-idle")
    if args.scenario in ("delegation", "candidate", "candidate-relay", "candidate-recovery", "candidate-idle") and not args.sandboxctl:
        parser.error(f"{args.scenario} requires --sandboxctl")
    if args.scenario == "candidate" and not args.node:
        parser.error("candidate requires --node and offline Python SDK dependencies on PYTHONPATH")
    if args.scenario == "candidate-parallel" and not args.guest_python_deps:
        parser.error("candidate-parallel requires --guest-python-deps with offline httpx dependencies")
    if not candidate and not all((args.codex, args.rex, args.provider)):
        parser.error(f"{args.scenario} requires --codex, --rex and --provider")
    if os.geteuid() != 0 or not Path("/dev/kvm").exists():
        parser.error("requires KVM and privileges to create private mount and network namespaces")
    if not args.isolated:
        subprocess.run(["unshare", "--mount", "--propagation", "private", "--net", "--",
                        sys.executable, "-B", __file__, *sys.argv[1:], "--isolated"], check=True)
        return
    with tempfile.TemporaryDirectory(prefix="m05-agents-", dir=args.work_dir) as directory, ExitStack() as cleanup:
        root = Path(directory)
        root.chmod(0o755)
        if candidate:
            unit = "smolvmciagent" + root.name.rsplit("-", 1)[-1] + ".slice"
            os.environ["SMOLVM_WORKER_SLICE_NAME"] = unit
            cleanup.callback(stop_candidate_slice, unit)
        image = root / "codex-system.ext4"
        copy_image(args.system_image, image)
        subprocess.run(["truncate", "-s", "+512M", image], check=True)
        subprocess.run(["resize2fs", image], check=True)
        if args.scenario in ("delegation", "candidate-relay"):
            subprocess.run(["debugfs", "-w", "-R", "rm /usr/local/bin/sandboxctl", image], check=True)
            inject_binary(image, args.sandboxctl, "/usr/local/bin/sandboxctl")
        subprocess.run(["debugfs", "-w", "-R", "rm /usr/local/bin/sandbox-agent-session", image], check=True)
        inject_binary(image, args.agent, "/usr/local/bin/sandbox-agent-session")
        if candidate:
            inject_binary(image, AGENT_FIXTURE, "/usr/local/bin/agy")
        else:
            inject_binary(image, args.codex, "/usr/local/bin/codex")
            inject_binary(image, args.rex, "/usr/local/bin/rex")
            inject_binary(image, args.provider, "/usr/local/bin/m05provider")
        if args.scenario == "candidate-parallel":
            fixture = root / "guest-sdk.tar.gz"
            parallel_sdk_archive(fixture, args.guest_python_deps)
            inject_binary(image, fixture, "/usr/local/share/m05-sdk-fixture.tar.gz")
        for name, binary in (("taskd", args.taskd), ("taskctl", args.taskctl), ("task-runner", args.task_runner)):
            destination = "/usr/local/bin/" + name
            subprocess.run(["debugfs", "-w", "-R", f"rm {destination}", image], check=True)
            inject_binary(image, binary, destination)
        args.system_image = image
        platform = Platform(args, root, cleanup, use_installation=True)
        try:
            platform.start()
            exercise(platform)
        except Exception:
            for name in ("platform.log", "serve.log", "worker.log"):
                log = root / name
                if log.exists():
                    print(name, log.read_text(errors="replace")[-5000:], file=sys.stderr)
            raise


if __name__ == "__main__":
    main()

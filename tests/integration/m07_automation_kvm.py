#!/usr/bin/env python3
"""Exercise M07 against a disposable Debian KVM machine and its real Guest relay."""

import argparse
import base64
from contextlib import ExitStack, closing
from datetime import datetime, timedelta, timezone
import hashlib
import json
import os
from pathlib import Path
import re
import signal
import sqlite3
import subprocess
import sys
import tempfile
import time

from managed_system_vsock import Platform, digest, request, wait_for, worker
from m05_agents_guest_kvm import assert_raw_fork
from m05_rex_guest_kvm import copy_image
from m07_guest_browser import verify_guest_browser
from m07_app_tools import AppProvider, CONNECTION, authorize_fixture, verify_app_tools


INSTALL = "/opt/sandbox-automation"
WORKSPACE = "/root/m07"

SDK_PROBE = r"""
import assert from 'node:assert/strict';
import {writeFile, access} from 'node:fs/promises';
import {setTimeout as delay} from 'node:timers/promises';
import {GuestClient} from '/opt/sandbox-automation/node_modules/@sandbox-platform/client/dist/node-guest.js';

const machine = process.argv[2];
const client = new GuestClient({python: '/opt/sandbox-automation/python/bin/python3'});
try {
    const identity = await client.identity();
    assert.equal(identity.machine_id, machine);
    assert.equal((await client.machines.get(machine)).machine_id, machine);
    await writeFile('/root/m07/sdk-ready', JSON.stringify({
        machine_id: identity.machine_id, execution_epoch: identity.execution_epoch,
        binding_generation: identity.binding_generation, node: process.version,
    }));
    for (let attempt = 0; attempt < 200; attempt++) {
        if (await access('/root/m07/sdk-renew').then(() => true, () => false)) {
            assert.equal((await client.machines.get(machine)).machine_id, machine);
            await writeFile('/root/m07/sdk-renewed', 'renewed');
            process.exitCode = 0;
            break;
        }
        if (attempt === 199) throw new Error('fixture did not request renewal');
        await delay(100);
    }
} finally {
    await client.close();
}
"""

SCHEDULED_SCRIPT = """
import { every, object } from "@sandbox-platform/automation";
import { writeFileSync } from "node:fs";
const state = object<{ count?: number, starts?: number }>("m07-schedule-fixture");
state.starts = (state.starts ?? 0) + 1;
writeFileSync("/root/m07/starts", String(state.starts));
console.log(`m07-start ${state.count ?? 0}`);
every("30s", ({scheduled_at}) => {
    state.count = (state.count ?? 0) + 1;
    console.log(`m07-tick ${state.count} ${scheduled_at}`);
    if (state.count === 1) throw new Error("m07-handler-error");
});
"""

SNAPSHOT_SCRIPT = """
import { every, object } from "@sandbox-platform/automation";
import { writeFileSync } from "node:fs";
const state = object<{ starts?: number, ticks?: number }>("m07-snapshot-fixture");
state.starts = (state.starts ?? 0) + 1;
writeFileSync("/root/m07/snapshot-starts", String(state.starts));
writeFileSync("/root/m07/snapshot-version", "version-one");
every("3s", () => {
    state.ticks = (state.ticks ?? 0) + 1;
    writeFileSync("/root/m07/snapshot-ticks", String(state.ticks));
});
"""

DESCRIPTION_PROVIDER = r"""
import { createServer } from 'node:http';
import { writeFile } from 'node:fs/promises';
const document = {
    name: 'Heartbeat', summary: 'Counts scheduled heartbeats.',
    trigger_explanation: 'Runs on a schedule.', overview: 'Tracks the heartbeat count.',
    behaviour: 'Increments the durable count.', notes: 'Counters survive restart.',
    nodes: [
        { id:'tick', label:'Schedule', description:'Runs at the configured cadence.' },
        { id:'count', label:'Increment count', description:'Updates the stored count.' },
    ],
    edges: [{from:'tick', to:'count'}],
};
let sequence = 0;
createServer(async (req, res) => {
    try {
        if (req.url === '/ready') return res.writeHead(204).end();
        if (req.url !== '/v1/responses' || req.method !== 'POST') return res.writeHead(404).end();
        let raw = '';
        for await (const piece of req) {
            raw += piece;
            if (raw.length > 2 ** 20) return res.writeHead(413).end();
        }
        const input = JSON.parse(raw);
        const text = input.input.filter(item => item.role === 'user')
            .flatMap(item => item.content.map(part => part.text ?? '')).join('\n');
        const sample = ['normal', 'secret', 'fail'].find(sample => text.includes('m07-desc-' + sample));
        if (!sample) return res.writeHead(422).end();
        await writeFile('/root/m07/provider-' + sample + '.json', JSON.stringify({
            containsFakeKey: /sk-proj-Z{40}/.test(text),
            sawSource: text.includes('every('),
        }));
        const number = ++sequence;
        const reply = sample === 'fail' ? 'invalid description fixture' : JSON.stringify(document);
        const response = {id:'resp_m07_' + number, object:'response', created_at:Math.trunc(Date.now()/1000),
            model:input.model, status:'in_progress', output:[]};
        const message = {id:'msg_m07_' + number, type:'message', role:'assistant', status:'completed',
            content:[{type:'output_text', text:reply, annotations:[]}]};
        const emit = (type, data) => res.write('event: ' + type + '\ndata: ' + JSON.stringify({type,...data}) + '\n\n');
        res.writeHead(200, {'Content-Type':'text/event-stream'});
        emit('response.created', {response});
        emit('response.output_text.delta', {item_id:message.id, output_index:0, content_index:0, delta:reply});
        emit('response.output_item.done', {output_index:0, item:message});
        emit('response.completed', {response:{...response, status:'completed', output:[message],
            usage:{input_tokens:5,input_tokens_details:{cached_tokens:0},output_tokens:7,
                output_tokens_details:{reasoning_tokens:0},total_tokens:12}}});
        res.end();
    } catch (error) {
        console.error(error.message);
        res.destroy();
    }
}).listen(18057, '127.0.0.1');
"""

CODEX_CONFIGURATION = """
model = "gpt-6.2-sol"
model_provider = "m07_fixture"
approval_policy = "never"

[model_providers.m07_fixture]
name = "M07 isolated loopback"
base_url = "http://127.0.0.1:18057/v1"
wire_api = "responses"
supports_websockets = false
request_max_retries = 0
stream_max_retries = 0

[analytics]
enabled = false
"""


def write_guest(platform, ref, name, contents):
    platform.guest(ref, ["/bin/sh", "-ec", 'umask 077; cat > "$1"', "m07", f"{WORKSPACE}/{name}"], contents)


def wait_guest_file(platform, ref, name):
    try:
        return wait_for(lambda: platform.guest(ref, ["/bin/cat", f"{WORKSPACE}/{name}"]),
                        timeout=25, retry=(RuntimeError, OSError))
    except TimeoutError:
        details = platform.guest(ref, ["/bin/cat", f"{WORKSPACE}/sdk.log"])
        raise AssertionError(details.decode()) from None


def verify_sdk_relay(platform, machine, ref):
    expires = (datetime.now(timezone.utc) + timedelta(minutes=10)).isoformat()
    grant = platform.change("guest-grants", "m07-guest-read-scope", {
        "source_machine_id": machine, "action": "machine.read", "automatic": True, "scope": "self",
        "expires_at": expires, "maximum_uses": 10, "maximum_concurrent": 2,
    }, status=200)
    grant_id = grant["grant_id"]
    write_guest(platform, ref, "sdk.mjs", SDK_PROBE)
    platform.guest(ref, ["/bin/sh", "-ec", '''
        nohup "$1/bin/node" "$2/sdk.mjs" "$3" >"$2/sdk.log" 2>&1 </dev/null &
    ''', "m07", INSTALL, WORKSPACE, machine])
    identity = json.loads(wait_guest_file(platform, ref, "sdk-ready"))
    assert identity["machine_id"] == machine and identity["execution_epoch"] == ref["execution_epoch"], identity

    # Expire the original credential in the fixture database while its SDK instance still has it cached.
    with closing(sqlite3.connect(platform.root / "platform/platform.db", timeout=5)) as db:
        old, = db.execute("SELECT id FROM guest_credentials WHERE grant_id=?", (grant_id,)).fetchone()
        db.execute("UPDATE guest_credentials SET expires_at=0 WHERE id=?", (old,))
        db.commit()
    platform.guest(ref, ["/usr/bin/touch", f"{WORKSPACE}/sdk-renew"])
    assert wait_guest_file(platform, ref, "sdk-renewed") == b"renewed"
    with closing(sqlite3.connect(platform.root / "platform/platform.db", timeout=5)) as db:
        total, renewed = db.execute(
            "SELECT count(*),sum(CASE WHEN expires_at>0 AND id<>? THEN 1 ELSE 0 END) "
            "FROM guest_credentials WHERE grant_id=?", (old, grant_id)).fetchone()
    assert (total, renewed) == (2, 1), (total, renewed)
    python_version = platform.guest(ref, [f"{INSTALL}/python/bin/python3", "--version"]).decode().strip()
    print("Guest SDK discovery and renewal", json.dumps({**identity, "python": python_version,
                                                          "credentials_issued": total}), flush=True)


def enrolled_device(platform):
    path = "auth/device-authorizations"
    proof = base64.urlsafe_b64encode(os.urandom(32)).decode().rstrip("=")
    challenge = hashlib.sha256(proof.encode()).hexdigest()
    authorization, _ = request(platform.api_connection(), "POST", "/v1/" + path, {
        "label": "M07 integration fixture", "platform": "linux/amd64", "client_version": "m07",
        "exchange_challenge": challenge,
    }, status=201)
    path += "/" + authorization["authorization_id"]
    platform.change(path + "/decision", "m07-approve-device", {
        "user_code": authorization["user_code"], "decision": "approved",
    }, status=200)
    device, _ = request(platform.api_connection(), "POST", "/v1/" + path + "/exchange",
                        {"exchange_proof": proof})
    return device["device"]["device_id"], device["credential"]


def start_automation(platform, machine, credential, name, *, args=None):
    view = platform.app("machines/" + machine)
    path = f"/v1/machines/{machine}/automations/run"
    headers = {"If-Control-Epoch": platform.epoch, "Idempotency-Key": "m07-run-" + name,
               "If-Match": f'"{view["revision"]}"', "Authorization": "Bearer " + credential}
    body = {"entry_path": f"{WORKSPACE}/{name}.run.ts", "expected_generation": view["binding_generation"]}
    if args:
        body["args"] = args
    run, _ = request(platform.api_connection(), "POST", path, body, headers, status=202)
    replay, _ = request(platform.api_connection(), "POST", path, body, headers, status=202)
    assert run["id"] == replay["id"] and run["operation_id"] == replay["operation_id"], (run, replay)
    return run


def run_ready(platform, run, predicate):
    def ready():
        path = "automation-runs/" + run["id"]
        current = platform.app(path)
        if predicate(current):
            return current
        if current["state"] in ("failed", "exited"):
            raise AssertionError((current, log_bytes(platform, path, "stdout"), log_bytes(platform, path, "stderr")))
        return None
    return wait_for(ready, timeout=55)


def log_bytes(platform, resource, stream):
    answer = platform.app(f"{resource}/logs?stream={stream}&offset=0")
    assert not answer.get("gap"), answer
    return base64.b64decode(answer.get("data_base64", ""))


def verify_one_shot(platform, machine, ref, credential):
    write_guest(platform, ref, "message.ts", 'export const message = "m07-local-import";\n')
    write_guest(platform, ref, "once.run.ts", '''import { message } from "./message.ts";
console.log(message, process.argv.at(-1));
console.error("m07-stderr");
process.exitCode = 23;
''')
    run = start_automation(platform, machine, credential, "once", args=["m07-argument"])
    exit_row = run_ready(platform, run, lambda state: state.get("exit_code") is not None)
    path = "automation-runs/" + run["id"]
    stdout, stderr = (log_bytes(platform, path, stream) for stream in ("stdout", "stderr"))
    assert exit_row["exit_code"] == 23 and not exit_row.get("job_id"), (exit_row, stdout, stderr)
    assert stdout == b"m07-local-import m07-argument\n", (exit_row, stdout)
    assert stderr == b"m07-stderr\n", (exit_row, stderr)
    assert not platform.app("automations")["items"], exit_row
    print("One-shot", json.dumps({"run": run["id"], "operation": run["operation_id"],
                                 "exit_code": exit_row["exit_code"]}), flush=True)
    if platform.args.sandboxctl:
        proc = subprocess.run([platform.args.sandboxctl, "run", "--machine", machine,
                               f"{WORKSPACE}/once.run.ts", "--", "m07-cli"],
                              capture_output=True, timeout=80, env={**os.environ,
                                  "SANDBOX_URL": platform.origin, "SANDBOX_TOKEN": credential,
                                  "SANDBOXCTL_CONFIG_DIR": str(platform.root / "cli-profile")})
        assert (proc.returncode, proc.stdout, proc.stderr) == (
            23, b"m07-local-import m07-cli\n", b"m07-stderr\n"), proc
        assert not platform.app("automations")["items"]
        print("CLI one-shot preserved separate streams and exit 23", flush=True)


def verify_guest_launch(platform, machine, ref):
    """Use the product CLI from the Guest, with a dedicated and revocable self grant."""
    cli = ["/usr/local/bin/sandboxctl", "guest", "run"]
    once = f"{WORKSPACE}/guest-once.run.ts"
    scheduled = f"{WORKSPACE}/guest-scheduled.run.ts"
    write_guest(platform, ref, "guest-once.run.ts", """
console.log("guest-once", process.argv.at(-1));
console.error("guest stderr");
process.exitCode = 23;
""")
    write_guest(platform, ref, "guest-scheduled.run.ts", """
import { every } from "@sandbox-platform/automation";
import { appendFileSync } from "node:fs";
every("5s", () => appendFileSync("/root/m07/guest-ticks", "ran\\n"));
""")

    def run(*args, expected=0):
        raw = platform.guest(ref, ["/usr/local/bin/sandboxctl", "--json", "guest", "run", *args], expected=expected)
        return [json.loads(line) for line in raw.decode().splitlines()]

    def rejected(*args):
        raw = platform.guest(ref, ["/bin/sh", "-ec", 'if "$@" 2>"$0"; then exit 7; fi; cat "$0"',
                                   f"{WORKSPACE}/guest-denied", *cli, *args])
        return raw if b"PERMISSION_DENIED" in raw or b"403" in raw else None

    assert rejected(once), "ungranted launch should be forbidden"

    grant = platform.change("guest-grants", "m07-guest-automation-grant", {
        "source_machine_id": machine, "action": "automation.run", "automatic": True, "scope": "self",
        "maximum_uses": 100, "expires_at": (datetime.now(timezone.utc) + timedelta(hours=1)).isoformat(),
    }, status=200)

    # Check the relay directly in addition to the product CLI.
    code = """
import http.client, json, socket, sys
class GuestRelay(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_VSOCK, socket.SOCK_STREAM)
        self.sock.settimeout(10)
        self.sock.connect((socket.VMADDR_CID_HOST, 6001))
client = GuestRelay("guest-relay")
client.request("POST", "/v1/guest/credential",
               json.dumps({"action": "automation.run", "target_machine_id": sys.argv[1]}),
               {"Content-Type": "application/json"})
assert client.getresponse().status == 403
"""
    platform.guest(ref, [f"{INSTALL}/python/bin/python3", "-c", code, "m_unrelated"])
    records = run(once, "--", "m07-argument", expected=23)
    finished = records[-1]
    assert finished["exit_code"] == 23 and not finished.get("job_id"), finished
    chunks = {record["stream"]: base64.b64decode(record["data"]) for record in records[:-1]}
    assert chunks == {"stdout": b"guest-once m07-argument\n", "stderr": b"guest stderr\n"}, records
    assert run("receipt", finished["id"])[-1]["exit_code"] == 23

    job = run(scheduled)[-1]["job_id"]
    assert run("status", job)[-1]["state"] == "background"
    marker = f"{WORKSPACE}/guest-ticks"
    wait_for(lambda: platform.guest(ref, ["/usr/bin/test", "-s", marker]) == b"", retry=(RuntimeError,))
    ticks = platform.guest(ref, ["/usr/bin/wc", "-l", marker]).decode().split()[0]
    assert int(ticks) >= 1, ticks

    path = f"machines/{machine}"
    paused = platform.wait_capability(path, "state.hibernate")
    platform.complete(platform.change(path + "/hibernate", "m07-guest-automation-hibernate", {}, paused))
    assert platform.app(path)["power_state"] == "hibernated"
    platform.app("guest-grants/" + grant["grant_id"], "DELETE", {},
                 {"If-Control-Epoch": platform.epoch, "Idempotency-Key": "m07-guest-automation-revoke",
                  "If-Match": f'"{grant["revision"]}"'}, 200)
    time.sleep(6)
    assert platform.app(path)["power_state"] == "hibernated"
    platform.complete(platform.change(path + "/start", "m07-guest-automation-resume",
                                      {"expected_power_state": "hibernated"}, platform.app(path)))
    _, ref = platform.context(machine)
    # A Worker that just resumed a snapshot can still be attaching its relay.
    # Demand an actual authorization response after it becomes reachable.
    wait_for(lambda: rejected("status", job), timeout=20)
    time.sleep(6)
    assert platform.guest(ref, ["/usr/bin/wc", "-l", marker]).decode().split()[0] == ticks
    print("Guest automation launch", json.dumps({
        "one_shot": finished["id"], "job": job, "ticks_before_revoke": int(ticks),
        "ticks_after_revoke": int(ticks), "cross_machine": 403, "revoked": 403,
    }), flush=True)


def verify_ordinary_task(platform, machine):
    path = f"machines/{machine}"
    started = platform.change(path + "/tasks", "m07-ordinary-task", {
        "argv": ["/bin/echo", "m07-ordinary-task"],
    }, platform.app(path))
    task = "tasks/" + platform.complete(started)["result"]["task_id"]
    state = wait_for(lambda: platform.app(task)["state"] == "succeeded")
    assert state
    output = platform.app(task + "/output?stream=stdout")
    assert base64.b64decode(output["data_base64"]) == b"m07-ordinary-task\n", output
    print("Ordinary Task", json.dumps({"task": task, "operation": started["operation_id"]}), flush=True)


def verify_descriptions(platform, machine, ref, credential):
    platform.guest(ref, ["/usr/bin/mkdir", "-p", f"{WORKSPACE}/codex"])
    write_guest(platform, ref, "description-provider.mjs", DESCRIPTION_PROVIDER)
    write_guest(platform, ref, "codex/config.toml", CODEX_CONFIGURATION)
    platform.guest(ref, ["/bin/sh", "-ec", '''
        nohup "$1/bin/node" "$2/description-provider.mjs" >"$2/provider.log" 2>&1 </dev/null &
    ''', "m07", INSTALL, WORKSPACE])
    wait_for(lambda: platform.guest(ref, [f"{INSTALL}/bin/node", "-e",
        "if ((await fetch('http://127.0.0.1:18057/ready')).status !== 204) process.exit(1); console.log('ready')"]),
        retry=(RuntimeError, OSError))
    environment = f"machines/{machine}/environment"
    revision = platform.app(environment)["revision"]["machine"]
    platform.app(environment, "PUT", {"env": {"CODEX_HOME": f"{WORKSPACE}/codex"}}, {
        "If-Control-Epoch": platform.epoch, "Idempotency-Key": "m07-fixture-harness-env",
        "If-Match": f'"{revision}"',
    }, 200)
    assert platform.guest(ref, ["/usr/local/bin/codex", "--version"]).strip() == b"codex-cli 0.172.0"

    for sample in ("normal", "secret", "fail"):
        name = "m07-desc-" + sample
        script = f'''import {{ every }} from "@sandbox-platform/automation";
console.log("{name}");
every("1h", () => {{}});
'''
        if sample == "secret":
            script += 'const fake_api_key = "sk-proj-' + "Z" * 48 + '";\n'
        write_guest(platform, ref, name + ".run.ts", script)
        run = start_automation(platform, machine, credential, name)
        active = run_ready(platform, run, lambda row: row["state"] == "background")
        job_resource = "automations/" + active["job_id"]

        def settled():
            current = platform.app(job_resource + "/description")
            return current if current["state"] in ("ready", "failed") else None

        description = wait_for(settled, timeout=130)
        assert description["source_hash"] == active["source_hash"], (description, active)
        assert description["state"] == ("failed" if sample == "fail" else "ready"), description
        if sample == "fail":
            assert description.get("reason") and not description.get("document"), description
        else:
            assert description["document"]["name"] == "Heartbeat", description
        received = json.loads(platform.guest(ref, ["/bin/cat", f"{WORKSPACE}/provider-{sample}.json"]))
        assert received == {"containsFakeKey": False, "sawSource": True}, received
        job = platform.app(job_resource)
        assert job["state"] == "background" and job["registrations"][0]["spec"] == "1h", job
        if sample == "normal":
            verify_browser(platform, machine, job, description=description["document"])
        print("Guest Codex description", json.dumps({"sample": sample, "job": job["id"],
              "source_hash": description["source_hash"], "state": description["state"], **received}), flush=True)
        remove_job(platform, job)


def verify_schedule(platform, machine, ref, device_id, credential, *, suspend):
    write_guest(platform, ref, "scheduled.run.ts", SCHEDULED_SCRIPT)
    run = start_automation(platform, machine, credential, "scheduled")
    active = run_ready(platform, run, lambda state: state.get("job_id") and state["state"] == "background")
    job_resource = f"automations/{active['job_id']}"
    job = platform.app(job_resource)
    assert job["source_device_id"] == device_id and job["attempt"] == 1, job
    registration, = job["registrations"]
    assert registration["kind"] == "schedule" and registration["spec"] == "30s" and registration["next_at"], job
    observed = {"job": job["id"], "generation": job["generation"], "source_device_id": device_id,
                "schedule": registration["next_at"]}
    if suspend:
        path = f"machines/{machine}"
        activity = "/run/sandbox-automation/" + active["id"] + ".json"
        wait_for(lambda: not json.loads(platform.guest(ref, ["/bin/cat", activity]))["busy"],
                 timeout=10, retry=(RuntimeError, OSError))
        standby = platform.change(path + "/standby", "m07-standby", {}, platform.app(path))
        platform.complete(standby)
        observed["standby_operation"] = standby["operation_id"]
        def power():
            return worker(platform.worker, "GetLifecycleStatus", route_id="deep",
                          bundle_digest=platform.bundle_id, expected=ref)["power"]
        wait_for(lambda: power() == "STANDBY", timeout=12, retry=(OSError, RuntimeError))
        observed["standby_observed"] = datetime.now(timezone.utc).isoformat()
        print("Observed physical standby before scheduled wake", json.dumps(observed), flush=True)
        wait_for(lambda: power() == "RUNNING", timeout=50, retry=(OSError, RuntimeError))
        _, awakened = platform.context(machine)
        observed["wake_observed"] = datetime.now(timezone.utc).isoformat()
        observed["observed_execution_epoch"] = awakened["execution_epoch"]
        assert awakened["execution_epoch"] == ref["execution_epoch"], (ref, awakened)
    wait_for(lambda: b"m07-tick 1 " in log_bytes(platform, job_resource, "stdout"), timeout=40)
    wait_for(lambda: b"m07-handler-error" in log_bytes(platform, job_resource, "stderr"), timeout=10)
    after = platform.app(job_resource)
    assert after["state"] == "background" and after["attempt"] == job["attempt"], after
    assert after["source_device_id"] == device_id and after["generation"] == job["generation"], after
    print("Schedule woke standby Guest" if suspend else "Guest schedule and durable counter",
          json.dumps(observed), flush=True)
    return after


def verify_browser(platform, machine, job, *, description=None):
    args = platform.args
    if args.browser:
        script = Path(__file__).with_name("m07_automation_browser.mjs")
        env = dict(os.environ)
        if args.browser_libs:
            env["LD_LIBRARY_PATH"] = str(args.browser_libs)
        expected = [json.dumps({
            "summary": description["summary"], "explanation": description["trigger_explanation"],
            "schedule": job["registrations"][0]["spec"],
        })] if description else []
        subprocess.run([args.node, script, args.browser, platform.origin, machine, job["id"], *expected],
                       input=platform.cookie, text=True, check=True, timeout=70, env=env)


def test_job_lifecycle(platform, job, ref):
    path = f"automations/{job['id']}"
    platform.change(path + "/stop", "m07-job-stop-" + job["id"], {}, status=200)
    stopped = wait_for(lambda: row if (row := platform.app(path))["state"] == "exited" else None)
    assert stopped["source_device_id"] == job["source_device_id"], stopped
    write_guest(platform, ref, "scheduled.run.ts", SCHEDULED_SCRIPT.replace("m07-start", "m07-revised"))
    run = restart_job(platform, job, "m07-job-restart-" + job["id"])
    active = run_ready(platform, run, lambda state: state["state"] == "background")
    updated = platform.app(path)
    assert active["job_id"] == job["id"] and updated["generation"] > job["generation"], (active, updated)
    assert updated["source_hash"] != job["source_hash"], updated
    assert updated["source_device_id"] == job["source_device_id"] and updated["attempt"] == 1, updated
    assert len(updated["registrations"]) == 1, updated
    logs = log_bytes(platform, path, "stdout")
    assert b"m07-start" not in logs and re.search(rb"m07-revised [1-9]\d*", logs), logs
    remove_job(platform, updated)
    print("Stop, revise, restart and remove", json.dumps({
        "job": job["id"], "from_generation": job["generation"], "new_generation": updated["generation"],
        "restart_operation": run["operation_id"]}), flush=True)


def remove_job(platform, job):
    job_id = job["id"]
    path = f"automations/{job_id}"
    platform.change(path, "m07-job-remove-" + job_id, {}, method="DELETE", status=200)
    assert all(item["id"] != job_id for item in platform.app("automations")["items"])


def restart_job(platform, job, key):
    machine = platform.app(f"machines/{job['machine_id']}")
    return platform.app(f"automations/{job['id']}/restart", "POST", {}, {
        "If-Control-Epoch": platform.epoch, "Idempotency-Key": key,
        "If-Match": f'"{machine["revision"]}"',
    }, 202)


def remove_machine(platform, machine):
    path = f"machines/{machine}"
    before = platform.wait_capability(path, "lifecycle.stop", timeout=40)
    if before["power_state"] in ("standby", "hibernated"):
        action = "wake" if before["power_state"] == "standby" else "start"
        platform.complete(platform.change(path + "/" + action, "m07-cleanup-wake-" + machine, {}, before))
        before = platform.app(path)
    platform.complete(platform.change(path + "/stop", "m07-stop-" + machine, {}, before))
    after = platform.app(path)
    removed = platform.change(path, "m07-delete-" + machine, {}, after, method="DELETE")
    platform.complete(removed)
    return removed["operation_id"]


def verify_managed_fork(platform, source, ref, job):
    path = f"machines/{source}"
    platform.guest(ref, ["/bin/sync"])
    if platform.args.trace_worker:
        tracer = subprocess.Popen(["strace", "-f", "-tt", "-e", "trace=%file", "-e", "status=failed",
                                   "-o", platform.args.trace_worker, "-p", str(platform.broker.pid)],
                                  stdout=subprocess.DEVNULL)

        def detach():
            if tracer.poll() is None:
                tracer.send_signal(signal.SIGINT)
                tracer.wait(timeout=10)

        platform.stack.callback(detach)
    fork = platform.change(path + "/fork-batches", "m07-managed-fork", {
        "children": [{"name": "M07 managed child"}], "require_independent": True,
    }, platform.wait_capability(path, "state.fork_batch"))
    try:
        completed = platform.complete(fork)
    except (RuntimeError, TimeoutError):
        catalog = (platform.root / "catalog/catalog.sqlite").as_uri() + "?mode=ro"
        with closing(sqlite3.connect(catalog, uri=True)) as db:
            print("Managed Fork Worker receipt", fork["operation_id"], db.execute(
                "SELECT stage,error,source_released FROM managed_fork_batches WHERE operation_id=?",
                (fork["operation_id"],)).fetchall(), flush=True)
            children = db.execute("SELECT ordinal,instance_id,operation_id,attempt,cancelled "
                                  "FROM managed_fork_children WHERE batch_id=?", (fork["operation_id"],)).fetchall()
            print("Managed Fork Worker child attempts", json.dumps(children), flush=True)
        print("Managed Fork native operation", json.dumps(platform.native("/operations/" + fork["operation_id"])),
              flush=True)
        raise
    child, = completed["children"]
    assert child["state"] == "ready" and completed["source_lock_released"], completed
    assert completed["result"]["paused_automations"] == 1, completed
    child_machine = child["machine_id"]
    try:
        _, child_ref = platform.context(child_machine)
        child_job, = platform.app("automations?machine_id=" + child_machine)["items"]
        assert child_job["id"] != job["id"] and child_job["state"] == "paused", child_job
        assert not any(r.get("provider_id") for r in child_job["registrations"]), child_job
        assert platform.guest(child_ref, ["/bin/cat", f"{WORKSPACE}/starts"]) == b"1"
        assert platform.app("automations/" + job["id"])["state"] == "background"
        print("Managed Fork published paused Automation", json.dumps({
            "operation": fork["operation_id"], "child": child_machine, "job": child_job["id"],
            "capture": completed["result"]["capture_id"], "paused_automations": 1,
            "source_lock_released": completed["source_lock_released"],
        }), flush=True)
        run = restart_job(platform, child_job, "m07-child-restart")
        launched = run_ready(platform, run, lambda state: state["state"] == "background")
        assert launched["job_id"] == child_job["id"] and launched["task_id"] != job["task_id"], launched
        assert platform.guest(child_ref, ["/bin/cat", f"{WORKSPACE}/starts"]) == b"2"
        assert platform.guest(ref, ["/bin/cat", f"{WORKSPACE}/starts"]) == b"1"
        child_path = "automations/" + child_job["id"]
        assert re.search(rb"m07-start [1-9]\d*", log_bytes(platform, child_path, "stdout"))
        independent = platform.app(child_path)
        assert independent["registrations"][0]["kind"] == "schedule", independent
        remove_job(platform, independent)
        print("Managed Fork and independent restart", json.dumps({
            "fork_operation": fork["operation_id"], "paused_automations": completed["result"]["paused_automations"],
            "source_job": job["id"], "child_job": child_job["id"], "child_restart": run["operation_id"],
        }), flush=True)
    finally:
        remove_machine(platform, child_machine)


def verify_managed_snapshot(platform, source, ref, credential):
    def read(execution, name):
        return platform.guest(execution, ["/bin/cat", f"{WORKSPACE}/snapshot-{name}"])

    def tick(execution):
        return int(read(execution, "ticks"))

    def jobs(machine):
        return platform.app("automations?machine_id=" + machine)["items"]

    def description(job):
        return platform.app(f"automations/{job['id']}/description")

    path = f"machines/{source}"
    write_guest(platform, ref, "snapshot.run.ts", SNAPSHOT_SCRIPT)
    run = start_automation(platform, source, credential, "snapshot")
    active = run_ready(platform, run, lambda row: row.get("job_id") and row["state"] == "background")
    original, = jobs(source)
    assert original["id"] == active["job_id"], original
    write_guest(platform, ref, "snapshot-excluded.run.ts",
                'import {every} from "@sandbox-platform/automation"; every("1h", () => {});')
    excluded = start_automation(platform, source, credential, "snapshot-excluded")
    exited = run_ready(platform, excluded, lambda row: row.get("job_id") and row["state"] == "background")
    platform.change(f"automations/{exited['job_id']}/stop", "m07-snapshot-exclude", {}, status=200)
    wait_for(lambda: platform.app(f"automations/{exited['job_id']}")["state"] == "exited")

    # Seed the completed document store in the isolated fixture.
    document = {"name": "Snapshot timer", "summary": "Saved summary", "nodes": [], "edges": []}
    with closing(sqlite3.connect(platform.root / "platform/platform.db", timeout=5)) as db, db:
        db.execute("""INSERT INTO automation_descriptions
            (job_id,source_hash,state,truncated,reason,document_json,created_at) VALUES (?,?,'ready',0,'',?,?)
            ON CONFLICT(job_id,source_hash) DO UPDATE SET state='ready',reason='',document_json=excluded.document_json""",
                   (original["id"], original["source_hash"], json.dumps(document), int(time.time() * 1000)))
    desc_path = f"automations/{original['id']}/description/name"
    platform.change(desc_path, "m07-snapshot-original-name", {"name": "Saved timer"}, method="PUT", status=200)
    saved_description = description(original)
    assert saved_description["state"] == "ready" and saved_description["name"] == "Saved timer", saved_description
    retries = (OSError, RuntimeError, ValueError)
    before = wait_for(lambda: tick(ref), retry=retries)
    platform.guest(ref, ["/bin/sync"])
    source_view = platform.wait_capability(path, "state.checkpoint")
    save_body = {"capture_mode": "vm", "purpose": "clone", "name": "m07-snapshot"}
    save = platform.change(path + "/snapshots", "m07-managed-snapshot", save_body, source_view)
    saved = platform.complete(save)["result"]
    assert saved["managed_automations"] is True and saved["captured_automations"] == 1, saved
    snapshot = saved["snapshot_id"]
    item = platform.app("snapshots/" + snapshot)
    assert item["managed_automations"] is True and item["captured_automations"] == 1, item
    assert item["vm_provenance"]["operation_id"] == save["operation_id"], item
    assert item["vm_provenance"]["runtime_capture_id"] == saved["capture_id"], item
    versions = platform.app("snapshot-names/m07-snapshot/versions")
    fixed, = versions["items"]
    assert fixed["snapshot_version"]["version"] == snapshot and fixed["managed_automations"], fixed
    assert platform.context(source)[1] == ref, ref
    wait_for(lambda: tick(ref) > before, retry=retries)

    platform.change(desc_path, "m07-snapshot-new-name", {"name": "New source timer"}, method="PUT", status=200)
    platform.change(f"automations/{original['id']}/stop", "m07-snapshot-source-stop", {}, status=200)
    write_guest(platform, ref, "snapshot.run.ts", SNAPSHOT_SCRIPT.replace("version-one", "version-two"))
    updated_run = restart_job(platform, original, "m07-snapshot-source-restart")
    run_ready(platform, updated_run, lambda row: row["state"] == "background")
    current = platform.app("automations/" + original["id"])
    assert current["source_hash"] != original["source_hash"], current
    assert read(ref, "version") == b"version-two" and read(ref, "starts") == b"2"

    body = {"from_snapshot": f"m07-snapshot@{snapshot}", "name": "M07 snapshot child"}
    restore = platform.change("restores", "m07-managed-restore", body)
    completed = platform.complete(restore)
    replay = platform.change("restores", "m07-managed-restore", body)
    assert replay["operation_id"] == restore["operation_id"], replay
    result = completed["result"]
    assert result["managed_automations"] is True and result["paused_automations"] == 1, completed
    child = completed["machine_id"]
    try:
        _, child_ref = platform.context(child)
        assert child_ref["instance_id"] != ref["instance_id"], child_ref
        paused, = jobs(child)
        assert paused["id"] != original["id"] and paused["state"] == "paused", paused
        assert paused["source_hash"] == original["source_hash"], paused
        assert not paused.get("task_id") and not any(r.get("provider_id") or r.get("next_at")
                                                     for r in paused["registrations"]), paused
        assert description(paused) == saved_description, description(paused)
        ticks = tick(child_ref)
        assert before <= ticks <= tick(ref), ticks
        assert read(child_ref, "starts") == b"1" and read(child_ref, "version") == b"version-one"
        time.sleep(7)
        assert tick(child_ref) == ticks and read(child_ref, "starts") == b"1"
        assert jobs(child) == [paused], jobs(child)

        child_run = restart_job(platform, paused, "m07-snapshot-child-restart")
        launched = run_ready(platform, child_run, lambda row: row["state"] == "background")
        independent, = jobs(child)
        assert independent["id"] == paused["id"] and independent["generation"] > paused["generation"], independent
        assert launched["task_id"] not in (original["task_id"], current["task_id"]), launched
        registration, = independent["registrations"]
        assert registration["kind"] == "schedule" and registration["next_at"], independent
        assert read(child_ref, "starts") == b"2" and read(child_ref, "version") == b"version-one"
        wait_for(lambda: tick(child_ref) > ticks, retry=retries)
        assert read(ref, "starts") == b"2" and read(ref, "version") == b"version-two"
        print("Managed Snapshot and independent restart", json.dumps({
            "save_operation": save["operation_id"], "snapshot": snapshot, "capture": saved["capture_id"],
            "restore_operation": restore["operation_id"], "source": source, "child": child,
            "source_job": original["id"], "child_job": paused["id"], "child_job_generation": independent["generation"],
            "child_restart_operation": child_run["operation_id"], "paused_automations": result["paused_automations"],
            "child_ticks_at_capture": ticks, "child_ticks_after_restart": tick(child_ref),
        }), flush=True)
        remove_job(platform, independent)
    finally:
        remove_machine(platform, child)


def exercise(platform):
    memory = {"snapshot": 512, "guest-browser": 1536}.get(platform.args.scenario, 1024)
    spec = {}
    if platform.args.scenario == "app-tools":
        authorize_fixture(platform)
        spec = {"spec": {"version": 1, "connections": {"github": CONNECTION}}}
    accepted = platform.change("machines", "m07-create", {
        "template_id": "t_system", "name": "M07 fixture", "boot_mode": "system",
        "runtime_instance_id": platform.serve_id, "start": True,
        "resources": {"cpu_count": 2, "memory_mib": memory},
        **spec,
    })
    machine = platform.complete(accepted)["machine_id"]
    path = "machines/" + machine
    print("Created fixture", json.dumps({"machine": machine, "operation": accepted["operation_id"],
                                        "bundle": platform.bundle_id}), flush=True)
    try:
        wait_for(lambda: platform.app(path).get("task_metadata_status") == "complete")
        _, ref = platform.context(machine)
        platform.guest(ref, ["/usr/bin/mkdir", "-p", WORKSPACE])
        if platform.args.scenario == "app-tools":
            verify_app_tools(platform, machine, ref, platform.app_provider, WORKSPACE, INSTALL, write_guest)
        if platform.args.scenario == "guest-browser":
            verify_guest_browser(platform, machine, ref)
        if platform.args.scenario == "guest-launch":
            verify_guest_launch(platform, machine, ref)
        if platform.args.scenario == "sdk":
            verify_sdk_relay(platform, machine, ref)
        if platform.args.scenario not in ("sdk", "app-tools"):
            verify_ordinary_task(platform, machine)
        if platform.args.scenario == "raw":
            platform.guest(ref, ["/usr/bin/mkdir", "-p", "/tmp/m05-provider"])
            print("Raw Fork", json.dumps(assert_raw_fork(platform, machine, ref)), flush=True)
        if platform.args.scenario == "snapshot":
            _, credential = enrolled_device(platform)
            verify_managed_snapshot(platform, machine, ref, credential)
        if platform.args.scenario in ("one-shot", "wake", "fork", "descriptions"):
            device_id, credential = enrolled_device(platform)
            print("Authenticated source device", device_id, flush=True)
            if platform.args.scenario == "descriptions":
                verify_descriptions(platform, machine, ref, credential)
            else:
                verify_one_shot(platform, machine, ref, credential)
            if platform.args.scenario in ("wake", "fork"):
                job = verify_schedule(platform, machine, ref, device_id, credential,
                                      suspend=platform.args.scenario == "wake")
                verify_browser(platform, machine, job)
                if platform.args.scenario == "fork":
                    verify_managed_fork(platform, machine, ref, job)
                test_job_lifecycle(platform, job, ref)
    finally:
        if platform.platform.poll() is None:
            removed = remove_machine(platform, machine)
            assert not platform.app("machines")["items"]
            print("Deleted fixture", removed, flush=True)


class M07Platform(Platform):
    def spawn(self, command, log):
        ratio = self.args.storage_oversub_ratio
        if log != "worker.log" or ratio is None:
            return super().spawn(command, log)
        inherited = self.env
        self.env = {**inherited, "SMOLVM_WORKER_STORAGE_OVERSUB_RATIO": str(ratio)}
        try:
            return super().spawn(command, log)
        finally:
            self.env = inherited

    def sync_storage_oversubscription(self):
        ratio = self.args.storage_oversub_ratio
        if ratio is None:
            return
        path = "system/oversubscription"

        def editable_policy():
            current = self.app(path)
            return current if current["editable"] else None

        current = wait_for(editable_policy, timeout=15, retry=(OSError, RuntimeError))
        updated = self.app(path, "PATCH", {"storage_ratio": ratio}, {
            "If-Control-Epoch": self.epoch,
            "If-Match": f'"{current["revision"]}"',
            "Idempotency-Key": "m07-storage-oversubscription",
        }, 200)
        assert updated["storage_ratio"] == ratio, updated
        assert (updated["cpu_ratio"], updated["memory_ratio"]) == (current["cpu_ratio"], current["memory_ratio"]), updated
        print("Fixture storage oversubscription", json.dumps({
            "storage_ratio": ratio, "effective_storage_bytes": updated["effective"]["storage_bytes"],
            "cpu_ratio": updated["cpu_ratio"], "memory_ratio": updated["memory_ratio"],
        }), flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("bundle", "system-image", "platformd"):
        parser.add_argument("--" + name, required=True, type=lambda value: Path(value).resolve(strict=True))
    image_mode = parser.add_mutually_exclusive_group(required=True)
    image_mode.add_argument("--guest-overlay", type=lambda value: Path(value).resolve(strict=True),
                            help="Install a Guest overlay into a disposable image copy")
    image_mode.add_argument("--installed-guest", action="store_true",
                            help="Import the installed system image read-only and use an ext4 work directory")
    parser.add_argument("--storage-oversub-ratio", type=float,
                        help="Set the isolated installed Guest storage ratio, from 1 to 16")
    parser.add_argument("--sandboxctl", type=lambda value: Path(value).resolve(strict=True))
    parser.add_argument("--browser", type=lambda value: Path(value).resolve(strict=True))
    parser.add_argument("--browser-libs", type=lambda value: Path(value).resolve(strict=True))
    parser.add_argument("--codex", type=lambda value: Path(value).resolve(strict=True))
    parser.add_argument("--trace-worker", type=Path)
    parser.add_argument("--composio-worker", type=lambda value: Path(value).resolve(strict=True),
                        help="Installed Composio worker.mjs with its pinned dependencies")
    parser.add_argument("--node", default="node")
    parser.add_argument("--work-dir", default=Path("/var/tmp"), type=Path)
    parser.add_argument("--scenario", choices=("sdk", "one-shot", "wake", "fork", "raw", "descriptions", "snapshot", "guest-launch", "guest-browser", "app-tools", "organization-shared-tools"), default="wake")
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if args.scenario in ("app-tools", "organization-shared-tools") and args.composio_worker is None:
        parser.error("app-tools and organization-shared-tools require --composio-worker")
    if args.storage_oversub_ratio is not None:
        if not args.installed_guest:
            parser.error("--storage-oversub-ratio requires --installed-guest")
        if not 1 <= args.storage_oversub_ratio <= 16:
            parser.error("--storage-oversub-ratio must be between 1 and 16")
    if args.installed_guest and args.codex:
        parser.error("--codex installs into the fixture and requires --guest-overlay")
    if args.scenario == "descriptions" and args.guest_overlay and args.codex is None:
        parser.error("the descriptions overlay scenario requires the pinned Guest Codex binary")
    if os.geteuid() != 0 or not Path("/dev/kvm").exists():
        parser.error("requires KVM and privileges to create private mount and network namespaces")
    if not args.isolated:
        subprocess.run(["unshare", "--mount", "--propagation", "private", "--net", "--",
                        sys.executable, "-B", __file__, *sys.argv[1:], "--isolated"], check=True)
        return
    if args.storage_oversub_ratio is not None and any(
        (Path("/proc/self/ns") / ns).samefile(Path("/proc/1/ns") / ns) for ns in ("mnt", "net")
    ):
        parser.error("--storage-oversub-ratio requires isolated mount and network namespaces")
    with tempfile.TemporaryDirectory(prefix="m07-automation-", dir=args.work_dir) as directory, ExitStack() as stack:
        root = Path(directory)
        root.chmod(0o755)
        if args.installed_guest:
            filesystem = subprocess.check_output(
                ["findmnt", "--noheadings", "--output", "FSTYPE", "--target", root], text=True).strip()
            if filesystem != "ext4":
                parser.error(f"--installed-guest needs --work-dir on ext4 (found {filesystem})")
            # Platform.start passes the original path to Worker as a read-only descriptor.
            print("Installed Guest image", args.system_image, args.system_image.stat().st_size, flush=True)
        else:
            image = root / "automation-system.ext4"
            copy_image(args.system_image, image)
            extra_space = "+768M" if args.scenario == "descriptions" else "+512M"
            subprocess.run(["truncate", "-s", extra_space, image], check=True)
            subprocess.run(["resize2fs", image], check=True)
            mountpoint = root / "image"
            mountpoint.mkdir()
            subprocess.run(["mount", "-o", "loop", image, mountpoint], check=True)
            try:
                subprocess.run(["cp", "-a", str(args.guest_overlay) + "/.", mountpoint], check=True)
                if args.codex:
                    subprocess.run(["install", "-m", "0755", args.codex, mountpoint / "usr/local/bin/codex"], check=True)
            finally:
                subprocess.run(["umount", mountpoint], check=True)
            args.system_image = image
            print("Fixture root image", digest(image), flush=True)
        if args.scenario in ("app-tools", "organization-shared-tools"):
            # The parent opens the network namespace; only loopback is used.
            subprocess.run(["ip", "link", "set", "lo", "up"], check=True)
            app_provider = AppProvider()
            if args.scenario == "organization-shared-tools":
                from selfhost_composio import offer_consent
                consent = offer_consent(stack, app_provider)
            app_provider.start(stack)
            os.environ["SANDBOX_COMPOSIO_WORKER"] = str(args.composio_worker)
            os.environ["SANDBOX_COMPOSIO_NODE"] = args.node
            os.environ["SANDBOX_COMPOSIO_API_BASE_URL"] = app_provider.base_url
        if args.scenario == "descriptions":
            os.environ["SANDBOX_AUTOMATION_DESCRIPTION_HARNESS"] = "codex"
        platform = M07Platform(args, root, stack, use_installation=True, state_tmpfs=not args.installed_guest,
                               desktop_profile="computer-use-v1" if args.scenario == "guest-browser" else None)
        if args.scenario == "app-tools":
            platform.app_provider = app_provider
        try:
            platform.start()
            platform.sync_storage_oversubscription()
            if args.scenario == "organization-shared-tools":
                from organization_composio_kvm import exercise as organization_composio
                organization_composio(platform, app_provider, consent)
            else:
                exercise(platform)
        except BaseException:
            for name in ("platform.log", "serve.log", "worker.log"):
                log = root / name
                if log.exists():
                    print(name, log.read_text(errors="replace")[-4500:], file=sys.stderr)
            raise


if __name__ == "__main__":
    main()

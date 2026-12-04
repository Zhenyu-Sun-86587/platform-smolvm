"""Candidate acceptance cases sharing the M05 isolated KVM launcher."""

from contextlib import contextmanager
from datetime import datetime, timezone
from http import HTTPStatus
import json
import os
from pathlib import Path
import subprocess
import sys
from urllib.parse import urlencode

from managed_system_vsock import wait_for


HERE = Path(__file__).resolve().parent
AGENT_FIXTURE = HERE / "m05_agent_fixture_acp.py"
GATES = "/tmp/m05-agent-fixture"


def sdk_command(machine, session, action, value):
    # Invoked in a separate process so the fixture controls when the provider can finish.
    from sandbox_platform import Client

    with Client(os.environ["SANDBOX_URL"], os.environ["SANDBOX_TOKEN"]) as client:
        if action == "run":
            result = client.agents.run(machine, {"input": "fixture hold " + value, "request_id": value},
                                       session_id=session, timeout=30,
                                       on_event=lambda event: print(json.dumps({"event": event}), flush=True))
            print(json.dumps({"result": result}), flush=True)
        elif action == "history":
            print(json.dumps({"items": list(client.agents.history(machine, session_id=session, since=value))}))
        else:
            raise ValueError(action)


class Candidate:
    def __init__(self, platform, machine, ref):
        self.platform = platform
        self.machine = machine
        self.ref = ref
        token = platform.change("tokens", "candidate-agent-token", {
            "label": "M05 Agent candidate",
            "scope": {"access": "manage", "machine_id": machine},
        }, status=200)["token"]
        self.env = {
            **os.environ, "SANDBOX_URL": platform.origin, "SANDBOX_TOKEN": token,
            "SANDBOXCTL_CONFIG_DIR": str(platform.root / "candidate-cli"),
            "PYTHONPATH": os.pathsep.join(filter(None, (str(HERE.parent.parent / "sdk/python"),
                                                       os.environ.get("PYTHONPATH")))),
        }
        self.cli_args = [platform.args.sandboxctl, "--json", "--wait-timeout", "35s", "agent"]

    def cli(self, *args):
        output = subprocess.check_output([*self.cli_args, *args], env=self.env, text=True, timeout=55)
        return json.loads(output)

    def sdk_args(self, name, session, action, value):
        if name == "python":
            command = [sys.executable, "-B", __file__]
        else:
            command = [self.platform.args.node, HERE / "m05_agent_candidate_sdk.mjs"]
        return [*command, self.machine, session, action, value]

    @contextmanager
    def process(self, label, command):
        out = self.platform.root / f"{label}.jsonl"
        with out.open("w") as stdout, out.with_suffix(".stderr").open("w") as stderr:
            proc = subprocess.Popen(command, env=self.env, stdout=stdout, stderr=stderr, text=True)
            try:
                yield proc, out
            finally:
                if proc.poll() is None:
                    proc.terminate()
                    try:
                        proc.wait(timeout=5)
                    except subprocess.TimeoutExpired:
                        proc.kill()
                        proc.wait()

    def lines(self, proc, out):
        raw = out.read_text()
        if proc.poll() not in (None, 0):
            raise RuntimeError(out.with_suffix(".stderr").read_text())
        return [json.loads(line) for line in raw.splitlines(keepends=True) if line.endswith("\n")]

    def release(self, label):
        self.platform.guest(self.ref, ["/usr/bin/touch", f"{GATES}/{label}.release"])

    def start(self, label):
        return self.cli("start", self.machine, "--harness", "antigravity", "--cwd", "/root",
                        "--guest-account", "--request-id", label)["session_id"]

    def send(self, session, label, mode="reply"):
        return self.cli("send", session, f"fixture {mode} {label}", "--request-id", label)

    def close(self, session):
        closed = self.cli("close", session, "--when-done")
        task = "tasks/" + closed["task_id"]
        terminal = {"succeeded", "failed", "cancelled", "interrupted"}
        wait_for(lambda: self.platform.app(task)["state"] in terminal, timeout=30)

    def receipt(self, session, label):
        return self.cli("request", session, label)

    def wait(self, session, label):
        return self.cli("wait", session, label)

    def active(self, session, label):
        return wait_for(lambda: self.receipt(session, label).get("target_turn_id"), timeout=20)

    def sdk_run(self, sdk, session):
        label = f"{sdk}-run"
        path = f"agents/{session}"
        with self.process(label, self.sdk_args(sdk, session, "run", label)) as (proc, out):
            progress = wait_for(lambda: next((row["event"] for row in self.lines(proc, out)
                                             if row.get("event", {}).get("type") == "message.delta"), None), timeout=20)
            assert proc.poll() is None and "progress " + label in progress["payload"]["delta"], progress
            assert self.platform.app(path)["active_turn_id"] == progress["turn_id"], progress
            assert not self.platform.app(path + "/turns/" + progress["turn_id"]).get("finish_reason"), progress
            self.release(label)
            assert proc.wait(timeout=25) == 0, out.with_suffix(".stderr").read_text()
            lines = self.lines(proc, out)
            result = lines[-1]["result"]
            events = [row["event"] for row in lines[:-1]]
            assert all(event["turn_id"] == result["turn"]["turn_id"] for event in events), lines
            assert events[-1]["type"] == "turn.finished", events
            assert result["reason"] == "done" and "answer " + label in result["reply"], result
            return progress["seq"], result["turn"]["turn_id"]


RELAY_EVENTS = """
from contextlib import closing
import http.client, json, socket, sys

session, after, until = sys.argv[1:]
class Relay(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_VSOCK, socket.SOCK_STREAM)
        self.sock.settimeout(12)
        self.sock.connect((socket.VMADDR_CID_HOST, 6001))

with closing(Relay("guest-relay")) as relay:
    relay.request("GET", "/v1/guest/identity")
    identity = relay.getresponse()
    assert identity.status == 200 and "agent.session" in json.load(identity)["actions"]
    relay.request("POST", "/v1/guest/credential",
                  json.dumps({"action": "agent.session", "session_id": session}),
                  {"Content-Type": "application/json"})
    credential = relay.getresponse()
    document = json.load(credential)
    if not until:
        print(json.dumps({"status": credential.status, "code": document["error"]["code"]}))
        sys.exit(0)
    assert credential.status == 200, credential.status
    relay.request("GET", f"/v1/agents/{session}/events?after_seq={after}",
                  headers={"Authorization": "Bearer " + document["token"], "Accept": "application/x-ndjson"})
    response = relay.getresponse()
    assert response.status == 200 and response.getheader("Content-Type") == "application/x-ndjson"
    for line in response:
        page = json.loads(line)
        assert not page.get("error") and not page.get("gap"), page
        for item in page["items"]:
            print(json.dumps(item), flush=True)
            if item["type"] == until:
                sys.exit(0)
    raise RuntimeError("Guest event stream ended before the expected event")
"""


def relay_events(platform, ref, session, after=0, until=""):
    raw = platform.guest(ref, ["/usr/bin/python3", "-c", RELAY_EVENTS, session, str(after), until])
    return [json.loads(line) for line in raw.splitlines()]


def exercise_candidate(platform, machine, ref):
    c = Candidate(platform, machine, ref)
    session = c.start("candidate-session")
    path = f"agents/{session}"
    c.send(session, "prior")
    prior = c.wait(session, "prior")
    since = datetime.now(timezone.utc).isoformat()
    denied = relay_events(platform, ref, session)
    assert denied == [{"status": HTTPStatus.FORBIDDEN, "code": "PERMISSION_DENIED"}], denied

    c.send(session, "watch", "hold")
    watch_turn = c.active(session, "watch")
    command = [*c.cli_args, "watch", session]
    with c.process("watch-first", command) as (proc, out):
        progress = wait_for(lambda: next((row for row in c.lines(proc, out)
                                          if row.get("type") == "message.delta" and row.get("turn_id") == watch_turn), None),
                            timeout=20)
        assert "progress watch" in progress["payload"]["delta"], progress
    cursor = progress["seq"]
    with c.process("watch-resumed", [*command, "--after-seq", str(cursor)]) as (proc, out):
        c.release("watch")
        def replayed():
            lines = c.lines(proc, out)
            if any(row.get("type") == "turn.finished" and row.get("turn_id") == watch_turn for row in lines):
                return lines
        replay = wait_for(replayed, timeout=20)
    seqs = [row["seq"] for row in replay]
    assert seqs == list(range(cursor + 1, seqs[-1] + 1)), replay
    assert any(row["type"] == "message.delta" and "answer watch" in row["payload"]["delta"] for row in replay), replay

    c.send(session, "current", "hold")
    current = c.active(session, "current")
    for label in ("queue-one", "queue-two"):
        assert c.send(session, label)["queue_state"] == "queued"
    c.cli("interrupt", session)
    assert c.wait(session, "current")["finish_reason"] == "interrupted"
    first, second = (c.wait(session, label) for label in ("queue-one", "queue-two"))
    next_ordinal = int(current.removeprefix("turn_")) + 1
    assert [first["turn_id"], second["turn_id"]] == [f"turn_{next_ordinal}", f"turn_{next_ordinal + 1}"]
    assert first["last_reply"].endswith("answer queue-one") and second["last_reply"].endswith("answer queue-two")

    c.send(session, "target", "hold")
    target = c.active(session, "target")
    wrong = subprocess.run([*c.cli_args, "interrupt", session, "--turn", prior["turn_id"]], env=c.env,
                           text=True, capture_output=True, timeout=30)
    assert wrong.returncode != 0 and "NOT_FOUND" in wrong.stderr, wrong.stderr
    assert platform.app(path)["active_turn_id"] == target
    c.cli("interrupt", session, "--turn", target)
    assert c.wait(session, "target")["finish_reason"] == "interrupted"

    c.send(session, "clear", "hold")
    c.active(session, "clear")
    for label in ("clear-one", "clear-two"):
        assert c.send(session, label)["queue_state"] == "queued"
    c.cli("interrupt", session, "--clear-queue")
    cleared = c.wait(session, "clear")
    assert cleared["finish_reason"] == "interrupted", cleared
    for label in ("clear-one", "clear-two"):
        receipt = c.receipt(session, label)
        assert receipt["queue_state"] == "cancelled" and not receipt.get("target_turn_id"), receipt
    original = platform.app(path + "/turns/" + prior["turn_id"])
    assert (original["finish_reason"], original["last_reply"]) == (prior["finish_reason"], prior["last_reply"])

    sdk_progress = {name: c.sdk_run(name, session) for name in ("python", "typescript")}
    c.close(session)
    other = c.start("candidate-other-session")
    c.send(other, "other")
    other_turn = c.wait(other, "other")["turn_id"]
    c.close(other)
    # Prove the wrong-session row is actually present before checking exclusion.
    all_runs = platform.app("agent-runs?" + urlencode({"machine_id": machine, "since": since}))["items"]
    assert any(row["session_id"] == other and row["turn_id"] == other_turn for row in all_runs), all_runs

    machine_path = f"machines/{machine}"
    platform.complete(platform.change(machine_path + "/hibernate", "candidate-hibernate", {},
                                      platform.wait_capability(machine_path, "state.hibernate")))
    hibernated = platform.app(machine_path)
    assert hibernated["power_state"] == "hibernated", hibernated
    rows = c.cli("runs", "--machine", machine, "--session", session, "--since", since)["items"]
    expected = {row["turn_id"] for row in rows}
    assert {watch_turn, current, target, cleared["turn_id"], first["turn_id"], second["turn_id"],
            *(turn for _, turn in sdk_progress.values())} <= expected, rows
    assert prior["turn_id"] not in expected and all(row["session_id"] == session for row in rows), rows
    for sdk in ("python", "typescript"):
        raw = subprocess.check_output(c.sdk_args(sdk, session, "history", since), env=c.env, text=True, timeout=20)
        assert json.loads(raw)["items"] == rows
    unchanged = platform.app(machine_path)
    binding = ("incarnation_id", "execution_epoch", "last_capture_id")
    assert unchanged["power_state"] == "hibernated" and all(
        unchanged["binding"].get(key) == hibernated["binding"].get(key) for key in binding
    ), unchanged
    return {"session": session, "resumed_after": cursor, "replayed": seqs, "relay_denial": 403,
            "history_rows": len(rows), "power_state": unchanged["power_state"], "sdk_progress": sdk_progress}


def exercise_candidate_relay(platform, source, remove_machine):
    """A successful delegated subscription requires a running source and its child."""
    def guest_cli(*args):
        return json.loads(platform.guest(source, ["/usr/local/bin/sandboxctl", "--json", "guest", *args]))

    child = guest_cli("create", "m05-candidate-relay")["machine_id"]

    def ready():
        view, ref = platform.context(child)
        if view.get("task_metadata_status") == "complete":
            platform.guest(ref, ["/bin/true"])
            return ref

    try:
        child_ref = wait_for(ready, retry=(OSError, RuntimeError))
        session = guest_cli("agent", "start", child, "--harness", "antigravity", "--cwd", "/root")["session_id"]
        sent = guest_cli("agent", "send", session, "fixture hold relay-watch")
        first = relay_events(platform, source, session, until="message.delta")
        assert "progress relay-watch" in first[-1]["payload"]["delta"], first
        platform.guest(child_ref, ["/usr/bin/touch", GATES + "/relay-watch.release"])
        cursor = first[-1]["seq"]
        resumed = relay_events(platform, source, session, cursor, "turn.finished")
        seqs = [row["seq"] for row in resumed]
        assert seqs == list(range(cursor + 1, seqs[-1] + 1)), resumed
        assert any(row["type"] == "message.delta" and "answer relay-watch" in row["payload"]["delta"]
                   for row in resumed), resumed
        result = guest_cli("agent", "wait", session, sent["request_id"])
        assert result["finish_reason"] == "done" and result["turn_id"] == resumed[-1]["turn_id"], result
        guest_cli("agent", "close", session, "--when-done")
        return {"child": child, "session": session, "resumed_after": cursor, "replayed": seqs}
    finally:
        remove_machine(platform, child)


if __name__ == "__main__":
    sdk_command(*sys.argv[1:])

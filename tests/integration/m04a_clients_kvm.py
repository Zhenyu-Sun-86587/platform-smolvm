#!/usr/bin/env python3
"""Run both SDKs and the management MCP against one isolated KVM installation."""

import argparse
import asyncio
import base64
from contextlib import ExitStack
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

from managed_system_vsock import Platform, wait_for
from sandbox_platform import AsyncClient, Client, Mutation, PlatformError


async def exercise_async_domain_reads(origin, token, machine):
    async with AsyncClient(origin, token) as client:
        usage = await client.machines.usage(machine)
        assert {"availability", "scope", "source", "platform"} <= usage.keys(), usage
        trust = await client.environment.get_host_bound_trust(machine)
        assert trust["status"] == "not_configured", trust
        config = await client.account.config()
        assert await client.regions.list() == {**config["placement"], "default_zone": config["default_zone"]}


def exercise_python(platform, token, spec):
    def intent(action):
        return Mutation(platform.epoch, "m04a-python-" + action)

    def options(view, action):
        return dict(revision=view["revision"], generation=view["binding_generation"], intent=intent(action))

    with Client(platform.origin, token) as client:
        def complete(accepted):
            return client.operations.wait_success(accepted["operation_id"], timeout=120)

        accepted = client.machines.create(spec, intent=intent("create"))
        machine = complete(accepted)["machine_id"]
        asyncio.run(exercise_async_domain_reads(platform.origin, token, machine))
        capabilities = client.credential_accounts.capabilities("git", "github")
        assert capabilities["browser_login"] == "configuration_required", capabilities
        assert capabilities["auth_types"] == ["personal_token"], capabilities
        selection = client.credential_accounts.get_selection("git", "github", machine_id=machine)
        assert selection["effective"] == {"source": "guest"}, selection
        assert client.machines.suggest_name().count("-") == 2
        ingress = client.ingress.get(machine)
        assert not ingress["bot_protection_available"], ingress
        try:
            client.ingress.set_bot_protection(machine, "on", revision=ingress["settings"]["revision"],
                                              intent=intent("bot-unconfigured"))
        except PlatformError as error:
            assert error.code == "CAPABILITY_NOT_VERIFIED", error
        else:
            raise AssertionError("unconfigured bot protection accepted an activation request")
        file = "/tmp/m04a-python-file"
        marker = b"m04a-python-bytes"
        view = client.machines.get(machine)
        upload = client.files.upload_bytes(machine, file, marker, revision=view["revision"], intent=intent("put"))
        assert upload["state"] == "uploaded"
        assert b"".join(client.files.download(machine, file, offset=5, limit=6)) == b"python"

        view = client.machines.get(machine)
        exec_id = client.execs.start(machine, {"argv": ["/bin/cat", file]}, revision=view["revision"],
                                     intent=intent("exec"))["exec_id"]
        client.execs.wait(exec_id, timeout=30)
        exec_ = client.execs.read_output(exec_id)
        assert exec_["exit_code"] == 0 and exec_["done"], exec_
        assert b"".join(base64.b64decode(chunk["data"]) for chunk in exec_["output"]) == marker, exec_

        def task_ready():
            state = client.machines.get(machine)
            return state if state.get("task_metadata_status") == "complete" else None

        started = client.tasks.start(machine, {"argv": ["/bin/cat", file]}, **options(wait_for(task_ready), "task"))
        task = complete(started)["result"]["task_id"]
        result = client.tasks.wait(task, timeout=30)
        assert result["state"] == "succeeded", result
        assert base64.b64decode(client.tasks.read_output(task)["data_base64"]) == marker
        stop = client.machines.action(machine, "stop", **options(client.machines.get(machine), "stop"))
        complete(stop)
        remove = client.machines.delete(machine, **options(client.machines.get(machine), "delete"))
        complete(remove)
        return dict(client="python", machine=machine, create=accepted["operation_id"], task=task,
                    taskOperation=started["operation_id"], exec=exec_id, upload=upload["upload_id"],
                    stop=stop["operation_id"], delete=remove["operation_id"])


class MCP:
    def __init__(self, process):
        self.process = process
        self.id = 0
        self.request("initialize", {"protocolVersion": "2025-06-18", "capabilities": {},
                                    "clientInfo": {"name": "m04a-kvm", "version": "1"}})
        self.send({"jsonrpc": "2.0", "method": "notifications/initialized"})

    def send(self, message):
        self.process.stdin.write(json.dumps(message) + "\n")
        self.process.stdin.flush()

    def request(self, method, parameters=None):
        self.id += 1
        self.send({"jsonrpc": "2.0", "id": self.id, "method": method, "params": parameters or {}})
        for line in self.process.stdout:
            reply = json.loads(line)
            if reply.get("id") == self.id:
                assert "error" not in reply, reply
                return reply["result"]
        raise RuntimeError(f"MCP ended before responding to {method}")

    def call(self, name, **arguments):
        result = self.request("tools/call", {"name": name, "arguments": arguments})
        assert not result.get("isError"), (name, result)
        if "structuredContent" in result:
            return result["structuredContent"]
        return json.loads(result["content"][0]["text"])


def exercise_mcp(process, spec):
    mcp = MCP(process)
    tools = {tool["name"] for tool in mcp.request("tools/list")["tools"]}
    assert {"get_control", "list_machines", "get_machine", "get_operation", "create_machine",
            "fork_batch", "change_power", "start_task", "exec_guest", "wait_operation", "get_task",
            "read_task_output", "read_exec_output", "list_files", "read_file", "write_file", "delete_machine"} <= tools
    assert {"get_system_usage", "inspect_machine_configuration", "inspect_files_v2"} <= tools
    usage = mcp.call("get_system_usage")
    assert {"availability", "scope", "source", "platform"} <= usage.keys(), usage
    control = mcp.call("get_control")["control_epoch"]

    def intent(key):
        return dict(control_epoch=control, idempotency_key="m04a-mcp-" + key)

    def options(machine, action):
        current = mcp.call("get_machine", machine_id=machine)
        return dict(machine_id=machine, revision=current["revision"], binding_generation=current["binding_generation"],
                    **intent(action))

    def complete(accepted):
        return mcp.call("wait_operation", operation_id=accepted["operation_id"], timeout_ms=120000, success=True)

    accepted = mcp.call("create_machine", spec=spec, **intent("create"))
    machine = complete(accepted)["machine_id"]
    view = mcp.call("get_machine", machine_id=machine)
    ingress = mcp.call("inspect_machine_configuration", machine_id=machine, resource="ingress")
    assert ingress["settings"]["bot_protection"] == "off" and not ingress["bot_protection_available"], ingress
    file = "/tmp/m04a-mcp-file"
    marker = b"m04a-mcp-bytes"
    upload = mcp.call("write_file", machine_id=machine, path=file, data_base64=base64.b64encode(marker).decode(),
                      revision=view["revision"], **intent("file"))
    assert upload["state"] == "uploaded", upload
    fs = mcp.call("inspect_files_v2", machine_id=machine, method="stat", path=file)
    assert fs["size"] == len(marker), fs
    listed = mcp.call("list_files", machine_id=machine, path="/tmp")
    assert any(entry["name"] == "m04a-mcp-file" for entry in listed["items"]), listed
    read = mcp.call("read_file", machine_id=machine, path=file, offset=5, length=3)
    assert read["offset"] == 5 and read["next_offset"] == 8 and base64.b64decode(read["data_base64"]) == b"mcp", read

    exec_ = mcp.call("exec_guest", machine_id=machine, argv=["/bin/cat", file], **intent("exec"))
    exec_id = exec_["exec_id"]

    def exec_done():
        state = mcp.call("read_exec_output", exec_id=exec_id)
        return state if state["done"] else None

    exec_ = wait_for(exec_done, timeout=30)
    assert exec_["exit_code"] == 0, exec_
    assert b"".join(base64.b64decode(chunk["data"]) for chunk in exec_["output"]) == marker, exec_
    wait_for(lambda: mcp.call("get_machine", machine_id=machine).get("task_metadata_status") == "complete")
    started = mcp.call("start_task", spec={"argv": ["/bin/cat", file]}, **options(machine, "task"))
    task = complete(started)["result"]["task_id"]

    def task_done():
        state = mcp.call("get_task", task_id=task)
        return state if state["state"] in {"succeeded", "failed", "cancelled", "interrupted"} else None

    assert wait_for(task_done, timeout=30)["state"] == "succeeded"
    output = mcp.call("read_task_output", task_id=task)
    assert base64.b64decode(output["data_base64"]) == marker, output

    long_exec = mcp.call("exec_guest", machine_id=machine, argv=["/bin/sleep", "90"], **intent("long-exec"))
    long_exec_id = long_exec["exec_id"]
    mcp.call("terminate_exec", exec_id=long_exec_id)
    wait_for(lambda: mcp.call("get_exec", exec_id=long_exec_id)["done"], timeout=30)

    long_task = mcp.call("start_task", spec={"argv": ["/bin/sleep", "90"]}, **options(machine, "long-task"))
    long_task_id = complete(long_task)["result"]["task_id"]
    wait_for(lambda: mcp.call("get_task", task_id=long_task_id)["state"] == "running", timeout=30)
    view = mcp.call("get_machine", machine_id=machine)
    cancel = mcp.call("cancel_task", task_id=long_task_id, revision=view["revision"], grace_seconds=0,
                      **intent("cancel-task"))
    complete(cancel)
    wait_for(lambda: mcp.call("get_task", task_id=long_task_id)["state"] == "cancelled", timeout=30)

    stop = mcp.call("change_power", action="stop", **options(machine, "stop"))
    complete(stop)
    remove = mcp.call("delete_machine", **options(machine, "delete"))
    complete(remove)
    return dict(client="mcp-stdio", machine=machine, create=accepted["operation_id"], task=task,
                taskOperation=started["operation_id"], exec=exec_id, upload=upload["upload_id"],
                cancelledTask=long_task_id, cancelTaskOperation=cancel["operation_id"], terminatedExec=long_exec_id,
                stop=stop["operation_id"], delete=remove["operation_id"], tools=sorted(tools))


def exercise(platform, args):
    issuance = platform.change("tokens", "m04a-issue", {"label": "M04a integration fixture",
                                                        "scope": {"access": "manage"}}, status=200)
    spec = {"template_id": "t_system", "boot_mode": "system", "runtime_instance_id": platform.serve_id,
            "start": True, "resources": {"cpu_count": 1, "memory_mib": 768}}
    records = [exercise_python(platform, issuance["token"], dict(spec, name="M04a Python"))]
    print(json.dumps(records[-1]), flush=True)

    env = {**os.environ, "SANDBOX_URL": platform.origin, "SANDBOX_TOKEN": issuance["token"],
           "M04A_EPOCH": platform.epoch, "SANDBOXCTL_CONFIG_DIR": str(platform.root / "mcp-profile")}
    report = subprocess.check_output([args.node, str(Path(__file__).with_name("m04a_clients.mjs")),
                                      "live", json.dumps(dict(spec, name="M04a TypeScript"))],
                                     env=env, text=True, timeout=240)
    records.append(json.loads(report))
    print(json.dumps(records[-1]), flush=True)

    with (platform.root / "mcp.log").open("w") as log:
        process = subprocess.Popen([args.sandboxctl, "mcp"], env=env, text=True, stdin=subprocess.PIPE,
                                   stdout=subprocess.PIPE, stderr=log)
        try:
            records.append(exercise_mcp(process, dict(spec, name="M04a MCP")))
        finally:
            process.stdin.close()
            try:
                process.wait(5)
            except subprocess.TimeoutExpired:
                process.terminate()
                process.wait(5)
            process.stdout.close()
    print(json.dumps(records[-1]), flush=True)
    assert not platform.app("machines")["items"], "the fixture still has live machine records"
    assert all(platform.app("operations/" + row["delete"])["state"] == "succeeded" for row in records)
    print(f"All three clients completed cleanup on {platform.bundle_id}, control epoch {platform.epoch}.", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("bundle", "system-image", "platformd", "sandboxctl"):
        parser.add_argument("--" + name, required=True, type=lambda path: Path(path).resolve(strict=True))
    parser.add_argument("--node", default="node")
    parser.add_argument("--work-dir", type=Path, default=Path("/var/tmp"))
    parser.add_argument("--mounted-fixture", action="store_true",
                        help="Bind the Bundle read-only and keep platform state on a fixture-local tmpfs.")
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if os.geteuid() != 0 or not Path("/dev/kvm").exists():
        parser.error("requires KVM and privileges to create isolated mount and network namespaces")
    if not args.isolated:
        subprocess.run(["unshare", "--mount", "--propagation", "private", "--net", "--", sys.executable,
                        "-B", __file__, *sys.argv[1:], "--isolated"], check=True)
        return
    with tempfile.TemporaryDirectory(prefix="m04a-kvm-", dir=args.work_dir) as directory, ExitStack() as cleanup:
        root = Path(directory)
        root.chmod(0o755)
        platform = Platform(args, root, cleanup, state_tmpfs=args.mounted_fixture,
                            use_installation=args.mounted_fixture)
        try:
            platform.start()
            exercise(platform, args)
        except BaseException:
            for name in ("platform.log", "serve.log", "worker.log", "mcp.log"):
                log = root / name
                if log.exists():
                    print(name, log.read_text(errors="replace")[-3000:], file=sys.stderr)
            raise


if __name__ == "__main__":
    main()

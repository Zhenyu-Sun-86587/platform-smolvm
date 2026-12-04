"""Run two overlapping Agent turns using the regular async Python Guest SDK."""

import asyncio
import json
import sys

from sandbox_platform import PlatformError
from sandbox_platform.guest import AsyncGuestClient


async def exercise():
    async with AsyncGuestClient() as client:
        source = (await client.identity())["machine_id"]
        try:
            await anext(client.agents.list(source))
        except PlatformError as error:
            assert error.status == 403, error
        else:
            raise AssertionError("the source is not an Agent delegation target")
        created = await client.create("m05-parallel-python")
        child = (await client.wait_operation_success(created["operation_id"], 30))["machine_id"]
        sessions = []
        tasks = []
        try:
            ready_machine = await client.get(f"machines/{child}/wait", until="capability", capability="persistent_task")
            assert ready_machine["task_metadata_status"] == "complete", ready_machine
            print(json.dumps({"child": child, "task_ready": ready_machine["binding"]["execution_epoch"]}), file=sys.stderr, flush=True)
            agent = client.agents
            labels = ("py-alpha", "py-beta")
            for label in labels:
                sessions.append(await agent.start(child, {
                    "harness": "antigravity", "cwd": "/root", "request_id": f"start-{label}",
                }, timeout=25))
            progress = {}
            ready = asyncio.Event()

            def watch(label):
                def on_event(event):
                    if event["type"] == "message.delta" and f"progress {label}" in event.get("payload", {}).get("delta", ""):
                        progress[label] = event["seq"]
                        if len(progress) == len(labels):
                            ready.set()
                return on_event

            for label, session in zip(labels, sessions, strict=True):
                tasks.append(asyncio.create_task(agent.run(child, {
                    "input": f"fixture hold {label}", "request_id": f"msg-{label}",
                }, session_id=session["session_id"], timeout=25, on_event=watch(label))))
            await asyncio.wait_for(ready.wait(), 20)
            assert not any(task.done() for task in tasks), "both provider turns must be active at once"
            released = await client.exec(child, ["/usr/bin/touch", *[
                f"/tmp/m05-agent-fixture/{label}.release" for label in labels
            ]])
            assert released["exit_code"] == 0, released
            results = await asyncio.gather(*tasks)
            turns = []
            for label, session, run in zip(labels, sessions, results, strict=True):
                assert run["reason"] == "done" and run["reply"] == f"progress {label}\nanswer {label}", run
                turns.append({"session": session["session_id"], "operation": session["operation_id"],
                              "request": run["request_id"], "turn": run["turn"]["turn_id"], "progress_seq": progress[label]})
        finally:
            for task in tasks:
                if not task.done():
                    task.cancel()
            await asyncio.gather(*tasks, return_exceptions=True)
            for session in sessions:
                await client.agents.close(session["session_id"])
            await client.get(f"machines/{child}/wait", until="capability", capability="lifecycle.stop")
            stopped = await client.stop_machine(child)
            await client.wait_operation_success(stopped["operation_id"], 30)
            deleted = await client.delete_machine(child)
            await client.wait_operation_success(deleted["operation_id"], 30)
        print(json.dumps({"source": source, "child": child, "created": created["operation_id"],
                          "binding_generation": ready_machine["binding_generation"],
                          "execution_epoch": ready_machine["binding"]["execution_epoch"],
                          "denied": 403, "deleted": deleted["operation_id"], "turns": turns}))


if __name__ == "__main__":
    asyncio.run(exercise())

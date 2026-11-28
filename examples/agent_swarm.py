"""Bounded Agent workflow. Run with a prepared native Fork source and configured harness."""

import argparse
import asyncio
import json
import os
from pathlib import Path
from uuid import uuid4

from sandbox_platform import AsyncClient, OperationError, UnknownOutcomeError


TASKS = (
    "Review the workspace README for missing setup steps.",
    "Review the workspace's validation commands and identify a fast smoke test.",
    "Review the workspace layout and describe where a small feature should be implemented.",
)
TASK_PROGRAM = 'printf "%s\\n" "$1" > "$2"'


def log(**item):
    print(json.dumps(item, ensure_ascii=False), flush=True)


async def recover_fork(client, source, names, error):
    if error.operation_id:
        return await client.operations.get(error.operation_id)
    async for operation in client.operations.list():
        children = operation.get("children", [])
        if operation["kind"] != "fork_batch" or operation.get("machine_id") != source or len(children) != len(names):
            continue
        ordered = sorted(children, key=lambda child: child["ordinal"])
        machines = await asyncio.gather(*(client.machines.get(child["machine_id"]) for child in ordered))
        if [machine["name"] for machine in machines] == names:
            return operation
    raise error


async def accepted_operation(client, action):
    try:
        return await action()
    except UnknownOutcomeError as error:
        if not error.operation_id:
            raise
        return await client.operations.get(error.operation_id)


async def worker(client, child, assignment, config, run_id, output, slots):
    machine_id = child["machine_id"]
    guest_file = f"/workspace/{run_id}.txt"
    async with slots:
        start = await accepted_operation(client, lambda: client.tasks.start(machine_id, {
            "argv": ["/bin/sh", "-c", TASK_PROGRAM, "agent-swarm", assignment, guest_file],
            "cwd": "/workspace",
        }))
        log(machine_id=machine_id, task_operation_id=start["operation_id"])
        task = await client.operations.wait_success(start["operation_id"])
        task_id = task["result"]["task_id"]
        await client.tasks.wait_success(task_id)
        data = b"".join([chunk async for chunk in client.files.download(machine_id, guest_file, limit=16384)])
        file = output / f"{child['ordinal']}.txt"
        file.write_bytes(data)
        log(machine_id=machine_id, task_id=task_id, output_file=str(file))
        session = await client.agents.run(machine_id, {
            "request_id": f"{run_id}-work-{child['ordinal']}",
            "input": assignment + " Read the relevant files and give a concise report. Do not modify the repository.",
        }, start={**config, "request_id": f"{run_id}-start-{child['ordinal']}"})
        log(machine_id=machine_id, operation_id=session.get("operation_id"), session_id=session["session_id"],
            request_id=session["request_id"], finish_reason=session["turn"]["finish_reason"])
        if session["turn"]["finish_reason"] != "done":
            raise RuntimeError(f"Agent Session {session['session_id']} did not complete")
        report = output / f"{child['ordinal']}-agent.txt"
        report.write_text(session["reply"], encoding="utf-8")
        return session["reply"]


async def run(args):
    run_id = "swarm-" + uuid4().hex
    names = [f"{run_id}-{ordinal}" for ordinal in range(len(TASKS))]
    output = Path(args.output) / run_id
    output.mkdir(parents=True)
    config = {"harness": args.harness}
    if args.model:
        config["model"] = args.model
    if args.guest_account:
        config["guest_account"] = True
    async with AsyncClient(os.environ["SANDBOX_URL"], os.environ["SANDBOX_TOKEN"]) as client:
        try:
            fork = await client.machines.fork_batch(args.source, [{"name": name} for name in names])
        except UnknownOutcomeError as error:
            fork = await recover_fork(client, args.source, names, error)
        operation_id = fork["operation_id"]
        log(source_machine_id=args.source, fork_operation_id=operation_id, output_dir=str(output))
        try:
            fork = await client.operations.wait_success(operation_id)
        except OperationError as error:
            if error.operation.get("effect") != "partial":
                raise
            fork = error.operation
        children = [child for child in fork.get("children", []) if child["state"] == "ready"]
        if not children:
            raise RuntimeError(f"Fork {operation_id} has no ready children")
        log(fork_operation_id=operation_id, children=children)
        slots = asyncio.Semaphore(args.parallel)
        results = await asyncio.gather(*(
            worker(client, child, TASKS[child["ordinal"]], config, run_id, output, slots)
            for child in children
        ), return_exceptions=True)
        reports = [result for result in results if isinstance(result, str)]
        failures = [str(result) for result in results if isinstance(result, BaseException)]
        if len(children) != len(TASKS):
            failures.append("Some Fork targets did not become ready")
        if reports:
            lead = await client.agents.run(args.source, {
                "request_id": f"{run_id}-lead-work",
                "input": "Summarize these independent workspace reports and list the top follow-ups.\n\n" + "\n\n".join(reports),
            }, start={**config, "request_id": f"{run_id}-lead-start"})
            log(machine_id=args.source, operation_id=lead.get("operation_id"), session_id=lead["session_id"],
                finish_reason=lead["turn"]["finish_reason"])
            if lead["turn"]["finish_reason"] != "done":
                failures.append("Lead Agent Session did not finish")
            else:
                (output / "lead.txt").write_text(lead["reply"], encoding="utf-8")
        if failures:
            log(retained_machine_ids=[child["machine_id"] for child in children], errors=failures)
            raise RuntimeError(f"Swarm had {len(failures)} failures. See {output}.")
        if args.keep_workers:
            log(retained_machine_ids=[child["machine_id"] for child in children])
        else:
            for child in children:
                machine_id = child["machine_id"]
                stopped = await accepted_operation(client, lambda: client.machines.action(machine_id, "stop"))
                log(machine_id=machine_id, stop_operation_id=stopped["operation_id"])
                await client.operations.wait_success(stopped["operation_id"])
                deleted = await accepted_operation(client, lambda: client.machines.delete(machine_id))
                log(machine_id=machine_id, delete_operation_id=deleted["operation_id"])
                await client.operations.wait_success(deleted["operation_id"])


def main():
    args = argparse.ArgumentParser(description=__doc__)
    args.add_argument("source", help="Existing prepared native-Fork source machine ID")
    args.add_argument("--parallel", type=int, choices=range(1, 4), default=2)
    args.add_argument("--harness", default="codex")
    args.add_argument("--model")
    args.add_argument("--guest-account", action="store_true")
    args.add_argument("--keep-workers", action="store_true")
    args.add_argument("--output", default="swarm-results")
    asyncio.run(run(args.parse_args()))


if __name__ == "__main__":
    main()

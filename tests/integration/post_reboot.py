"""Exercise cold restart, deletion and private warm pool recovery across a Worker boot change."""

import os
import select
import signal
import sqlite3
import subprocess
import uuid

from managed_system_vsock import attach_for_retirement, wait_for, worker


def rows(path, sql, *args):
    with sqlite3.connect(path.as_uri() + "?mode=ro", uri=True) as db:
        return db.execute(sql, args).fetchall()


def run(p, intent):
    catalog = p.root / "catalog/catalog.sqlite"
    registry = p.root / "platform/platform.db"
    intent.update(resources=dict(cpu_count=1, memory_mib=512), lifecycle_policy=dict(keep_running=True))
    restart = p.change("machines", "restart-vm", dict(intent, name="restart after reboot", start=False))
    p.complete(restart)
    restart_path = "machines/" + restart["machine_id"]
    volume = p.complete(p.change("volumes", "data", dict(name="Reboot data",
        runtime_instance_id=p.serve_id, capacity_bytes=8 << 20)))["result"]["volume"]
    attach_for_retirement(p, restart_path, volume, "reboot")
    _, first = p.context(restart["machine_id"])
    marker = os.urandom(16).hex()
    wait_for(lambda: p.guest(first, ["cat", "/proc/1/comm"]) == b"systemd\n", retry=(RuntimeError, OSError))
    p.guest(first, ["/bin/sh", "-ec",
        'printf %s "$1" >/root/reboot-marker; printf %s "$1" | dd of=/dev/vdb conv=fsync status=none; sync',
        "write", marker])
    heads_sql = "SELECT volume_id,head_resource_id FROM writer_reservations WHERE incarnation_id=? ORDER BY volume_id"
    original_heads = rows(catalog, heads_sql, first["incarnation_id"])
    assert len(original_heads) == 2
    delete = p.change("machines", "delete-vm", dict(intent, name="delete after reboot", start=False))
    p.complete(delete)
    delete_path = "machines/" + delete["machine_id"]
    owned = p.complete(p.change("volumes", "owned-data", dict(name="Machine-owned reboot data",
        runtime_instance_id=p.serve_id, capacity_bytes=8 << 20, lifecycle="machine")))["result"]["volume"]
    attach_for_retirement(p, delete_path, owned, "machine-owned")
    _, removed = p.context(delete["machine_id"])
    deleted_heads = rows(catalog, heads_sql, removed["incarnation_id"])
    assert len(deleted_heads) == 2
    pool = p.app("warm-pool")
    p.app("warm-pool/config", "PUT", dict(profiles=[dict(template_id="t_system", runtime_instance_id=p.serve_id,
        cpu_count=1, memory_mib=512, target_ready=1)]), {"If-Control-Epoch": p.epoch,
        "If-Match": f'"{pool["revision"]}"', "Idempotency-Key": "warm-one"})
    slots = wait_for(lambda: rows(registry, "SELECT name,ready_incarnation FROM warm_pool_slots WHERE ready_incarnation<>''"), timeout=180)
    (golden, child), = slots
    golden_id = p.native(f"/machines/{golden}/binding")["instance_id"]
    child_id, = rows(catalog, "SELECT instance_id FROM executions WHERE incarnation_id=?", child)[0]
    old_boot = worker(p.worker, "Health")["host_boot_id"]
    print("Ready before reboot", old_boot, first, removed, golden, child, flush=True)

    # Simulate power loss only within the fixture's private mount namespace.
    # Stop all three services first so none can turn the cut into a manual Stop.
    broker_args, serve_args = p.broker.args, p.serve_process.args
    for process in (p.platform, p.serve_process, p.broker):
        process.kill()
        process.wait()
    vmm = [os.pidfd_open(pid) for pid, in rows(catalog, "SELECT pid FROM executions WHERE phase='registered'")]
    try:
        assert len(vmm) == 4
        p.kill_vms()
        for fd in vmm:
            assert select.select([fd], [], [], 15)[0]
    finally:
        for fd in vmm:
            os.close(fd)
    new_boot = str(uuid.uuid4())
    boot_file = p.root / "boot-id"
    boot_file.write_text(new_boot + "\n")
    subprocess.run(["mount", "--bind", boot_file, "/proc/sys/kernel/random/boot_id"], check=True)
    p.stack.callback(subprocess.run, ["umount", "/proc/sys/kernel/random/boot_id"], check=True)
    p.broker = p.spawn(broker_args, "worker.log")

    def recovered():
        h = worker(p.worker, "Health")
        return h["state"] == "ready" and h["host_boot_id"] == new_boot

    wait_for(recovered)
    assert rows(catalog, "SELECT count(*) FROM executions WHERE host_boot_id=? AND phase='exited'", old_boot) == [(4,)]
    assert rows(catalog, "SELECT count(*) FROM native_stop_commits") == [(0,)]
    p.serve_process = p.spawn(serve_args, "serve.log")
    wait_for(lambda: p.native("/capabilities"), retry=(RuntimeError, OSError))
    p.platform = p.spawn(p.platform_command, "platform.log")

    def stopped(path):
        view = p.app(path)
        return view["power_state"] == "stopped" and view

    for path, ref in ((restart_path, first), (delete_path, removed)):
        view = wait_for(lambda: stopped(path), retry=(OSError, RuntimeError))
        assert view["binding"]["execution_epoch"] == ref["execution_epoch"] and not view["binding"].get("incarnation_id"), view
        assert rows(registry, "SELECT json_extract(state_reason_json,'$') FROM runtime_bindings WHERE machine_id=?",
                    path.split("/")[1]) == [("host_boot_changed",)]
    p.complete(p.change(restart_path + "/start", "restart", {}, p.app(restart_path)))
    _, resumed = p.context(restart["machine_id"])
    assert resumed["execution_epoch"] == first["execution_epoch"] + 1
    assert rows(catalog, heads_sql, resumed["incarnation_id"]) == original_heads
    wait_for(lambda: p.guest(resumed, ["cat", "/root/reboot-marker"]) == marker.encode(), retry=(OSError, RuntimeError))
    assert p.guest(resumed, ["dd", "if=/dev/vdb", "bs=1", f"count={len(marker)}", "status=none"]) == marker.encode()
    p.complete(p.change(delete_path, "delete", {}, p.app(delete_path), method="DELETE"))
    assert rows(catalog, "SELECT state FROM product_volumes WHERE volume_id=?", owned["volume_id"]) == [("deleted",)]
    for volume_id, head in deleted_heads:
        assert not rows(catalog, "SELECT 1 FROM volume_heads WHERE volume_id=?", volume_id)
        wait_for(lambda: rows(catalog, "SELECT state FROM resources WHERE resource_id=?", head) == [("deleted",)])
    wait_for(lambda: rows(registry, "SELECT claimed_operation FROM warm_pool_slots WHERE name=?", golden) == [("@retired",)])
    for instance in (removed["instance_id"], golden_id, child_id):
        assert rows(catalog, "SELECT phase FROM operations WHERE instance_id=? AND kind='retire_instance'", instance) == [("COMPLETED",)]
    # A same-boot VMM crash has to pass the live process and writer fences too.
    (pid, start), = rows(catalog, "SELECT pid,pid_start_time FROM executions WHERE incarnation_id=?", resumed["incarnation_id"])
    fd = os.pidfd_open(pid)
    try:
        with open(f"/proc/{pid}/stat") as stat:
            assert int(stat.read().rsplit(")", 1)[1].split()[19]) == start
        signal.pidfd_send_signal(fd, signal.SIGKILL)
        assert select.select([fd], [], [], 15)[0]
    finally:
        os.close(fd)
    crashed = wait_for(lambda: stopped(restart_path), retry=(OSError, RuntimeError))
    assert rows(registry, "SELECT json_extract(state_reason_json,'$') FROM runtime_bindings WHERE machine_id=?",
                restart["machine_id"]) == [("native_execution_ended",)]
    p.complete(p.change(restart_path, "delete-crashed", {}, crashed, method="DELETE"))
    assert rows(catalog, "SELECT state FROM product_volumes WHERE volume_id=?", volume["volume_id"]) == [("available",)]
    assert rows(catalog, "SELECT state FROM product_volume_attachments WHERE volume_id=?", volume["volume_id"]) == [("detached",)]
    assert "E_STATE_CONFLICT" not in (p.root / "platform.log").read_text()
    print("Recovered on", new_boot, "with both disk markers intact at epoch", resumed["execution_epoch"],
          "and completed retirement receipts for the deleted machine, golden and child", flush=True)

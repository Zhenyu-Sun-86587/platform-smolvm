"""Exercise mounts of existing data disks with the isolated M02 CLI fixture."""

from concurrent.futures import ThreadPoolExecutor
import json
import secrets
import subprocess

from boxd_plan_cli_live import cli_error, require
from volume_product_kvm import Product


def exercise_create_volumes(fixture, platform, cleanup):
    product = Product(platform)
    volume = product.volume(fixture.prefix + "-data", size=64 << 20)
    vid = volume["volume_id"]

    def delete_volume():
        current = product.read_volume(vid)
        require(not current["attachments"], "the owned fixture volume still has an attachment")
        product.applied(f"volumes/{vid}", revision=current["revision"], method="DELETE")

    cleanup.callback(delete_volume)
    cleanup.callback(fixture.cleanup)
    placement = product.read_volume(vid)
    flags = ("--template", fixture.args.template, "--boot-mode", "system", "--size", fixture.args.size, "--no-connect")
    name = fixture.machine_name("volume-source")
    made = fixture.cli("--json", "new", name, *flags, "--start=false")
    original = "machines/" + fixture.record_machine(name, made.stdout)
    link = product.attach(original, volume, "data")
    ref = product.start(original)
    device = product.disks(ref)[vid][0]
    marker = secrets.token_hex(24)
    platform.guest(ref, ["/bin/sh", "-ec", '''
        /usr/sbin/mkfs.ext4 -qF "$1"
        mkdir -p /mnt/fixture
        mount "$1" /mnt/fixture
        chmod 0777 /mnt/fixture
        printf %s "$2" > /mnt/fixture/marker
        sync
        umount /mnt/fixture
    ''', "seed", device, marker])
    product.stop(original, ref)
    product.applied("volume-attachments/" + link["attachment_id"],
                    {"expected_volume_revision": product.read_volume(vid)["revision"]}, machine=original, method="DELETE")
    product.applied(original, machine=original, method="DELETE")

    targets = [fixture.machine_name(suffix) for suffix in ("read-a", "read-b")]
    mount = "/data/fixture"

    def create_reader(name):
        return subprocess.run([fixture.args.sandboxctl, "--json", "--no-wait", "new", name, *flags,
                               "--volume", f"{vid}:{mount}:ro"], env=fixture.env, capture_output=True, timeout=75)

    with ThreadPoolExecutor(max_workers=2) as pool:
        results = list(pool.map(create_reader, targets))
    require(sorted(result.returncode for result in results) == [0, 1], "exactly one concurrent creation must reserve the disk")
    for name, result in zip(targets, results, strict=True):
        if result.returncode == 1:
            denied = cli_error(result.stderr)
            require(denied.get("status") == 409 and denied.get("error", {}).get("code") in ("OPERATION_IN_PROGRESS", "CONFLICT"),
                    "the other creation did not receive a volume conflict")
            require(fixture.find(name) is None, "the rejected request left a machine registered")
        else:
            accepted = json.loads(result.stdout)
            finished = fixture.api.get(f"operations/{accepted['operation_id']}/wait?until=terminal")
            reader = fixture.record_machine(name, json.dumps(finished))
    fixture.ready(reader)
    require(fixture.exec(reader, "/bin/cat", mount + "/marker").stdout == marker.encode(),
            "the first command could not read the pre-existing file from the mounted disk")
    fixture.exec(reader, "/usr/bin/touch", mount + "/should-not-write", expected=1)
    readonly = product.read_volume(vid)
    lease, = readonly["attachments"]
    require(lease["mode"] == "ro" and not readonly["snapshots"], "selected mode did not reserve the original volume")
    reader_ref = product.execution("machines/" + reader)
    view = fixture.api.get("machines/" + reader)
    require(view["worker_id"] == placement["worker_id"] and view["binding"]["runtime_instance_id"] == placement["runtime_instance_id"] and
            view["binding"]["runtime_bundle_id"] == placement["runtime_bundle_id"],
            "creation did not select the volume's Worker and runtime")
    ro_disk = product.disks(reader_ref)[vid][0]
    require(platform.guest(reader_ref, ["/usr/sbin/blockdev", "--getro", ro_disk]) == b"1\n", "the VM device is writable")
    product.stop("machines/" + reader, reader_ref)
    product.applied("volume-attachments/" + lease["attachment_id"], {"expected_volume_revision": readonly["revision"]},
                    machine="machines/" + reader, method="DELETE")

    name = fixture.machine_name("write-after-read")
    result = fixture.cli("--json", "new", name, *flags, "--volume", f"{vid}:/data")
    writer = fixture.record_machine(name, result.stdout)
    fixture.ready(writer)
    require(fixture.exec(writer, "/bin/cat", "/data/marker").stdout == marker.encode(), "read-write reattachment lost data")
    fixture.exec(writer, "/usr/bin/touch", "/data/now-writable")
    print("CLI create: one exclusive winner, correct Worker, first-command mount, read-only rejection and writable reattachment passed.",
          flush=True)

#!/usr/bin/env python3
"""Verify the public Python SDK against an isolated platform and a fixed System snapshot."""

from base64 import b64decode
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
from hashlib import sha256
import os
import ssl
from time import monotonic, sleep
from urllib.parse import urlsplit
from uuid import uuid4

import httpx

from sandbox_platform import Client, PlatformError


FILE = "/tmp/sdk-workflow-bytes"
PAYLOAD = b"\x00sdk\xff\n"
PORT = 18081
ROOT = "/tmp/sdk-workflow-web"


def complete(client, operation):
    return client.operations.wait_success(operation["operation_id"], timeout=120)


def command(client, machine, argv, **options):
    started = client.execs.start(machine, {"argv": argv}, **options)
    exec_id = started["exec_id"]
    result = client.execs.wait_success(exec_id, timeout=30)
    page = client.execs.read_output(exec_id)
    assert result["exit_code"] == 0 and page["done"] and not page.get("gap"), page
    stdout = b"".join(b64decode(frame["data"]) for frame in page["output"] if frame["stream"] == "stdout")
    return exec_id, stdout


def first_command(client, machine):
    intent = client.intent()
    ready = client.machines.wait_exec_ready(machine, timeout=120)
    _, stdout = command(client, machine, ["/usr/bin/printf", "exec-ready"], intent=intent, revision=ready["revision"])
    assert stdout == b"exec-ready", stdout
    epoch = ready["binding"]["execution_epoch"]
    assert epoch > 0
    return epoch


def read_service(token, verify, url, host, marker):
    address = urlsplit(url)
    assert (address.scheme, address.netloc) == ("https", host) and address.path in ("", "/"), url
    assert not (address.query or address.fragment), url
    deadline = monotonic() + 30
    override = os.environ.get("SDK_TEST_INGRESS_ORIGIN")
    if override:
        endpoint = urlsplit(override)
        assert endpoint.scheme in ("http", "https") and endpoint.hostname in ("127.0.0.1", "::1"), override
    headers = {"Authorization": f"Bearer {token}", **({"Host": host} if override else {})}
    with httpx.Client(verify=verify, timeout=5, headers=headers) as http:
        while True:
            response = http.get(override or url)
            if response.status_code not in (502, 503, 504) or monotonic() >= deadline:
                assert response.status_code == 200 and response.content == marker.encode(), (url, response.status_code)
                return
            sleep(0.25)


def deploy(client, machine, domain, verify, marker):
    _, stdout = command(client, machine, ["/bin/sh", "-ec", 'mkdir -p "$1"; printf %s "$2" > "$1/index.html"',
                                        "sdk-deploy", ROOT, marker])
    assert not stdout
    complete(client, client.tasks.start(machine, {"argv": [
        "/usr/bin/python3", "-m", "http.server", str(PORT), "--bind", "0.0.0.0", "--directory", ROOT,
    ]}))
    complete(client, client.proxies.create_named(machine, "web", PORT))
    service = next(svc for svc in client.services.list(machine) if svc["name"] == "web")
    host = f"{service['service_id']}.{domain}"
    assert service["machine_id"] == machine and service["public_host"] == host, service
    deadline = monotonic() + 30
    while not (address := client.machines.get(machine).get("web_url")):
        assert monotonic() < deadline, "machine hostname was not published"
        sleep(0.25)
    machine_host = urlsplit(address).hostname
    assert machine_host.endswith("." + domain) and not machine_host.startswith("vm-"), address
    with scoped_token(client, machine, "tunnel") as token:
        read_service(token, verify, f"https://{service['public_host']}/", host, marker)
        read_service(token, verify, address, machine_host, marker)
    return address


@contextmanager
def scoped_token(client, machine, access):
    grant = client.tokens.issue({
        "label": f"SDK scoped {access} fixture",
        "scope": {"access": access, "machine_id": machine},
        "expires_at": (datetime.now(timezone.utc) + timedelta(minutes=5)).isoformat(),
    })
    try:
        yield grant["token"]
    finally:
        client.tokens.revoke(grant["token_id"], grant["revision"])


def reconnect(client, origin, verify, machine):
    with scoped_token(client, machine, "manage") as token, Client(origin, token, verify=verify) as reconnected:
        assert [row["machine_id"] for row in reconnected.machines.list()] == [machine]
        try:
            reconnected.machines.get("m_00000000000000000000000000000000")
        except PlatformError as error:
            assert error.status == 403 and error.code == "PERMISSION_DENIED", error
        else:
            raise AssertionError("Machine-scoped client could read another machine")
        assert b"".join(reconnected.fs.read(machine, FILE)) == PAYLOAD
        _, stdout = command(reconnected, machine, ["/bin/cat", FILE])
        assert stdout == PAYLOAD


def stop(client, machine):
    current = client.machines.get(machine)
    if current["power_state"] == "stopped":
        return current
    capability = current.get("capabilities", {}).get("lifecycle.stop", {})
    if capability.get("status") == "unsupported" and capability.get("reason_code") != "STOP_BARRIER_UNAVAILABLE":
        raise RuntimeError(f"System stop is unsupported: {capability}")
    ready = client.machines.wait_capability(machine, "lifecycle.stop", timeout=120)
    generation = current["binding_generation"]
    assert ready["binding_generation"] == generation
    assert ready["binding"]["execution_epoch"] == current["binding"]["execution_epoch"]
    complete(client, client.machines.action(machine, "stop", revision=ready["revision"], generation=generation))
    stopped = client.machines.get(machine)
    assert stopped["power_state"] == "stopped" and stopped["binding_generation"] == generation, stopped
    return stopped


def delete(client, machine):
    stopped = stop(client, machine)
    complete(client, client.machines.delete(machine, revision=stopped["revision"], generation=stopped["binding_generation"]))
    tombstone = client.machines.get(machine)
    assert tombstone["desired_power"] == "deleted" and tombstone["deleted_at"], tombstone
    assert all(row["machine_id"] != machine for row in client.machines.list())


def fresh_machine(client, origin, domain, verify, template, suffix):
    accepted = client.machines.create({
        **client.machines.system_placement(), "name": f"sdk-py-{suffix}", "template_id": template, "start": True,
    })
    machine = accepted["machine_id"]
    try:
        complete(client, accepted)
        boot = first_command(client, machine)
        stop(client, machine)
        complete(client, client.machines.action(machine, "start"))
        restarted = first_command(client, machine)
        assert restarted > boot, (boot, restarted)
        print(f"65 Python: first Exec passed on boot epochs {boot} and {restarted}", flush=True)

        digest = sha256(PAYLOAD).hexdigest()
        transfer = client.fs.write(machine, FILE, PAYLOAD, size=len(PAYLOAD), sha256=digest)
        assert (transfer["state"], transfer["bytes"], transfer["sha256"]) == ("completed", len(PAYLOAD), digest)
        assert b"".join(client.fs.read(machine, FILE)) == PAYLOAD
        exec_id, stdout = command(client, machine, ["/bin/cat", FILE])
        assert stdout == PAYLOAD
        print("58 Python: upload, read, stdout and exit code 0 verified", flush=True)

        reconnect(client, origin, verify, machine)
        print("69 Python: reconnected bytes and Exec match; another machine is denied", flush=True)
        address = deploy(client, machine, domain, verify, "sdk-py-" + suffix)
        print(f"59 Python: service returned deployed bytes at {address}", flush=True)
    finally:
        delete(client, machine)
    assert client.execs.wait_success(exec_id, timeout=10)["exit_code"] == 0
    try:
        client.execs.start(machine, {"argv": ["/bin/true"]})
    except PlatformError as error:
        assert error.status == 404, error
    else:
        raise AssertionError("Deleted machine accepted a new Exec")
    print("60 Python: tombstone, list removal, terminal Exec receipt and new Exec rejection verified", flush=True)


def preview_machine(client, domain, verify, snapshot, suffix):
    accepted = client.snapshot_versions.restore(snapshot, f"sdk-py-preview-{suffix}")
    machine = accepted["machine_id"]
    try:
        complete(client, accepted)
        first_command(client, machine)
        address = deploy(client, machine, domain, verify, "sdk-py-preview-" + suffix)
    finally:
        delete(client, machine)
    print(f"79 Python: fixed snapshot {snapshot}, first Exec, served bytes at {address}, then deleted", flush=True)


if __name__ == "__main__":
    suffix = uuid4().hex[:8]
    origin = os.environ["SDK_TEST_ORIGIN"]
    token = os.environ["SDK_TEST_TOKEN"]
    domain = os.environ["SDK_TEST_APPS_DOMAIN"]
    template = os.environ["SDK_TEST_TEMPLATE_ID"]
    snapshot = os.environ["SDK_TEST_SNAPSHOT"]
    fixed = snapshot.split("@")
    assert len(fixed) == 2 and all(fixed), "SDK_TEST_SNAPSHOT must be name@snapshot_id"
    verify = ssl.create_default_context(cafile=os.environ.get("SSL_CERT_FILE"))
    with Client(origin, token, verify=verify) as sdk:
        fresh_machine(sdk, origin, domain, verify, template, suffix)
        preview_machine(sdk, domain, verify, snapshot, suffix)

"""Fresh accounts and two organizations created over the installed platform API."""

from contextlib import closing
from dataclasses import dataclass
import json
import os
from pathlib import Path
import re
from secrets import token_urlsafe
import sqlite3
from stat import S_IMODE
import sys
from uuid import uuid4

from managed_system_vsock import configure_fixture_storage, request, worker

ORGANIZATION_HEADER = "X-Sandbox-Organization"


@dataclass(frozen=True)
class OrganizationAccount:
    platform: object
    cookie: str
    csrf: str
    principal_id: str = ""
    password: str = ""

    def app(self, path, method="GET", body=None, *, organization=None, status=200, headers=None, timeout=15):
        request_headers = {"Origin": self.platform.origin, "Cookie": self.cookie, "X-CSRF-Token": self.csrf}
        if organization is not None:
            request_headers[ORGANIZATION_HEADER] = organization
        request_headers.update(headers or {})
        return request(self.platform.api_connection(timeout), method, "/v1/" + path, body, request_headers, status)[0]

    def change(self, path, body=None, *, method="POST", organization=None, status=200, headers=None):
        return self.app(path, method, body, organization=organization, status=status, headers={
            "If-Control-Epoch": self.platform.epoch, "Idempotency-Key": str(uuid4()), **(headers or {}),
        })


def report_failed_launch(platform, operation_id, secrets=(), *, sanitize=None):
    def report(label, value):
        message = json.dumps(value, sort_keys=True) if isinstance(value, dict) else value
        for secret in secrets:
            if secret:
                message = message.replace(secret, "<fixture-secret>")
        print(label, sanitize(message) if sanitize else message, file=sys.stderr, flush=True)

    def log_tail(path):
        with path.open("rb") as log:
            log.seek(max(0, path.stat().st_size - 4096))
            return log.read(4096).decode(errors="replace").strip()

    try:
        receipt = worker(platform.worker, "QueryOperation", route_id="deep", bundle_digest=platform.bundle_id,
                         operation_id=operation_id)
        report("fixture Worker launch receipt", receipt)
    except (OSError, RuntimeError, ValueError, KeyError) as error:
        report("fixture Worker launch receipt unavailable", type(error).__name__)

    catalog = platform.root / "catalog/catalog.sqlite"
    try:
        with closing(sqlite3.connect(catalog.as_uri() + "?mode=ro", uri=True, timeout=2)) as db:
            launch = db.execute("""SELECT incarnation_id, machine_name, vcpus, memory_mib
                                   FROM managed_launches WHERE operation_id=?""", (operation_id,)).fetchone()
    except sqlite3.Error as error:
        report("fixture launch catalog unavailable", type(error).__name__)
        launch = None
    ids = [operation_id]
    facts = {"fixture_mode": oct(S_IMODE(platform.root.stat().st_mode)),
             "worker_socket_bytes": len(os.fsencode(platform.worker))}
    if launch:
        incarnation, name, cpus, memory = launch
        ids.extend((incarnation, name))
        facts.update(incarnation_id=incarnation, vcpus=cpus, memory_mib=memory)
        if re.fullmatch(r"vmm-[0-9a-f]{32}", incarnation):
            control = Path("/run/smolvm-custom/managed") / platform.serve_id / incarnation / "c.sock"
            facts["vmm_socket_bytes"] = len(os.fsencode(control))
            error_log = platform.root / "state/managed" / (incarnation + ".log")
            try:
                report("fixture VMM stderr", log_tail(error_log) or "(empty)")
            except OSError as error:
                report("fixture VMM stderr unavailable", type(error).__name__)
    report("fixture launch paths", facts)
    for name in ("serve.log", "worker.log"):
        try:
            lines = log_tail(platform.root / name).splitlines()
        except OSError:
            continue
        for line in lines:
            if any(identity in line for identity in ids):
                report(f"fixture {name}", line)


def wait_for_organization_execution(platform, account, organization, machine):
    current = account.app(f"machines/{machine}/wait?until=exec", organization=organization, timeout=45)
    binding = current["binding"]
    execution = platform.native(f"/machines/{current['runtime_name']}/execution")
    assert execution["instance_id"] == binding["runtime_instance_object_id"] and (
        execution["incarnation_id"], execution["execution_epoch"]
    ) == (binding["incarnation_id"], binding["execution_epoch"]), (binding, execution)
    return execution


def fork_organization_machine(account, organization, source, name, *, visibility=None):
    path = f"machines/{source}"
    item = account.app(path, organization=organization)
    body = {"child_name": name, "expected_generation": item["binding_generation"], "require_independent": True}
    if visibility is not None:
        body["visibility"] = visibility
    accepted = account.change(path + "/forks", body, organization=organization, status=202,
                              headers={"If-Match": f'"{item["revision"]}"'})
    operation = account.app(f"operations/{accepted['operation_id']}/wait?until=terminal",
                            organization=organization, timeout=175)
    assert operation["state"] == "succeeded" and len(operation["children"]) == 1, operation
    return operation["children"][0]["machine_id"]


def login_organization_account(platform, username, password):
    response, cookie = request(platform.api_connection(), "POST", "/v1/auth/login",
                               {"username": username, "password": password}, {"Origin": platform.origin})
    return OrganizationAccount(platform, cookie.split(";", 1)[0], response["csrf_token"],
                               response["principal"]["principal_id"], password)


@dataclass(frozen=True)
class OrganizationFixture:
    primary: str
    secondary: str
    owner: OrganizationAccount
    admin: OrganizationAccount
    member: OrganizationAccount
    outsider: OrganizationAccount
    member_device: OrganizationAccount
    member_username: str


def organization_fixture(platform):
    if ratio := os.environ.get("SMOLVM_WORKER_STORAGE_OVERSUB_RATIO"):
        configure_fixture_storage(platform, float(ratio))
    owner_id = platform.app("control")["principal"]["principal_id"]
    owner = OrganizationAccount(platform, platform.cookie, platform.csrf, owner_id)
    primary, = [org["organization_id"] for org in owner.app("organizations")["items"]]
    prefix = "org-test-" + uuid4().hex[:12]
    secondary = owner.change("organizations", {"name": prefix})["organization_id"]

    def invite(inviter, organization, username, password, role="member"):
        invite = inviter.change(f"organizations/{organization}/invitations", {"username": username, "role": role})
        request(platform.api_connection(), "POST", "/v1/auth/organization-invitations/accept",
                {"token": invite["token"], "password": password}, {"Origin": platform.origin})
        return login_organization_account(platform, username, password)

    admin = invite(owner, primary, prefix + "-admin", token_urlsafe(24), "admin")
    member_username = prefix + "-member"
    member = invite(admin, primary, member_username, token_urlsafe(24))
    member_device = invite(owner, secondary, member_username, member.password)
    outsider = invite(owner, secondary, prefix + "-outsider", token_urlsafe(24))
    assert member.principal_id == member_device.principal_id
    assert {org["organization_id"] for org in member.app("organizations")["items"]} == {primary, secondary}
    return OrganizationFixture(primary, secondary, owner, admin, member, outsider, member_device, member_username)

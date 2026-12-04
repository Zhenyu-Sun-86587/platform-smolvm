"""Fresh accounts and two organizations created over the installed platform API."""

from dataclasses import dataclass
import os
from secrets import token_urlsafe
from uuid import uuid4

from managed_system_vsock import configure_fixture_storage, request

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

"""Exercise organization membership, device selection and revocation over the public API."""

from secrets import token_urlsafe
from uuid import uuid4

from managed_system_vsock import request
from organization_fixture import organization_fixture


def check_organization_members(platform):
    accounts = organization_fixture(platform)
    primary, secondary = accounts.primary, accounts.secondary
    members = f"organizations/{primary}/members"
    invitations = f"organizations/{primary}/invitations"

    def roster():
        return {row["principal_id"]: row["role"] for row in accounts.owner.app(members)["items"]}

    assert roster() == {
        accounts.owner.principal_id: "owner", accounts.admin.principal_id: "admin",
        accounts.member.principal_id: "member",
    }
    accounts.outsider.app(members, status=403)
    accounts.member.change(invitations, {"username": "forbidden-member-invite"}, status=403)

    # Set both device selections explicitly so the test is independent of default ordering.
    accounts.member.app("organizations/current", "PUT", {"organization_id": primary})
    accounts.member_device.app("organizations/current", "PUT", {"organization_id": secondary})
    assert accounts.member.app("control")["principal"]["organization_id"] == primary
    assert accounts.member.app("control", organization=secondary)["principal"]["organization_id"] == secondary
    assert accounts.member.app("control")["principal"]["organization_id"] == primary
    assert accounts.member_device.app("control")["principal"]["organization_id"] == secondary

    pending = accounts.admin.change(invitations, {"username": "pending-" + uuid4().hex})
    accounts.admin.change(f"{invitations}/{pending['invitation_id']}", method="DELETE")
    request(platform.api_connection(), "POST", "/v1/auth/organization-invitations/accept",
            {"token": pending["token"], "password": token_urlsafe(24)}, {"Origin": platform.origin}, status=404)
    accounts.admin.change(f"{members}/{accounts.member.principal_id}", method="DELETE")
    assert accounts.member.principal_id not in roster()
    for device in (accounts.member, accounts.member_device):
        device.app(members, status=403)
        assert [org["organization_id"] for org in device.app("organizations")["items"]] == [secondary]
    print("Two organizations, three roles, independent device selections, revoked invitation and immediate removal verified")

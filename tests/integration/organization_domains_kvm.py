"""Claim a real organization wildcard and serve machine and proxy TLS end to end."""

from uuid import uuid4

from authorized_services_kvm import SERVICE_PORT, token, write_service
from managed_system_vsock import wait_for
from organization_fixture import organization_fixture, wait_for_organization_execution


ZONE = "team.vanity.test"


def exercise(platform, records, serve, public_http):
    f = organization_fixture(platform)
    path = f"organization/domains/{ZONE}"
    info = f.admin.change(path, {}, organization=f.primary, method="PUT")
    assert info["state"] == "pending_dns", info
    f.owner.change(f"organization/domains/child.{ZONE}", {}, organization=f.secondary, method="PUT", status=409)
    f.member.change(path, {}, organization=f.primary, method="PUT", status=403)
    for record in info["dns_records"]:
        records[record["name"]] = record["value"]
    wait_for(lambda: any(item["host"] == ZONE and item["state"] == "active" for item in
                         f.admin.app("organization/domains", organization=f.primary)["items"]), timeout=40)

    name = "org-web-" + uuid4().hex[:8]
    op = f.owner.change("machines", {
        "name": name, "template_id": "t_system", "start": True, "runtime_instance_id": platform.serve_id,
        "boot_mode": "system", "visibility": "shared", "resources": {"cpu_count": 1, "memory_mib": 512},
    }, organization=f.primary, status=202)
    completed = f.owner.app(f"operations/{op['operation_id']}/wait?until=terminal", organization=f.primary, timeout=175)
    assert completed["state"] == "succeeded", completed
    mid = completed["machine_id"]
    ref = wait_for_organization_execution(platform, f.owner, f.primary, mid)
    write_service(platform, ref)
    serve(platform, ref, "http", SERVICE_PORT)
    machine = f.owner.app(f"machines/{mid}", organization=f.primary)
    settings_path = f"machines/{mid}/ingress/settings"
    settings = f.owner.app(f"machines/{mid}/ingress", organization=f.primary)
    published = f.owner.change(settings_path, {
        "https_mode": "manual", "https_port": SERVICE_PORT, "https_protocol": "http", "https_public": True,
    }, organization=f.primary, method="PUT", headers={"If-Match": f'"{settings["settings"]["revision"]}"'})
    assert (published["https_mode"], published["https_port"], published["https_protocol"],
            published["https_public"]) == ("manual", SERVICE_PORT, "http", True), published
    registered = f.owner.change(f"machines/{mid}/services", {
        "name": "api", "protocol": "http", "guest_port": SERVICE_PORT,
        "expected_generation": machine["binding_generation"],
    }, organization=f.primary, status=202, headers={"If-Match": f'"{machine["revision"]}"'})
    platform.complete(registered)
    def check_receipt(host, receipt, credential=None):
        status, body = public_http(platform, host, receipt, credential)
        if (status, body) != (200, (receipt + "\n").encode()):
            if credential:
                body = body.replace(credential.encode(), b"<redacted>")
            raise AssertionError(f"{host} returned HTTP {status} for {receipt}: {body[:1024]!r}")

    host = name + "." + ZONE
    check_receipt(host, "organization-domain")
    check_receipt("api." + host, "organization-proxy", token(platform, mid))
    f.admin.change(path, None, organization=f.primary, method="DELETE", status=204)
    print("Organization 19 verified delegated DNS, machine and named service TLS, and overlap rejection")

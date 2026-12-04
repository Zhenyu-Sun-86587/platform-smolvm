"""Verify organization-scoped DNS and packet forwarding on the ordinary Worker network."""

from uuid import uuid4

from authorized_services_kvm import SERVICE_PORT, write_service
from managed_system_vsock import wait_for
from organization_fixture import organization_fixture


def exercise(platform, physical_network, serve):
    f = organization_fixture(platform)
    run = uuid4().hex[:8]

    def create(org, name, membership):
        account = f.owner
        accepted = account.change("machines", {
            "name": f"organization-{run}-{name}", "template_id": "t_system", "start": True,
            "runtime_instance_id": platform.serve_id, "boot_mode": "system",
            "resources": {"cpu_count": 1, "memory_mib": 512},
            "network": {"network_id": physical_network["network_id"], "mode": "native"},
            "spec": {"version": 1, "networks": [membership]},
        }, organization=org, status=202)
        op = account.app(f"operations/{accepted['operation_id']}/wait?until=terminal", organization=org, timeout=175)
        assert op["state"] == "succeeded", op
        mid = op["machine_id"]
        view = account.app(f"machines/{mid}", organization=org)
        ref = platform.native(f"/machines/{view['runtime_name']}/execution")
        policy = account.app(f"machines/{mid}/networks", organization=org)
        assert policy["status"] == "applied" and policy["networks"] == [membership], policy
        return mid, ref

    destination, dst_ref = create(f.primary, "target", "office")
    _, permitted = create(f.primary, "allowed", "office")
    _, unrelated = create(f.primary, "unrelated", "build")
    _, foreign = create(f.secondary, "foreign", "office")
    write_service(platform, dst_ref)
    serve(platform, dst_ref, "tcp", SERVICE_PORT)
    network = f"machines/{destination}/network"
    endpoint = wait_for(lambda: view if (view := f.owner.app(network, organization=f.primary))["state"] == "published" else None)
    name, address = endpoint["machine_dns_name"], endpoint["private_ipv4"]
    assert name and address, endpoint
    probe = r'''
use IO::Socket::INET;
$SIG{ALRM}=sub { exit 4; };
alarm 4;
my $sock=IO::Socket::INET->new(PeerAddr=>$ARGV[0],PeerPort=>$ARGV[1],Proto=>"tcp") or exit 4;
print $sock "organization-private-probe\n";
my $line=<$sock>;
exit(($line // "") eq "organization-private-probe\n" ? 0 : 4);
'''
    connect = ["perl", "-e", probe]
    assert address.encode() in platform.guest(permitted, ["getent", "ahostsv4", name])
    platform.guest(permitted, [*connect, name, str(SERVICE_PORT)])
    for ref in unrelated, foreign:
        platform.guest(ref, ["/bin/sh", "-ec", 'if getent ahostsv4 "$1" >/dev/null; then exit 1; fi', "dns", name])
        platform.guest(ref, [*connect, address, str(SERVICE_PORT)], expected=4)
    f.member.app(network, organization=f.secondary, status=404)
    print("Organization 18 verified DNS and TCP allow/deny with the same Worker network and repeated network names")

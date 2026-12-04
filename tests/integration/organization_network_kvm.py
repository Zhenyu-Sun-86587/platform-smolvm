"""Verify organization-scoped DNS and packet forwarding on the ordinary Worker network."""

from uuid import uuid4

from authorized_services_kvm import SERVICE_PORT, write_service
from managed_system_vsock import wait_for
from organization_fixture import organization_fixture, wait_for_organization_execution


def exercise(platform, physical_network, serve, *, warm=False):
    f = organization_fixture(platform)
    run = uuid4().hex[:8]

    def create(org, name, membership=None, expect_warm=False):
        account = f.owner
        body = {
            "name": f"organization-{run}-{name}", "template_id": "t_system", "start": True,
            "runtime_instance_id": platform.serve_id, "boot_mode": "system",
            "resources": {"cpu_count": 1, "memory_mib": 512},
        }
        if membership is not None:
            body["network"] = {"network_id": physical_network["network_id"], "mode": "native"}
            body["spec"] = {"version": 1, "networks": [membership]}
        accepted = account.change("machines", body, organization=org, status=202)
        op = account.app(f"operations/{accepted['operation_id']}/wait?until=terminal", organization=org, timeout=175)
        assert op["state"] == "succeeded", op
        if expect_warm:
            assert op["result"]["launch_path"] == "warm_pool", op
        mid = op["machine_id"]
        ref = wait_for_organization_execution(platform, account, org, mid)
        policy = account.app(f"machines/{mid}/networks", organization=org)
        assert policy["status"] == "applied" and policy["networks"] == ([] if membership is None else [membership]), policy
        return mid, ref

    if warm:
        _, permitted = create(f.primary, "allowed")
        _, foreign = create(f.secondary, "foreign")
        pool = f.owner.app("warm-pool", organization=f.primary)
        profile = {"template_id": "t_system", "runtime_instance_id": platform.serve_id,
                   "cpu_count": 1, "memory_mib": 512, "target_ready": 1}
        f.owner.change("warm-pool/config", {"profiles": [profile]}, method="PUT", organization=f.primary,
                       headers={"If-Match": f'"{pool["revision"]}"'})

        def stock_ready():
            return any(item["ready_slots"] == 1 for item in f.owner.app("warm-pool", organization=f.primary)["items"]
                       if item["runtime_instance_id"] == platform.serve_id and item["template_id"] == "t_system")

        wait_for(stock_ready, timeout=180)
        destination, dst_ref = create(f.primary, "warm-target", expect_warm=True)
        blocked = [foreign]
    else:
        destination, dst_ref = create(f.primary, "target", "office")
        _, permitted = create(f.primary, "allowed", "office")
        _, unrelated = create(f.primary, "unrelated", "build")
        _, foreign = create(f.secondary, "foreign", "office")
        blocked = [unrelated, foreign]
    write_service(platform, dst_ref)
    serve(platform, dst_ref, "tcp", SERVICE_PORT)
    network = f"machines/{destination}/network"
    endpoint = wait_for(lambda: view if (view := f.owner.app(network, organization=f.primary))["state"] == "published" else None)
    label = "warm-target" if warm else "target"
    name = f"organization-{run}-{label}.machine.private"
    assert endpoint.get("machine_dns_name") == name, endpoint
    address = endpoint["private_ipv4"]
    assert address, endpoint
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
    for ref in blocked:
        platform.guest(ref, ["/bin/sh", "-ec", 'if getent ahostsv4 "$1" >/dev/null; then exit 1; fi', "dns", name])
        platform.guest(ref, [*connect, address, str(SERVICE_PORT)], expected=4)
    f.member.app(network, organization=f.secondary, status=404)
    if warm:
        print("Organization 18 verified the warm-pool launch and default-network DNS and TCP isolation")
    else:
        print("Organization 18 verified DNS and TCP allow/deny with the same Worker network and repeated network names")

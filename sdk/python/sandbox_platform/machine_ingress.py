"""Machine HTTPS, SSH, raw port, and domain settings."""

from urllib.parse import quote


class MachineIngress:
    def __init__(self, client, machine_id):
        self._client = client
        self._path = f"machines/{quote(machine_id, safe='')}/ingress"

    def get(self):
        return self._client.get(self._path)

    def set_settings(self, *, revision, intent=None, **settings):
        return self._client.mutate(self._path + "/settings", settings, method="PUT", revision=revision, intent=intent)

    def set_raw(self, guest_port, protocols=("tcp",), *, revision=None, intent=None):
        return self._client.mutate(f"{self._path}/raw/{int(guest_port)}", {"protocols": list(protocols)},
                                   method="PUT", revision=revision, intent=intent)

    def remove_raw(self, guest_port, *, revision, intent=None):
        return self._client.mutate(f"{self._path}/raw/{int(guest_port)}",
                                   method="DELETE", revision=revision, intent=intent)

    def plan_domain(self, hostname):
        return self._client.get(self._domain(hostname) + "/plan")

    def confirm_domain(self, hostname, *, intent=None):
        return self._client.mutate(self._domain(hostname), {"confirm": True}, method="PUT", intent=intent)

    def remove_domain(self, hostname, *, revision, intent=None):
        return self._client.mutate(self._domain(hostname), method="DELETE", revision=revision, intent=intent)

    def _domain(self, hostname):
        return f"{self._path}/domains/{quote(hostname, safe='')}"

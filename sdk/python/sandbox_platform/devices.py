"""Device enrollment proof, device inventory, and separate Guest grants."""

from base64 import urlsafe_b64encode
from dataclasses import dataclass, field
from hashlib import sha256
from secrets import token_bytes

from ._wire import item


_AUTHORIZATIONS = "auth/device-authorizations"


@dataclass(frozen=True)
class DeviceExchangeProof:
    """Retain the proof with its authorization ID until exchange completes."""

    value: str = field(repr=False)

    @classmethod
    def generate(cls):
        return cls(urlsafe_b64encode(token_bytes(32)).decode("ascii").rstrip("="))

    @property
    def challenge(self):
        return sha256(self.value.encode("ascii")).hexdigest()


def _authorization(authorization_id, action):
    return item(_AUTHORIZATIONS, authorization_id) + "/" + action


class DeviceAuthorizationsResource:
    def __init__(self, client):
        self._client = client

    def start(self, label, platform, client_version, *, proof: DeviceExchangeProof):
        """Start enrollment with no bearer, or renew with an existing device bearer."""
        body = {"label": label, "platform": platform, "client_version": client_version,
                "exchange_challenge": proof.challenge}
        return (self._client._request("POST", _AUTHORIZATIONS, json=body)).json()

    def status(self, authorization_id, *, proof: DeviceExchangeProof):
        return self._proof_action(authorization_id, "status", proof)

    def cancel(self, authorization_id, *, proof: DeviceExchangeProof):
        return self._proof_action(authorization_id, "cancel", proof)

    def exchange(self, authorization_id, *, proof: DeviceExchangeProof):
        """Exchange approval once. The response carries the new device credential."""
        return self._proof_action(authorization_id, "exchange", proof)

    def _proof_action(self, authorization_id, action, proof):
        return (self._client._request(
            "POST", _authorization(authorization_id, action), json={"exchange_proof": proof.value},
        )).json()

    def review(self, authorization_id, user_code):
        """Review using an owner browser session and its CSRF token."""
        return (self._client._request(
            "POST", _authorization(authorization_id, "review"), json={"user_code": user_code},
        )).json()

    def decide(self, authorization_id, user_code, *, approve: bool, intent=None):
        """Approve or deny using the owner browser session."""
        decision = "approved" if approve else "denied"
        return self._client.mutate(_authorization(authorization_id, "decision"),
                                      {"user_code": user_code, "decision": decision}, intent=intent)


class AsyncDeviceAuthorizationsResource:
    def __init__(self, client):
        self._client = client

    async def start(self, label, platform, client_version, *, proof: DeviceExchangeProof):
        """Start enrollment with no bearer, or renew with an existing device bearer."""
        body = {"label": label, "platform": platform, "client_version": client_version,
                "exchange_challenge": proof.challenge}
        return (await self._client._request("POST", _AUTHORIZATIONS, json=body)).json()

    async def status(self, authorization_id, *, proof: DeviceExchangeProof):
        return await self._proof_action(authorization_id, "status", proof)

    async def cancel(self, authorization_id, *, proof: DeviceExchangeProof):
        return await self._proof_action(authorization_id, "cancel", proof)

    async def exchange(self, authorization_id, *, proof: DeviceExchangeProof):
        """Exchange approval once. The response carries the new device credential."""
        return await self._proof_action(authorization_id, "exchange", proof)

    async def _proof_action(self, authorization_id, action, proof):
        return (await self._client._request(
            "POST", _authorization(authorization_id, action), json={"exchange_proof": proof.value},
        )).json()

    async def review(self, authorization_id, user_code):
        """Review using an owner browser session and its CSRF token."""
        return (await self._client._request(
            "POST", _authorization(authorization_id, "review"), json={"user_code": user_code},
        )).json()

    async def decide(self, authorization_id, user_code, *, approve: bool, intent=None):
        """Approve or deny using the owner browser session."""
        decision = "approved" if approve else "denied"
        return await self._client.mutate(_authorization(authorization_id, "decision"),
                                      {"user_code": user_code, "decision": decision}, intent=intent)


class DevicesResource:
    def __init__(self, client):
        self._client = client

    def list(self, *, limit=100):
        return self._client.pages("devices", limit=limit)

    def get(self, device_id):
        return self._client.get(item("devices", device_id))

    def revoke(self, device_id, *, revision, intent=None):
        return self._client.mutate(item("devices", device_id), method="DELETE", revision=revision, intent=intent)


class AsyncDevicesResource:
    def __init__(self, client):
        self._client = client

    def list(self, *, limit=100):
        return self._client.pages("devices", limit=limit)

    async def get(self, device_id):
        return await self._client.get(item("devices", device_id))

    async def revoke(self, device_id, *, revision, intent=None):
        return await self._client.mutate(item("devices", device_id), method="DELETE", revision=revision, intent=intent)


class GuestGrantsResource:
    def __init__(self, client):
        self._client = client

    def list(self, *, limit=100):
        return self._client.pages("guest-grants", limit=limit)

    def create(self, spec, *, intent=None):
        return self._client.mutate("guest-grants", spec, intent=intent)

    def credential(self, grant_id, *, ttl_seconds, intent=None):
        """Request a credential for the live attested execution (1–600 seconds)."""
        return self._client.mutate(item("guest-grants", grant_id) + "/credential",
                                      {"ttl_seconds": ttl_seconds}, intent=intent)

    def revoke(self, grant_id, *, revision, intent=None):
        return self._client.mutate(item("guest-grants", grant_id), method="DELETE", revision=revision, intent=intent)


class AsyncGuestGrantsResource:
    def __init__(self, client):
        self._client = client

    def list(self, *, limit=100):
        return self._client.pages("guest-grants", limit=limit)

    async def create(self, spec, *, intent=None):
        return await self._client.mutate("guest-grants", spec, intent=intent)

    async def credential(self, grant_id, *, ttl_seconds, intent=None):
        """Request a credential for the live attested execution (1–600 seconds)."""
        return await self._client.mutate(item("guest-grants", grant_id) + "/credential",
                                      {"ttl_seconds": ttl_seconds}, intent=intent)

    async def revoke(self, grant_id, *, revision, intent=None):
        return await self._client.mutate(item("guest-grants", grant_id), method="DELETE", revision=revision, intent=intent)

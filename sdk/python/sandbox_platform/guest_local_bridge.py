"""Read-only device bridge resources for the attested Guest clients."""

import re


BRIDGE_PATH = "guest/local-bridge"
BRIDGE_ACTION = "local_bridge.read"
BRIDGE_GRANT_HEADER = "X-Guest-Bridge-Grant"
BRIDGE_PROOF_HEADER = "X-Sandbox-Bridge-Source-Proof"
BRIDGE_PROOF_ENV = "SANDBOX_GUEST_BRIDGE_SOURCE_PROOF"
_REQUEST_ID = re.compile(r"br_[0-9a-f]{32}")


def _request_path(request_id):
    if not _REQUEST_ID.fullmatch(request_id):
        raise ValueError("invalid bridge request ID")
    return f"{BRIDGE_PATH}/requests/{request_id}"


def _headers(grant_id):
    return {BRIDGE_GRANT_HEADER: grant_id} if grant_id else None


def _receipt(response, request_id, submitted=False):
    value = response.json()
    if (not isinstance(value, dict) or value.get("request_id") != request_id
            or (submitted and (response.status_code != 202 or not value.get("device_id")))):
        raise ValueError("Guest relay returned an invalid local bridge receipt")
    return value


class GuestLocalBridgeResource:
    def __init__(self, guest):
        self._guest = guest

    def devices(self):
        return self._guest._request("GET", BRIDGE_PATH + "/devices").json()

    def submit(self, request):
        request_id = request["request_id"]
        _request_path(request_id)
        response = self._guest._request("POST", BRIDGE_PATH + "/requests", json=request)
        return _receipt(response, request_id, submitted=True)

    def receipt(self, request_id, *, grant_id=None):
        response = self._guest._request("GET", _request_path(request_id) + "/receipt", headers=_headers(grant_id))
        return _receipt(response, request_id)

    def result(self, request_id, *, grant_id=None):
        """Return a context manager for the original 202 status or 200 byte stream."""
        return self._guest._stream(_request_path(request_id), headers=_headers(grant_id))


class AsyncGuestLocalBridgeResource:
    def __init__(self, guest):
        self._guest = guest

    async def devices(self):
        response = await self._guest._request("GET", BRIDGE_PATH + "/devices")
        return response.json()

    async def submit(self, request):
        request_id = request["request_id"]
        _request_path(request_id)
        response = await self._guest._request("POST", BRIDGE_PATH + "/requests", json=request)
        return _receipt(response, request_id, submitted=True)

    async def receipt(self, request_id, *, grant_id=None):
        response = await self._guest._request("GET", _request_path(request_id) + "/receipt", headers=_headers(grant_id))
        return _receipt(response, request_id)

    def result(self, request_id, *, grant_id=None):
        """Return an async context manager for the original 202 status or 200 byte stream."""
        return self._guest._stream(_request_path(request_id), headers=_headers(grant_id))

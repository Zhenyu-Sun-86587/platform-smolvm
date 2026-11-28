"""Provider credential metadata, selections, and GitHub login receipts."""

from ._wire import item


def _account(kind, provider):
    return item(item("credential-accounts", kind), provider)


def _selection(kind, provider, machine_id):
    route = "credential-account-selections"
    if machine_id is not None:
        route = item("machines", machine_id) + "/" + route
    return item(item(route, kind), provider)


_GITHUB_LOGIN = "credential-accounts/git/github/oauth-logins"


class CredentialAccountsResource:
    def __init__(self, client):
        self._client = client

    def capabilities(self, kind, provider):
        """Return server support and authorization for this provider."""
        return self._client.get(_account(kind, provider) + "/capabilities")

    def list(self, kind, provider):
        return (self._client.get(_account(kind, provider)))["accounts"]

    def get(self, kind, provider, account_id):
        return self._client.get(item(_account(kind, provider), account_id))

    def save(self, kind, provider, alias, token, *, expires_at=None, commit_name=None, commit_email=None, intent=None):
        body = {"alias": alias, "token": token, "expires_at": expires_at,
                "commit_name": commit_name, "commit_email": commit_email}
        return self._client.mutate(_account(kind, provider),
                                      {key: value for key, value in body.items() if value is not None}, intent=intent)

    def update(self, kind, provider, account_id, *, revision, alias, token=None, expires_at=None,
               commit_name=None, commit_email=None, intent=None):
        body = {"alias": alias, "token": token, "expires_at": expires_at,
                "commit_name": commit_name, "commit_email": commit_email}
        return self._client.mutate(item(_account(kind, provider), account_id),
                                      {key: value for key, value in body.items() if value is not None},
                                      method="PUT", revision=revision, intent=intent)

    def delete(self, kind, provider, account_id, *, revision, intent=None):
        return self._client.mutate(item(_account(kind, provider), account_id),
                                      method="DELETE", revision=revision, intent=intent)

    def get_selection(self, kind, provider, *, machine_id=None):
        """Return the configured selection and the observed effective source."""
        return self._client.get(_selection(kind, provider, machine_id))

    def set_selection(self, kind, provider, mode, *, revision, account_id=None, machine_id=None, intent=None):
        body = {"mode": mode, "revision": revision}
        if account_id is not None:
            body["account_id"] = account_id
        return self._client.mutate(_selection(kind, provider, machine_id), body, method="PUT", intent=intent)

    def start_github_login(self, *, alias=None, account_id=None, revision=None, commit_name=None,
                           commit_email=None, intent=None):
        body = {"alias": alias, "account_id": account_id, "revision": revision,
                "commit_name": commit_name, "commit_email": commit_email}
        return self._client.mutate(_GITHUB_LOGIN, {key: value for key, value in body.items() if value is not None},
                                      intent=intent)

    def github_login(self, login_id):
        return self._client.get(item(_GITHUB_LOGIN, login_id))


class AsyncCredentialAccountsResource:
    def __init__(self, client):
        self._client = client

    async def capabilities(self, kind, provider):
        """Return server support and authorization for this provider."""
        return await self._client.get(_account(kind, provider) + "/capabilities")

    async def list(self, kind, provider):
        return (await self._client.get(_account(kind, provider)))["accounts"]

    async def get(self, kind, provider, account_id):
        return await self._client.get(item(_account(kind, provider), account_id))

    async def save(self, kind, provider, alias, token, *, expires_at=None, commit_name=None, commit_email=None, intent=None):
        body = {"alias": alias, "token": token, "expires_at": expires_at,
                "commit_name": commit_name, "commit_email": commit_email}
        return await self._client.mutate(_account(kind, provider),
                                      {key: value for key, value in body.items() if value is not None}, intent=intent)

    async def update(self, kind, provider, account_id, *, revision, alias, token=None, expires_at=None,
               commit_name=None, commit_email=None, intent=None):
        body = {"alias": alias, "token": token, "expires_at": expires_at,
                "commit_name": commit_name, "commit_email": commit_email}
        return await self._client.mutate(item(_account(kind, provider), account_id),
                                      {key: value for key, value in body.items() if value is not None},
                                      method="PUT", revision=revision, intent=intent)

    async def delete(self, kind, provider, account_id, *, revision, intent=None):
        return await self._client.mutate(item(_account(kind, provider), account_id),
                                      method="DELETE", revision=revision, intent=intent)

    async def get_selection(self, kind, provider, *, machine_id=None):
        """Return the configured selection and the observed effective source."""
        return await self._client.get(_selection(kind, provider, machine_id))

    async def set_selection(self, kind, provider, mode, *, revision, account_id=None, machine_id=None, intent=None):
        body = {"mode": mode, "revision": revision}
        if account_id is not None:
            body["account_id"] = account_id
        return await self._client.mutate(_selection(kind, provider, machine_id), body, method="PUT", intent=intent)

    async def start_github_login(self, *, alias=None, account_id=None, revision=None, commit_name=None,
                           commit_email=None, intent=None):
        body = {"alias": alias, "account_id": account_id, "revision": revision,
                "commit_name": commit_name, "commit_email": commit_email}
        return await self._client.mutate(_GITHUB_LOGIN, {key: value for key, value in body.items() if value is not None},
                                      intent=intent)

    async def github_login(self, login_id):
        return await self._client.get(item(_GITHUB_LOGIN, login_id))

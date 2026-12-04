"""Called by platformd as sandbox. Paths and redacted errors are controlled by the host."""
import json
import os
import secrets
import stat
import sys

payload = json.load(sys.stdin)
provider = payload["provider"]
files = {
    "codex": [(".codex", "auth.json")],
    "claude-code": [(".claude", ".credentials.json")],
    "antigravity": [(".gemini/antigravity", "oauth_creds.json"),
                    (".gemini/antigravity-cli", "antigravity-oauth-token")],
}[provider]
os.umask(0o077)
directory_flags = os.O_DIRECTORY | os.O_RDONLY | os.O_NOFOLLOW
root = os.open(sys.argv[1], directory_flags)
clean = payload["clean"]
clear_personal = payload.get("clear_personal", False)


def directory(relative):
    fd = os.dup(root)
    for component in relative.split("/"):
        if not clean:
            try:
                os.mkdir(component, 0o700, dir_fd=fd)
            except FileExistsError:
                pass
        new = os.open(component, directory_flags, dir_fd=fd)
        os.close(fd)
        fd = new
        if not clean:
            os.fchmod(fd, 0o700)
    return fd


def read(fd, name):
    try:
        raw = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=fd)
    except FileNotFoundError:
        return {}
    with os.fdopen(raw, "rb") as f:
        if not stat.S_ISREG(os.fstat(f.fileno()).st_mode):
            raise ValueError("expected regular file")
        value = json.loads(f.read(4 * 1024 * 1024 + 1))
        if not isinstance(value, dict):
            raise ValueError("expected JSON object")
        return value


def write(fd, name, value):
    temp = ".platform-" + secrets.token_hex(12)
    with os.fdopen(os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600, dir_fd=fd), "w") as f:
        try:
            json.dump(value, f, ensure_ascii=False)
            f.flush()
            os.fsync(f.fileno())
            os.replace(temp, name, src_dir_fd=fd, dst_dir_fd=fd)
        finally:
            remove(fd, temp)


def remove(fd, name):
    try:
        os.unlink(name, dir_fd=fd)
    except FileNotFoundError:
        pass


if clear_personal and provider == "codex":
    remove(root, ".git-credentials")
    for path, filename in ((".config/git", "credentials"), (".config/gh", "hosts.yml"),
                           (".local/share/opencode", "auth.json")):
        try:
            folder = directory(path)
        except FileNotFoundError:
            continue
        try:
            remove(folder, filename)
        finally:
            os.close(folder)

for path, filename in files:
    try:
        folder = directory(path)
    except FileNotFoundError:
        if clean:
            continue
        raise
    marker = ".platform-agent-account"
    previous = read(folder, marker)
    if clean and not previous and not clear_personal:
        os.close(folder)
        continue
    if not clean:
        # Mark before writing so an interrupted delivery is also cleanable.
        write(folder, marker, {"managed": True, "setup": bool(payload.get("setup")) or previous.get("setup", False)})
        write(folder, filename, payload["credential"])
    if provider == "claude-code":
        if not clean:
            prefs = read(root, ".claude.json")
            prefs["hasCompletedOnboarding"] = True
            account = prefs.setdefault("oauthAccount", {})
            for key, value in (("emailAddress", payload.get("email")), ("accountUuid", payload.get("account_id"))):
                if value:
                    account[key] = value
                else:
                    account.pop(key, None)
            write(root, ".claude.json", prefs)
        else:
            prefs = read(root, ".claude.json")
            account = prefs.get("oauthAccount")
            if isinstance(account, dict):
                if clear_personal:
                    account.clear()
                else:
                    account.pop("emailAddress", None)
                    account.pop("accountUuid", None)
                if not account:
                    prefs.pop("oauthAccount")
                write(root, ".claude.json", prefs)
        if payload.get("setup") or previous.get("setup") or clear_personal:
            settings = read(folder, "settings.json")
            env = settings.setdefault("env", {})
            if payload.get("setup") and not clean:
                env["CLAUDE_CODE_OAUTH_TOKEN"] = payload["credential"]["claudeAiOauth"]["accessToken"]
            else:
                env.pop("CLAUDE_CODE_OAUTH_TOKEN", None)
                if not env:
                    settings.pop("env")
            write(folder, "settings.json", settings)
    if clean:
        remove(folder, filename)
        remove(folder, marker)
    else:
        write(folder, marker, {"managed": True, "setup": bool(payload.get("setup"))})
    os.close(folder)

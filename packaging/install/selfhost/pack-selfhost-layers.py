"""Build content-addressed archives from the packer's normalized staging tree."""
import hashlib
import json
from pathlib import Path
import re
import subprocess
import sys


SCHEMA = "SelfHostReleaseManifest/1"
ARCH = "linux-amd64"
LAYERS = {
    "platform": ("platformd", "sandbox-node", "deepfork-deploy", "setup.sh", "release-tag", "composio.tar.gz"),
    "worker": ("runtime/smolvm-resourced",),
    "vmm-firmware": ("runtime/smolvm", "libkrun.so", "firmware/libkrunfw.so",
                     "firmware/vmlinux", "firmware/kernel.config", "guest/identity-helper"),
    "rootfs": ("guest/system-debian.tar.gz",),
}


def digest(path):
    h = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def pack(tag, tree, out, reuse):
    previous = {}
    if reuse:
        manifest = json.loads(Path(reuse).read_text())
        if manifest["schema"] != SCHEMA or manifest["arch"] != ARCH or manifest["layers"].keys() != LAYERS.keys():
            raise ValueError("incompatible reuse manifest")
        previous = manifest["layers"]

    layers = {}
    for name, paths in LAYERS.items():
        if name == "platform":
            paths += tuple(p for p in ("sandboxctl", "sandbox-taskd", "sandbox-agent-session", "selfhost-qualification.json")
                           if (tree / p).is_file())
        files = {p: digest(tree / p) for p in sorted(paths)}
        if name in previous and previous[name]["files"] == files:
            old = previous[name]
            if not (re.fullmatch(r"[0-9A-Fa-f]{64}", old["sha256"])
                    and re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]*", old["asset"]) and ".." not in old["asset"]
                    and re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]*", old["release_tag"])
                    and type(old["size"]) is int and old["size"] > 0):
                raise ValueError(f"invalid reuse reference for {name}")
            layers[name] = old
            continue

        archive = out / "layer.tar.gz"
        subprocess.run(["tar", "--format=gnu", "--sort=name", "--mtime=@1767225600",
                        "--owner=0", "--group=0", "--numeric-owner", "-I", "gzip -n",
                        "-cf", str(archive.resolve()), "-C", str(tree), "--", *files], check=True)
        sha = digest(archive)
        asset = f"deepfork-layer-{name}-{sha[:12]}-{ARCH}.tar.gz"
        layers[name] = dict(asset=asset, release_tag=tag, sha256=sha, size=archive.stat().st_size, files=files)
        archive.rename(out / asset)
        (out / (asset + ".sha256")).write_text(f"{sha}  {asset}\n")

    manifest = dict(schema=SCHEMA, tag=tag, arch=ARCH, layers=layers)
    (out / f"deepfork-smolvm-{tag}-{ARCH}-manifest.json").write_text(json.dumps(manifest, indent=2) + "\n")


if __name__ == "__main__":
    tag, tree, out, reuse = sys.argv[1:]
    pack(tag, Path(tree), Path(out), reuse)

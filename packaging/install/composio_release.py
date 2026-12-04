"""Select and verify the server-side Composio files shared by release formats."""

import json
from itertools import chain
import os
from pathlib import Path
import shutil
import sys


WORKER_FILES = ("worker.mjs", "connections.mjs", "catalogue.mjs", "package.json", "package-lock.json")


def read_json(path):
    def unique(pairs):
        obj = {}
        for name, value in pairs:
            if name in obj:
                raise ValueError(f"duplicate key {name!r} in {path}")
            obj[name] = value
        return obj

    return json.loads(path.read_text(encoding="utf-8"), object_pairs_hook=unique)


def worker_files(source, modules):
    for name in WORKER_FILES:
        yield source / name, name

    lock = read_json(source / "package-lock.json")
    packages = lock.get("packages")
    if lock.get("lockfileVersion") != 3 or not isinstance(packages, dict) or modules.is_symlink() or not modules.is_dir():
        raise ValueError("Composio requires the production modules and npm lockfile version 3")
    for name, package in packages.items():
        if not name or package.get("dev"):
            continue
        parts = name.split("/")
        if parts[0] != "node_modules" or any(part in {"", ".", ".."} for part in parts):
            raise ValueError("invalid Composio npm lock path")
        manifest = modules.joinpath(*parts[1:], "package.json")
        if package.get("optional") and not manifest.exists():
            continue
        installed = read_json(manifest)
        if installed["version"] != package["version"]:
            raise ValueError(f"Composio dependency {name} differs from the npm lock")

    for directory, folders, files in os.walk(modules):
        root = Path(directory)
        if root == modules:
            # The worker imports modules directly and uses neither npm links nor npm metadata.
            folders[:] = [name for name in folders if name != ".bin"]
            files = [name for name in files if name != ".package-lock.json"]
        if any((root / name).is_symlink() for name in folders + files):
            raise ValueError("Composio dependency tree contains a symlink")
        for name in sorted(files):
            path = root / name
            yield path, f"node_modules/{path.relative_to(modules).as_posix()}"


def assemble(source, modules, node, output):
    if not node.is_file() or not node.stat().st_size or not os.access(node, os.X_OK):
        raise ValueError("Composio requires an executable Node")
    for path, name in chain(((node, "bin/node"),), worker_files(source, modules)):
        if path.is_symlink() or not path.is_file():
            raise ValueError(f"expected a regular Composio file: {path}")
        dest = output / name
        dest.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(path, dest)
        dest.chmod(0o755 if name == "bin/node" else 0o644)


if __name__ == "__main__":
    assemble(*map(Path, sys.argv[1:]))

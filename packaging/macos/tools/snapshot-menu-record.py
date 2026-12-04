#!/usr/bin/env python3
"""Local sandboxctl endpoint for the rendered macOS snapshot test."""

import json
import os
from pathlib import Path
import sys


def main():
    arguments = sys.argv[1:]
    assert arguments[:2] == ["--profile", "fixture"] and arguments[2] == "--config-dir", arguments[:3]
    command = arguments[4:]
    origin = "https://snapshot-menu.invalid"
    if command[:2] == ["--url", origin]:
        command = command[2:]
    assert command.pop(0) == "--json", command
    match command:
        case ["profile", "status"]:
            response = {"profile": "fixture", "saved": True, "origin": origin}
        case ["daemon", "status"]:
            response = {"ipc_version": 1, "profile": "fixture", "saved": True, "running": False,
                        "ssh_sync_enabled": False, "bridge_enabled": False,
                        "platform_connected": False, "bridge_connected": False}
        case ["machines" | "templates", "list", "--limit", "100", "--cursor", ""]:
            response = {"items": []}
        case ["snapshots", "list", "--limit", "100", "--cursor", ""]:
            source = json.loads(Path(os.environ["SDK_MENU_INPUT"]).read_text())
            response = {"items": source["items"]}
        case ["--strict-result", "machines", "create", "--from-snapshot", snapshot, "--", name]:
            source = json.loads(Path(os.environ["SDK_MENU_INPUT"]).read_text())
            assert snapshot == source["chosen_snapshot_id"] and name, (snapshot, name)
            # Save the actual executable arguments so the Linux leg can verify the exact command.
            receipt = Path(os.environ["SDK_MENU_RECEIPT"])
            with receipt.open("x") as handle:
                json.dump({"argv": arguments, "fixture_id": source["fixture_id"]}, handle)
            response = {"result": {"machine_id": "m_menu_command_recorded"}}
        case _:
            raise AssertionError(f"unexpected menu command: {command!r}")
    print(json.dumps(response))


if __name__ == "__main__":
    main()

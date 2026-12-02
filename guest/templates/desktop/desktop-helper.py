"""Structured, single-display desktop operations, run as the desktop account."""

import base64
import fcntl
import json
import math
import os
from pathlib import Path
import pwd
import re
import socket
import struct
import subprocess
import sys
import time
import uuid

from gi.repository import Gio, GLib

RUNTIME = Path(os.environ["XDG_RUNTIME_DIR"])
DROP_OWNER = pwd.getpwnam("sandbox-desktop")
BUTTONS = {"left": 1, "middle": 2, "right": 3}
SCROLL = {"up": 4, "down": 5, "left": 6, "right": 7}
MODIFIERS = {"ctrl": "Control_L", "control": "Control_L", "alt": "Alt_L",
             "shift": "Shift_L", "meta": "Super_L", "super": "Super_L",
             "cmd": "Super_L", "win": "Super_L", "option": "Alt_L"}
SCREENSHOT_CHUNK = 384 * 1024
KEY = re.compile(r"[A-Za-z0-9_]+(?:\+[A-Za-z0-9_]+)*\Z")


class Rejected(Exception):
    def __init__(self, code, message):
        self.code = code
        self.message = message


def invalid(message):
    raise Rejected("INVALID_ARGUMENT", message)


def command(*args):
    return subprocess.check_output(args, timeout=12, stderr=subprocess.DEVNULL)


def xdotool(*args):
    return command("xdotool", *(str(arg) for arg in args))


def dimensions():
    output = command("xrandr", "--current").decode("utf-8")
    match = re.search(r"^Screen \d+:[^\n]* current (\d+) x (\d+),", output, re.MULTILINE)
    if match is None:
        raise Rejected("DESKTOP_NOT_READY", "The desktop display is unavailable")
    return int(match[1]), int(match[2])


def save_display(display):
    tmp = RUNTIME / "display.json.new"
    tmp.write_text(json.dumps(display))
    tmp.replace(RUNTIME / "display.json")
    return display


def current_display():
    width, height = dimensions()
    state = RUNTIME / "display.json"
    if not state.exists():
        return save_display(dict(id=uuid.uuid4().hex, generation=1, width=width,
                                 height=height, held=False))
    display = json.loads(state.read_text())
    if (display["width"], display["height"]) != (width, height):
        display.update(width=width, height=height, generation=display["generation"] + 1)
        save_display(display)
    return display


def same_display(display, request):
    if request["id"] != display["id"] or request["generation"] != display["generation"]:
        raise Rejected("DISPLAY_GENERATION_CHANGED", "The display dimensions or ownership changed")


def integer(value, low, high, name):
    if type(value) is not int or not low <= value <= high:
        invalid(f"Invalid {name}")
    return value


def resize_framebuffer(width, height):
    # Xtigervnc leaves its own RFB server on this private Unix socket.
    # The Worker-facing x11vnc process only mirrors the X framebuffer.
    version = b"RFB 003.008\n"
    with socket.socket(socket.AF_UNIX) as connection:
        connection.settimeout(3)
        connection.connect(str(RUNTIME.parent / "server" / "geometry.sock"))
        with connection.makefile("rb") as reply:
            if reply.read(len(version)) != version:
                raise Rejected("DISPLAY_SIZE_UNAVAILABLE", "Unsupported desktop geometry protocol")
            connection.sendall(version)
            security_count = reply.read(1)
            if not security_count or 1 not in reply.read(security_count[0]):
                raise Rejected("DISPLAY_SIZE_UNAVAILABLE", "The desktop geometry socket refused access")
            connection.sendall(b"\x01")
            if reply.read(4) != b"\x00" * 4:
                raise Rejected("DISPLAY_SIZE_UNAVAILABLE", "The desktop geometry socket refused access")
            connection.sendall(b"\x01")  # ClientInit with a shared session.
            initial = reply.read(24)
            if len(initial) != 24:
                raise Rejected("DISPLAY_SIZE_UNAVAILABLE", "The desktop geometry response was incomplete")
            name_size = int.from_bytes(initial[20:24], "big")
            if name_size > 4096 or len(reply.read(name_size)) != name_size:
                raise Rejected("DISPLAY_SIZE_UNAVAILABLE", "The desktop geometry response was invalid")
            connection.sendall(struct.pack(">BxHi", 2, 1, -308))  # ExtendedDesktopSize.
            connection.sendall(struct.pack(">BxHHBxIHHHHI", 251, width, height, 1,
                                           0, 0, 0, width, height, 0))
            deadline = time.monotonic() + 2
            while time.monotonic() < deadline:
                if dimensions() == (width, height):
                    command("feh", "--no-fehbg", "--bg-fill", "/usr/local/share/sandbox-desktop/wallpaper.png")
                    return
                time.sleep(0.05)
    raise Rejected("DISPLAY_SIZE_UNAVAILABLE", "X11 refused the requested display dimensions")


def set_display(display, width, height, held):
    if (width, height, held) == (display["width"], display["height"], display["held"]):
        return display
    if (width, height) != (display["width"], display["height"]):
        try:
            resize_framebuffer(width, height)
        except OSError as error:
            raise Rejected("DISPLAY_SIZE_UNAVAILABLE", "The desktop geometry socket is unavailable") from error
    return save_display(dict(display, width=width, height=height, held=held,
                             generation=display["generation"] + 1))


def point(data, display):
    return (integer(data.get("x"), 0, display["width"] - 1, "x coordinate"),
            integer(data.get("y"), 0, display["height"] - 1, "y coordinate"))


def screenshot(display, options):
    width, height = display["width"], display["height"]
    rect = options.get("crop", dict(x=0, y=0, width=width, height=height))
    x, y = point(rect, display)
    crop_width = integer(rect.get("width"), 1, width - x, "crop width")
    crop_height = integer(rect.get("height"), 1, height - y, "crop height")
    scale = options.get("scale", 1)
    if type(scale) not in (int, float) or not math.isfinite(scale) or not 0.01 <= scale <= 2:
        invalid("Invalid screenshot scale")
    out_width = max(1, int(crop_width * scale + 0.5))
    out_height = max(1, int(crop_height * scale + 0.5))
    if out_width * out_height > 5120 * 2880:
        invalid("Scaled screenshot exceeds the framebuffer pixel limit")
    fmt = options.get("format", "png")
    if fmt not in ("png", "jpeg", "webp"):
        invalid("Unsupported screenshot format")
    output = command("import", "-window", "root", "-crop",
                     f"{crop_width}x{crop_height}+{x}+{y}", "+repage", "-resize",
                     f"{out_width}x{out_height}!", "-strip", f"{fmt}:-")
    if not output or len(output) > 10 * 1024 * 1024:
        raise Rejected("SCREENSHOT_SIZE_UNAVAILABLE", "Reduce the screenshot crop or scale")
    if dimensions() != (width, height):
        raise Rejected("DISPLAY_GENERATION_CHANGED", "The display changed while taking the screenshot")
    result = dict(format=fmt, width=out_width, height=out_height,
                  transform=dict(source_width=width, source_height=height,
                                 x=x, y=y, width=crop_width, height=crop_height))
    if len(output) <= SCREENSHOT_CHUNK:
        result["data"] = base64.b64encode(output).decode("ascii")
        return result
    # Runtime foreground exec envelopes are bounded. Preserve a single image
    # while the platform retrieves it in small exact-execution chunks.
    for previous in RUNTIME.glob("screenshot-*.bin"):
        if time.time() - previous.stat().st_mtime > 240:
            previous.unlink()
    identifier = uuid.uuid4().hex
    (RUNTIME / f"screenshot-{identifier}.bin").write_bytes(output)
    result.update(blob_id=identifier, blob_size=len(output))
    return result


def screenshot_chunk(request):
    identifier = request.get("id", "")
    if not re.fullmatch(r"[0-9a-f]{32}", identifier):
        invalid("Invalid screenshot ID")
    path = RUNTIME / f"screenshot-{identifier}.bin"
    if not path.is_file():
        raise Rejected("SCREENSHOT_UNAVAILABLE", "The screenshot snapshot expired")
    size = path.stat().st_size
    offset = integer(request.get("offset"), 0, size - 1, "screenshot offset")
    with path.open("rb") as stream:
        stream.seek(offset)
        content = stream.read(SCREENSHOT_CHUNK)
    if offset + len(content) == size:
        path.unlink()
    return dict(chunk=base64.b64encode(content).decode("ascii"))


def application_entries():
    entries = {}
    for identifier in ("browser.desktop", "terminal.desktop", "files.desktop"):
        app = Gio.DesktopAppInfo.new(identifier)
        if app and app.should_show():
            entries[identifier] = app
    return entries


def applications():
    items = []
    for identifier, app in application_entries().items():
        entry = dict(id=identifier, name=app.get_display_name())
        icon = app.get_icon()
        if isinstance(icon, Gio.ThemedIcon):
            entry["icon"] = icon.get_names()[0]
        items.append(entry)
    return dict(items=items)


def launch(identifier, environment=None):
    app = application_entries().get(identifier)
    if app is None:
        raise Rejected("DESKTOP_APP_NOT_FOUND", "The desktop application is unavailable")
    context = None
    result = dict(id=identifier)
    if environment is not None:
        context = Gio.AppLaunchContext()
        boot_names = Path("/run/sandbox-boot-environment/names")
        if boot_names.is_file():
            for name in boot_names.read_text(encoding="ascii").splitlines():
                context.unsetenv(name)
        # A D-Bus-activated application otherwise inherits the long-running
        # D-Bus daemon's environment instead of this start's resolution.
        if app.get_boolean("DBusActivatable"):
            desktop = GLib.KeyFile()
            desktop.load_from_file(app.get_filename(), GLib.KeyFileFlags.NONE)
            desktop.set_boolean("Desktop Entry", "DBusActivatable", False)
            app = Gio.DesktopAppInfo.new_from_keyfile(desktop)
            if app is None:
                raise Rejected("DESKTOP_APP_START_FAILED", "The desktop application has no executable start command")
        for name, value in (environment["values"] or {}).items():
            context.setenv(name, value)
        result["environment_revision"] = environment["revision"]
    # GUI processes outlive this foreground Agent RPC. Give them independent
    # descriptors so they cannot hold open or write to its JSON response.
    with open(os.devnull, "r+b") as null:
        fd = null.fileno()
        started = app.launch_uris_as_manager_with_fds(
            [], context, GLib.SpawnFlags.SEARCH_PATH, None, None, None, None, fd, fd, fd)
    if not started:
        raise Rejected("DESKTOP_APP_START_FAILED", "The desktop application did not start")
    return result


def drop_target():
    output = command("xprop", "-root", "_NET_CLIENT_LIST_STACKING").decode("utf-8")
    windows = re.findall(r"0x[0-9a-f]+", output)
    for window in reversed(windows):
        try:
            attrs = command("xprop", "-id", window, "WM_CLASS", "_NET_WM_STATE").decode("utf-8")
            if not re.search(r'^WM_CLASS\(STRING\).*"Thunar"', attrs, re.MULTILINE):
                continue
            if "_NET_WM_STATE_HIDDEN" in attrs:
                continue
            title = xdotool("getwindowname", window).decode("utf-8").removesuffix("\n")
        except (subprocess.CalledProcessError, UnicodeError):
            continue
        candidates = (title, title.removesuffix(" - Thunar"))
        for directory in candidates:
            if os.path.isabs(directory) and os.path.isdir(directory) and os.stat(directory).st_uid == DROP_OWNER.pw_uid:
                return dict(directory=directory, home=DROP_OWNER.pw_dir)
        break
    # The Agent publishes desktop drops only under the dedicated account’s UID.
    return dict(home=DROP_OWNER.pw_dir)


def key_name(key):
    if not isinstance(key, str) or not KEY.fullmatch(key) or len(key) > 128:
        invalid("Invalid X11 keysym or chord")
    return "+".join(MODIFIERS.get(part.lower(), part) for part in key.split("+"))


def input_action(display, action, environment=None):
    kind = action["type"]
    if kind == "wait":
        duration = integer(action.get("duration_ms"), 0, 10000, "wait duration")
        time.sleep(duration / 1000)
        return {}
    if kind == "launch":
        return launch(action["id"], environment)
    if kind == "cursor":
        matches = re.search(rb"x:(\d+) y:(\d+)", xdotool("getmouselocation"))
        if matches is None:
            raise Rejected("DESKTOP_NOT_READY", "The pointer position is unavailable")
        return dict(cursor=dict(x=int(matches[1]), y=int(matches[2])))
    if kind in ("hold", "release"):
        width = integer(action.get("width", 1280), 320, 5120, "screen width")
        height = integer(action.get("height", 800), 200, 2880, "screen height")
        if kind == "release":
            width, height = display["width"], display["height"]
        return dict(display=set_display(display, width, height, kind == "hold"))
    if kind == "type":
        value = action.get("text")
        if not isinstance(value, str) or not value or len(value.encode("utf-8")) > 16384 or "\x00" in value:
            invalid("Invalid text input")
        # xdotool type is bound to the Guest keyboard layout. Clipboard paste
        # carries UTF-8 and newlines without interpreting them as keystrokes.
        subprocess.run(["xclip", "-selection", "clipboard", "-in"], input=value.encode("utf-8"), stdout=subprocess.DEVNULL,
                       check=True, timeout=5, stderr=subprocess.DEVNULL)
        xdotool("key", "--clearmodifiers", "ctrl+v")
        return {}
    if kind == "key":
        key = key_name(action.get("key"))
        duration = integer(action.get("duration_ms", 0), 0, 10000, "key duration")
        if duration:
            try:
                xdotool("keydown", key)
                time.sleep(duration / 1000)
            finally:
                xdotool("keyup", key)
        else:
            xdotool("key", "--clearmodifiers", key)
        return {}
    if kind not in ("click", "move", "down", "up", "drag", "scroll"):
        invalid("Unknown input action")
    button = BUTTONS.get(action.get("button", "left"))
    if button is None:
        invalid("Invalid pointer button")
    coords = None
    if kind not in ("down", "up", "scroll") or "x" in action or "y" in action:
        coords = point(action, display)
    count = integer(action.get("count", 1), 1, 3, "click count")
    scroll = SCROLL.get(action.get("direction"))
    if kind == "scroll" and scroll is None:
        invalid("Invalid scroll direction")
    amount = integer(action.get("amount", 1), 1, 100, "scroll amount")
    path = []
    if kind == "drag":
        path = [point(step, display) for step in action.get("path", [])]
        if "to_x" in action or "to_y" in action or not path:
            path.append(point(dict(x=action.get("to_x"), y=action.get("to_y")), display))
    modifiers = [MODIFIERS.get(modifier.lower()) for modifier in action.get("modifiers", [])]
    if any(modifier is None for modifier in modifiers):
        invalid("Invalid pointer modifier")
    try:
        if modifiers:
            xdotool("keydown", *modifiers)
        if coords is not None:
            xdotool("mousemove", *coords)
        if kind == "click":
            xdotool("click", "--repeat", count, "--delay", 100, button)
        if kind in ("down", "up"):
            xdotool("mousedown" if kind == "down" else "mouseup", button)
        if kind == "scroll":
            xdotool("click", "--repeat", amount, "--delay", 10, scroll)
        if kind == "drag":
            try:
                xdotool("mousedown", button)
                for step in path:
                    xdotool("mousemove", *step)
                    time.sleep(0.015)
            finally:
                xdotool("mouseup", button)
    finally:
        if modifiers:
            xdotool("keyup", *reversed(modifiers))
    return {}


def execute(method, request):
    if method == "screenshot-chunk":
        return screenshot_chunk(request)
    display = current_display()
    if method == "display":
        return dict(display=display, environment_launch=True)
    if method == "apps":
        return applications()
    if method == "launch":
        return launch(request["id"], request.get("environment"))
    if method == "drop-target":
        return drop_target()
    if method == "screenshot":
        return dict(display=display, screenshot=screenshot(display, request))
    same_display(display, request["expected"])
    if method == "resize":
        if display["held"]:
            return dict(display=display)
        width = integer(request.get("width"), 320, 5120, "screen width")
        height = integer(request.get("height"), 200, 2880, "screen height")
        return dict(display=set_display(display, width, height, False))
    if method != "action":
        invalid("Unknown desktop method")
    result = input_action(display, request["action"], request.get("environment"))
    delay = request.get("delay_ms", 0)
    if delay:
        time.sleep(delay / 1000)
    after = result.setdefault("display", current_display())
    if "screenshot" in request:
        try:
            result["screenshot"] = screenshot(after, request["screenshot"])
        except (Rejected, subprocess.SubprocessError):
            result["screenshot_error"] = dict(code="SCREENSHOT_UNAVAILABLE",
                                              message="The input completed, but the screenshot failed")
    return result


def main():
    os.environ["DBUS_SESSION_BUS_ADDRESS"] = (RUNTIME / "bus-address").read_text().strip()
    os.environ["XDG_CURRENT_DESKTOP"] = "Openbox"
    # A resolver can supply up to 256 KiB before JSON escaping.
    request = json.loads(sys.stdin.read((2 << 20) + 1))
    # Framebuffer changes and input share the same lock inside the operating
    # system. Delayed old commands cannot start against a new display.
    with (RUNTIME / "commands.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        try:
            result = execute(sys.argv[1], request)
        except Rejected as error:
            result = dict(error=dict(code=error.code, message=error.message))
        except (GLib.Error, subprocess.SubprocessError):
            result = dict(error=dict(code="DESKTOP_COMMAND_UNCERTAIN",
                                     message="A graphical command could not be confirmed"))
    print(json.dumps(result, ensure_ascii=True, separators=(",", ":")))


if __name__ == "__main__":
    main()

"""Configure the Debian-provided rc.xml inside an offline guest."""
import xml.etree.ElementTree as ET

ns = "http://openbox.org/3.4/rc"
ET.register_namespace("", ns)
tag = "{%s}" % ns
path = "/etc/xdg/openbox/rc.xml"
tree = ET.parse(path)


def set_child(parent, name, value):
    child = parent.find(tag + name)
    if child is None:
        child = ET.SubElement(parent, tag + name)
    child.text = value


theme = tree.find(tag + "theme")
for name, value in (("name", "BoxdDark"), ("titleLayout", "LIMC"), ("animateIconify", "no")):
    set_child(theme, name, value)
for font in theme.findall(tag + "font"):
    for name, value in (("name", "Inter"), ("size", "9"), ("weight", "Normal")):
        set_child(font, name, value)
placement = tree.find(tag + "placement")
set_child(placement, "policy", "Smart")
set_child(placement, "center", "yes")
menu = tree.find(tag + "menu")
for item in menu.findall(tag + "file"):
    menu.remove(item)
set_child(menu, "file", "/etc/xdg/openbox/sandbox-menu.xml")
for command in tree.iter(tag + "command"):
    if command.text in ("x-terminal-emulator", "xterm"):
        command.text = "/usr/local/bin/sandbox-terminal"
keyboard = tree.find(tag + "keyboard")
for key, x in (("W-Left", "0"), ("W-Right", "-0")):
    for old in keyboard.findall(tag + "keybind"):
        if old.get("key") == key:
            keyboard.remove(old)
    bind = ET.SubElement(keyboard, tag + "keybind", key=key)
    ET.SubElement(bind, tag + "action", name="Unmaximize")
    move = ET.SubElement(bind, tag + "action", name="MoveResizeTo")
    for name, value in (("x", x), ("y", "0"), ("width", "50%"), ("height", "100%")):
        set_child(move, name, value)
tree.write(path, encoding="utf-8", xml_declaration=True)

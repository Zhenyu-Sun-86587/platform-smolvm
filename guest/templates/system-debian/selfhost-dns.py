#!/usr/bin/python3
"""Resolve through the caller's Worker first, then recurse through the self-host uplink."""
import concurrent.futures
import os
from pathlib import Path
import selectors
import socket
import struct
import sys
import threading

LISTENER = "127.31.53.1"
# Host end of the self-host transit link. Its DNS port follows the host resolver.
RECURSOR = "169.254.245.1"


def gateway():
    with open("/proc/net/route") as routes:
        for line in routes.read().splitlines()[1:]:
            _, dst, gw, flags, *_ = line.split()
            if dst == "00000000" and int(flags, 16) & 2:
                return socket.inet_ntoa(struct.pack("<I", int(gw, 16)))


def configure():
    # The identity helper can replace this file after a fork or restore.
    path = Path("/etc/resolv.conf")
    text = f"nameserver {LISTENER}\n"
    if path.is_file() and path.read_text() == text:
        return
    tmp = path.with_name(".selfhost-resolv.new")
    tmp.write_text(text)
    tmp.chmod(0o644)
    os.replace(tmp, path)


def exchange(packet, address, tcp=False):
    kind = socket.SOCK_STREAM if tcp else socket.SOCK_DGRAM
    with socket.socket(socket.AF_INET, kind) as sock:
        sock.settimeout(3)
        sock.connect((address, 53))
        if tcp:
            with sock.makefile("rb") as stream:
                sock.sendall(len(packet).to_bytes(2, "big") + packet)
                response = read_frame(stream)
        else:
            sock.send(packet)
            response = sock.recv(65535)
        if len(response) < 12 or response[:2] != packet[:2] or not response[2] & 128:
            raise ValueError("invalid DNS reply")
        return response


def read_frame(stream):
    size = int.from_bytes(stream.read(2), "big")
    data = stream.read(size)
    if size < 12 or len(data) != size:
        raise ValueError("short DNS frame")
    return data


def resolve(packet, tcp=False):
    if len(packet) < 17 or packet[2] & 128 or packet[4:6] != b"\0\1":
        raise ValueError("expected one DNS question")
    pos, labels = 12, []
    while pos < len(packet) and packet[pos]:
        size = packet[pos]
        if size > 63 or pos + size >= len(packet):
            raise ValueError("invalid DNS label")
        labels.append(packet[pos+1:pos+1+size].lower())
        pos += size + 1
    if pos + 5 > len(packet):
        raise ValueError("missing DNS question")
    router = gateway()
    try:
        if not router:
            raise OSError("no managed route")
        # Worker DNS is UDP-only and supports plain queries. Strip additional
        # records for this first lookup. Keep DNS flags and EDNS for recursion.
        plain = packet[:6] + bytes(6) + packet[12:pos+5]
        answer = exchange(plain, router)
        if answer[3] & 15 != 3 or len(labels) < 2 or labels[-1] == b"private":
            return answer
        return exchange(packet, RECURSOR, tcp)
    except (ValueError, OSError):
        # Do not skip a failed private lookup: host-bound names depend on it.
        return packet[:2] + b"\x81\x82" + packet[4:6] + bytes(6) + packet[12:pos+5]


def serve():
    selector = selectors.DefaultSelector()
    slots = threading.BoundedSemaphore(32)

    def reply(sock, client=None, packet=None):
        try:
            if client is None:
                with sock, sock.makefile("rb") as stream:
                    sock.settimeout(5)
                    data = resolve(read_frame(stream), True)
                    sock.sendall(len(data).to_bytes(2, "big") + data)
            else:
                sock.sendto(resolve(packet), client)
        except (ValueError, OSError):
            pass
        finally:
            slots.release()

    for kind in (socket.SOCK_DGRAM, socket.SOCK_STREAM):
        sock = socket.socket(socket.AF_INET, kind)
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        sock.bind((LISTENER, 53))
        if kind == socket.SOCK_STREAM:
            sock.listen(32)
        selector.register(sock, selectors.EVENT_READ)
    with concurrent.futures.ThreadPoolExecutor(max_workers=32) as pool:
        while True:
            for key, _ in selector.select():
                sock = key.fileobj
                if sock.type == socket.SOCK_STREAM:
                    conn, _ = sock.accept()
                    if slots.acquire(False):
                        pool.submit(reply, conn)
                    else:
                        conn.close()
                else:
                    data, client = sock.recvfrom(65535)
                    if slots.acquire(False):
                        pool.submit(reply, sock, client, data)


if __name__ == "__main__":
    configure() if sys.argv[1:] == ["configure"] else serve()

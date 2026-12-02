"""Forward only the guest's current IPv4 gateway to TigerVNC's Unix socket."""

import asyncio
import fcntl
import os
from pathlib import Path
import select
import socket
import struct
import time

RUNTIME = Path("/run/sandbox-desktop")
SERVER = RUNTIME / "server"


def gateway():
    # Re-evaluate after a fork or restore. Fail closed without a default route.
    routes = []
    with open("/proc/net/route") as table:
        next(table)
        for row in table:
            _, dest, via, flags, _, _, metric, mask, *_ = row.split()
            if dest == mask == "00000000" and int(flags, 16) & 3 == 3:
                routes.append((int(metric), socket.inet_ntoa(struct.pack("=I", int(via, 16)))))
    return min(routes)[1] if routes else None


async def copy(reader, writer):
    while data := await reader.read(65536):
        writer.write(data)
        await writer.drain()


async def serve():
    timeout = int(os.environ.get("SANDBOX_DESKTOP_IDLE_SECONDS", "300"))
    if timeout < 0:
        raise ValueError("idle timeout must be nonnegative")
    clients = set()
    changed = asyncio.Event()
    def now():
        return time.clock_gettime(time.CLOCK_BOOTTIME)

    disconnected = now()

    async def accept(reader, writer):
        nonlocal disconnected
        peer = writer.get_extra_info("peername")[0]
        backend = None
        pumps = []
        try:
            if peer != gateway() or clients:
                return
            clients.add(writer)
            changed.set()
            source, backend = await asyncio.open_unix_connection(str(SERVER / "geometry.sock"))
            pumps = [asyncio.create_task(copy(reader, backend)), asyncio.create_task(copy(source, writer))]
            await asyncio.wait(pumps, return_when=asyncio.FIRST_COMPLETED)
        finally:
            for pump in pumps:
                pump.cancel()
            if backend:
                backend.close()
            writer.close()
            if writer in clients:
                clients.remove(writer)
                disconnected = now()
                changed.set()
            await asyncio.gather(*pumps, return_exceptions=True)

    async with await asyncio.start_server(accept, "0.0.0.0", 5900) as listener:
        with socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as notify:
            notify.sendto(b"READY=1", os.environ["NOTIFY_SOCKET"].replace("@", "\x00", 1))
        print("Gateway listening on port 5900", flush=True)
        with open("/run/sandbox-desktop.lock", "rb") as lock:
            while True:
                changed.clear()
                if clients or timeout == 0:
                    await changed.wait()
                    continue
                # API dispatch and idle teardown take the same lock. An API
                # call already in flight keeps its full operation protected.
                try:
                    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError:
                    delay = min(timeout, 1)
                else:
                    try:
                        activity = float((RUNTIME / "last-activity").read_text().strip() or 0)
                        delay = max(activity, disconnected) + timeout - now()
                        if delay <= 0:
                            if not select.select(listener.sockets, [], [], 0)[0]:
                                (SERVER / "stopping").touch()
                                return
                            delay = 0.05
                    finally:
                        fcntl.flock(lock, fcntl.LOCK_UN)
                try:
                    await asyncio.wait_for(changed.wait(), delay)
                except asyncio.TimeoutError:
                    pass


if __name__ == "__main__":
    asyncio.run(serve())

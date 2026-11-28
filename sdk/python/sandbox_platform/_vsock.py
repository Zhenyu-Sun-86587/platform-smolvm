"""HTTP/1.1 transport on the Guest VM's attested host vsock."""

import asyncio
from contextlib import contextmanager
import socket

import httpcore
import httpx


RELAY_HOST = "guest-relay"
_ERROR_NAMES = (
    "ConnectTimeout", "ReadTimeout", "WriteTimeout", "PoolTimeout", "ConnectError", "ReadError", "WriteError",
    "LocalProtocolError", "RemoteProtocolError", "UnsupportedProtocol",
)
_ERRORS = {getattr(httpcore, name): getattr(httpx, name) for name in _ERROR_NAMES}


@contextmanager
def map_core_errors():
    try:
        yield
    except tuple(_ERRORS) as error:
        raise _ERRORS[type(error)](str(error)) from error


def relay_socket():
    if not hasattr(socket, "AF_VSOCK"):
        raise OSError("Guest transport requires Linux AF_VSOCK")
    return socket.socket(socket.AF_VSOCK, socket.SOCK_STREAM)


def relay_port(port):
    if not isinstance(port, int) or not 0 < port < 2**32:
        raise ValueError("expected a positive Guest relay port")
    return port


def core_request(request):
    parts = request.url
    if (parts.scheme, parts.host, parts.port) != ("http", RELAY_HOST, None):
        raise httpx.UnsupportedProtocol("expected the local Guest relay authority", request=request)
    return httpcore.Request(
        method=request.method,
        url=httpcore.URL(scheme=parts.raw_scheme, host=parts.raw_host, target=parts.raw_path),
        headers=request.headers.raw, content=request.stream, extensions=request.extensions,
    )


class _SocketStream(httpcore.NetworkStream):
    def __init__(self, channel):
        self.channel = channel

    def read(self, max_bytes, timeout=None):
        try:
            self.channel.settimeout(timeout)
            return self.channel.recv(max_bytes)
        except TimeoutError as error:
            raise httpcore.ReadTimeout(str(error)) from error
        except OSError as error:
            raise httpcore.ReadError(str(error)) from error

    def write(self, buffer, timeout=None):
        try:
            self.channel.settimeout(timeout)
            self.channel.sendall(buffer)
        except TimeoutError as error:
            raise httpcore.WriteTimeout(str(error)) from error
        except OSError as error:
            raise httpcore.WriteError(str(error)) from error

    def close(self):
        self.channel.close()


class _Backend(httpcore.NetworkBackend):
    def __init__(self, port):
        self.port = port

    def connect_tcp(self, host, port, timeout=None, local_address=None, socket_options=None):
        try:
            channel = relay_socket()
            try:
                channel.settimeout(timeout)
                channel.connect((socket.VMADDR_CID_HOST, self.port))
            except BaseException:
                channel.close()
                raise
        except TimeoutError as error:
            raise httpcore.ConnectTimeout(str(error)) from error
        except OSError as error:
            raise httpcore.ConnectError(str(error)) from error
        return _SocketStream(channel)


class _AsyncSocketStream(httpcore.AsyncNetworkStream):
    def __init__(self, channel):
        self.channel = channel

    async def read(self, max_bytes, timeout=None):
        try:
            return await asyncio.wait_for(asyncio.get_running_loop().sock_recv(self.channel, max_bytes), timeout)
        except asyncio.TimeoutError as error:
            raise httpcore.ReadTimeout(str(error)) from error
        except OSError as error:
            raise httpcore.ReadError(str(error)) from error

    async def write(self, buffer, timeout=None):
        try:
            await asyncio.wait_for(asyncio.get_running_loop().sock_sendall(self.channel, buffer), timeout)
        except asyncio.TimeoutError as error:
            raise httpcore.WriteTimeout(str(error)) from error
        except OSError as error:
            raise httpcore.WriteError(str(error)) from error

    async def aclose(self):
        self.channel.close()


class _AsyncBackend(httpcore.AsyncNetworkBackend):
    def __init__(self, port):
        self.port = port

    async def connect_tcp(self, host, port, timeout=None, local_address=None, socket_options=None):
        try:
            channel = relay_socket()
            try:
                channel.setblocking(False)
                address = (socket.VMADDR_CID_HOST, self.port)
                await asyncio.wait_for(asyncio.get_running_loop().sock_connect(channel, address), timeout)
            except BaseException:
                channel.close()
                raise
        except asyncio.TimeoutError as error:
            raise httpcore.ConnectTimeout(str(error)) from error
        except OSError as error:
            raise httpcore.ConnectError(str(error)) from error
        return _AsyncSocketStream(channel)

    async def sleep(self, seconds):
        await asyncio.sleep(seconds)


class _ResponseStream(httpx.SyncByteStream):
    def __init__(self, stream):
        self.stream = stream

    def __iter__(self):
        with map_core_errors():
            yield from self.stream

    def close(self):
        self.stream.close()


class _AsyncResponseStream(httpx.AsyncByteStream):
    def __init__(self, stream):
        self.stream = stream

    async def __aiter__(self):
        with map_core_errors():
            async for chunk in self.stream:
                yield chunk

    async def aclose(self):
        await self.stream.aclose()


class GuestTransport(httpx.BaseTransport):
    def __init__(self, port):
        self.pool = httpcore.ConnectionPool(network_backend=_Backend(port), max_keepalive_connections=0)

    def handle_request(self, request):
        with map_core_errors():
            response = self.pool.handle_request(core_request(request))
        return httpx.Response(
            response.status, headers=response.headers, stream=_ResponseStream(response.stream),
            extensions=response.extensions,
        )

    def close(self):
        self.pool.close()


class AsyncGuestTransport(httpx.AsyncBaseTransport):
    def __init__(self, port):
        self.pool = httpcore.AsyncConnectionPool(network_backend=_AsyncBackend(port), max_keepalive_connections=0)

    async def handle_async_request(self, request):
        with map_core_errors():
            response = await self.pool.handle_async_request(core_request(request))
        return httpx.Response(
            response.status, headers=response.headers, stream=_AsyncResponseStream(response.stream),
            extensions=response.extensions,
        )

    async def aclose(self):
        await self.pool.aclose()

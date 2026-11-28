import { spawn } from "node:child_process";
import { Readable } from "node:stream";
import { pipeline } from "node:stream/promises";
// Node's net module has no AF_VSOCK socket constructor. The short-lived bridge
// uses Python's Linux socket implementation and only talks to the host CID.
const bridge = String.raw `
from contextlib import closing
import http.client, json, socket, sys
class Relay(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_VSOCK, socket.SOCK_STREAM)
        self.sock.settimeout(connect_ms / 1000)
        self.sock.connect((socket.VMADDR_CID_HOST, port))
        self.sock.settimeout(None)

port, connect_ms = map(int, sys.argv[1:])
method, path, pairs, has_body = json.loads(sys.stdin.buffer.readline())
headers = dict(pairs)
headers["Connection"] = "close"
with closing(Relay("guest-relay", port)) as conn:
    body = sys.stdin.buffer if has_body else None
    conn.request(method, path, body=body, headers=headers, encode_chunked=has_body)
    with conn.getresponse() as response:
        sys.stdout.buffer.write(json.dumps([response.status, response.getheaders()]).encode() + b"\n")
        sys.stdout.buffer.flush()
        while chunk := response.read1(65536):
            sys.stdout.buffer.write(chunk)
            sys.stdout.buffer.flush()
        if response.length is not None and response.length != 0:
            raise http.client.IncompleteRead(b"", response.length)
`;
export function vsockFetch(port, connectTimeoutMs, python) {
    return async (url, init) => {
        if (process.platform !== "linux")
            throw new Error("Guest identity discovery requires Linux virtio-vsock");
        if (url.origin !== "http://guest-relay" || !url.pathname.startsWith("/v1/")) {
            throw new Error("Invalid Guest relay authority");
        }
        init.signal?.throwIfAborted();
        const request = new Request(url, init);
        const child = spawn(python, ["-I", "-c", bridge, String(port), String(connectTimeoutMs)], {
            stdio: ["pipe", "pipe", "ignore"], signal: init.signal ?? undefined,
        });
        const exit = new Promise((resolve, reject) => {
            child.once("error", reject);
            child.once("close", code => {
                if (code === 0)
                    resolve();
                else
                    reject(new TypeError("The Linux virtio-vsock relay could not complete the request"));
            });
        });
        // Process and pipe failures are observed even when cancellation wins a race.
        void exit.catch(() => { });
        child.stdin.write(JSON.stringify([request.method, url.pathname + url.search, [...request.headers], !!request.body]) + "\n");
        const send = request.body
            ? pipeline(Readable.fromWeb(request.body), child.stdin)
            : new Promise((resolve, reject) => {
                child.stdin.once("error", reject);
                child.stdin.end(resolve);
            });
        void send.catch(() => child.kill());
        const chunks = child.stdout[Symbol.asyncIterator]();
        let head = Buffer.alloc(0);
        try {
            for (;;) {
                const newline = head.indexOf(10);
                if (newline >= 0) {
                    const [status, headers] = JSON.parse(head.subarray(0, newline).toString());
                    if (status >= 300 && status < 400)
                        throw new Error("Guest relay redirect is forbidden");
                    if (status === 204 || status === 205 || request.method === "HEAD") {
                        await exit;
                        return new Response(null, { status, headers });
                    }
                    const initial = head.subarray(newline + 1);
                    return new Response(new ReadableStream({
                        start(controller) {
                            if (initial.length)
                                controller.enqueue(initial);
                        },
                        async pull(controller) {
                            const next = await chunks.next();
                            if (!next.done) {
                                controller.enqueue(next.value);
                            }
                            else {
                                await exit;
                                controller.close();
                            }
                        },
                        async cancel() {
                            child.kill();
                            await chunks.return?.();
                        },
                    }), { status, headers });
                }
                if (head.length > 65536)
                    throw new Error("Guest relay response headers exceed 64 KiB");
                const next = await chunks.next();
                if (next.done) {
                    await exit;
                    throw new TypeError("Guest relay did not return an HTTP response");
                }
                head = Buffer.concat([head, next.value]);
            }
        }
        catch (error) {
            child.kill();
            init.signal?.throwIfAborted();
            throw error;
        }
    };
}

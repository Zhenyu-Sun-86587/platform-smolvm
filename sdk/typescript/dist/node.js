import { createWriteStream, openAsBlob } from "node:fs";
import { mkdtemp, rename, rm } from "node:fs/promises";
import { dirname, join } from "node:path";
import { Readable } from "node:stream";
import { pipeline } from "node:stream/promises";
import { Agent } from "undici";
import { Client } from "./index.js";
import { checkedInteger } from "./streaming.js";
export * from "./index.js";
export * from "./node-guest.js";
export * from "./guest-local-bridge.js";
export class NodeClient extends Client {
    agent;
    constructor(url, token, { connectTimeoutMs = 10000, ...options } = {}) {
        checkedInteger(connectTimeoutMs, "connectTimeoutMs", 1, 0x7fffffff);
        const agent = options.fetch ? undefined : new Agent({ connect: { timeout: connectTimeoutMs } });
        super(url, token, {
            ...options,
            fetch: options.fetch ?? ((url, init) => {
                const request = { ...init, dispatcher: agent };
                return fetch(url, request);
            }),
        });
        this.agent = agent;
    }
    close() {
        super.close();
        void this.agent?.destroy().catch(() => { });
    }
    async uploadFromPath(id, path, filename, options) {
        options?.signal?.throwIfAborted();
        return this.files.upload(id, path, await openAsBlob(filename), options);
    }
    async downloadToPath(id, path, filename, signal) {
        const tempDir = await mkdtemp(join(dirname(filename), ".sandbox-download-"));
        const temp = join(tempDir, "file");
        try {
            const response = await this.files.download(id, path, signal);
            if (response.body) {
                await pipeline(Readable.fromWeb(response.body), createWriteStream(temp, { mode: 0o600 }), { signal });
            }
            else {
                const { writeFile } = await import("node:fs/promises");
                await writeFile(temp, "", { mode: 0o600, signal });
            }
            signal?.throwIfAborted();
            await rename(temp, filename);
        }
        finally {
            await rm(tempDir, { recursive: true, force: true });
        }
    }
}

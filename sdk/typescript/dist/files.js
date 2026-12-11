import { machine } from "./index.js";
import { PlatformError, UnknownWriteError } from "./errors.js";
import { query } from "./streaming.js";
function encodePath(path) {
    return btoa(Array.from(path, byte => String.fromCharCode(byte)).join(""));
}
export function decodeFilePath(path) {
    return Uint8Array.from(atob(path), char => char.charCodeAt(0));
}
function pathFields(path, field = "path") {
    return typeof path === "string" ? { [field]: path } : { [field + "_bytes"]: encodePath(path) };
}
function viewFields({ view, viewId, snapshotId, snapshotName }) {
    return {
        ...(view ? { view } : {}),
        ...(viewId ? { view_id: viewId } : {}),
        ...(snapshotId ? { snapshot_id: snapshotId } : {}),
        ...(snapshotName ? { snapshot_name: snapshotName } : {}),
    };
}
function base(id) { return machine(id) + "/files/v2"; }
/** Typed v2 file operations. Older Guests retain the existing Client.files resource. */
export class FileSystemResource {
    client;
    constructor(client) {
        this.client = client;
    }
    capabilities(id, signal) {
        return this.client.get(base(id) + "/capabilities", signal);
    }
    list(id, path, options = {}) {
        return this.client.get(query(base(id) + "/list", {
            ...pathFields(path), ...viewFields(options), limit: String(options.limit ?? 100), cursor: options.cursor ?? "",
        }), options.signal);
    }
    stat(id, path, options = {}) {
        return this.client.get(query(base(id) + "/stat", {
            ...pathFields(path), ...viewFields(options), follow: String(options.follow ?? true),
        }), options.signal);
    }
    async exists(id, path, options = {}) {
        const result = await this.client.get(query(base(id) + "/exists", {
            ...pathFields(path), ...viewFields(options), follow: String(options.follow ?? true),
        }), options.signal);
        return result.exists;
    }
    realpath(id, path, options = {}) {
        return this.client.get(query(base(id) + "/realpath", {
            ...pathFields(path), ...viewFields(options),
        }), options.signal);
    }
    read(id, path, options = {}) {
        const range = {};
        if (options.offset !== undefined)
            range.offset = String(options.offset);
        if (options.length !== undefined)
            range.length = String(options.length);
        return this.client.response(query(base(id) + "/read", {
            ...pathFields(path), ...viewFields(options), ...range,
        }), { signal: options.signal });
    }
    download(id, path, options) {
        return this.read(id, path, options);
    }
    archive(id, path, options = {}) {
        return this.client.response(query(base(id) + "/archive", {
            ...pathFields(path), ...viewFields(options),
        }), { signal: options.signal });
    }
    write(id, path, body, options) {
        return this.sendBytes(id, "write", path, body, options);
    }
    upload(id, path, body, options) {
        return this.write(id, path, body, options);
    }
    uploadArchive(id, parent, body, options) {
        return this.sendBytes(id, "archive", parent, body, options);
    }
    mkdir(id, path, options) {
        return this.operate(id, "mkdir", path, options);
    }
    remove(id, path, options) {
        return this.operate(id, "remove", path, options);
    }
    copy(id, path, destination, options) {
        return this.operate(id, "copy", path, options, destination);
    }
    rename(id, path, destination, options) {
        return this.operate(id, "rename", path, options, destination);
    }
    transfer(id, transferId, signal) {
        return this.client.get(this.transferPath(id, transferId), signal);
    }
    async cancel(id, transferId, signal) {
        const intent = await this.client.intent(signal);
        const response = await this.client.response(this.transferPath(id, transferId), {
            method: "DELETE", headers: { "If-Control-Epoch": intent.epoch }, signal,
        });
        return response.json();
    }
    listHandoffs(id, options = {}) {
        const limit = options.limit ?? 20;
        return this.client.get("machines/" + encodeURIComponent(id) + "/handoffs?limit=" + encodeURIComponent(String(limit)), options.signal);
    }
    async planHandoff(id, options = {}) {
        const response = await this.client.response("machines/" + encodeURIComponent(id) + "/handoff/plan", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({
                remote_path: options.remotePath ?? "",
                local_name: options.localName ?? "",
                include_git: options.includeGit ?? true,
                all: options.all ?? false,
                excludes: options.excludes ?? [],
            }),
            signal: options.signal,
        });
        return response.json();
    }
    transferPath(id, transferId) {
        return base(id) + "/transfers/" + encodeURIComponent(transferId);
    }
    operate(id, operation, path, options = {}, destination) {
        const body = {
            operation, ...pathFields(path), ...(destination === undefined ? {} : pathFields(destination, "destination")),
            recursive: options.recursive ?? false,
            ...(destination === undefined ? {} : { overwrite: options.overwrite ?? "reject" }),
        };
        return this.client.mutate(base(id) + "/operations", body, options);
    }
    async sendBytes(id, kind, path, body, options) {
        const size = options.size ?? (body instanceof Blob ? body.size : undefined);
        if (size === undefined || !Number.isSafeInteger(size) || size < 0) {
            throw new RangeError("A valid size is required for streaming file uploads");
        }
        if (body instanceof Blob && body.size !== size)
            throw new RangeError("File size does not match the upload body");
        if (!/^[a-fA-F0-9]{64}$/.test(options.sha256))
            throw new TypeError("A SHA-256 hex digest is required");
        const intent = options.intent ?? await this.client.intent(options.signal);
        const endpoint = query(base(id) + "/" + kind, {
            ...pathFields(path), overwrite: options.overwrite ?? "reject",
            ...(kind === "write" ? { follow: String(options.follow ?? false) } : {}),
        });
        const headers = new Headers({
            "Content-Type": kind === "archive" ? "application/x-tar" : "application/octet-stream",
            "X-Content-SHA256": options.sha256.toLowerCase(), "X-File-Size": String(size),
            "If-Control-Epoch": intent.epoch, "Idempotency-Key": intent.key,
        });
        if (options.expectedSha256) {
            if (!/^[a-fA-F0-9]{64}$/.test(options.expectedSha256))
                throw new TypeError("A SHA-256 hex digest is required for expectedSha256");
            headers.set("X-Expected-SHA256", options.expectedSha256.toLowerCase());
        }
        if (options.desktopSession)
            headers.set("X-Desktop-Session", options.desktopSession);
        if (options.revision !== undefined)
            headers.set("If-Match", '"' + options.revision + '"');
        options.signal?.throwIfAborted();
        const init = { method: "PUT", body, headers, signal: options.signal };
        if (body instanceof ReadableStream)
            init.duplex = "half";
        try {
            return await (await this.client.response(endpoint, init)).json();
        }
        catch (cause) {
            if (cause instanceof PlatformError && cause.code !== "OUTCOME_UNKNOWN" && cause.effect !== "unknown")
                throw cause;
            throw new UnknownWriteError(intent, "PUT", endpoint, cause, options.revision);
        }
    }
}

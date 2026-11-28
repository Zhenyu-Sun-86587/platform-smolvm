// Shared TypeScript driver for both the browser/Node fixture and the live Node exercise.

const EPOCH = "fixture-epoch";

function check(value, message) {
  if (!value) throw new Error(message);
}

async function rejects(run, checkError) {
  try {
    await run();
  } catch (error) {
    checkError(error);
    return;
  }
  throw new Error("expected the client to reject");
}

export async function controlled(origin, variant) {
  const browser = variant === "ts-browser";
  const sdk = browser ? await import("../../sdk/typescript/dist/index.js") : await import("../../sdk/typescript/dist/node.js");
  const Client = browser ? sdk.BrowserClient : sdk.NodeClient;
  const client = new Client(origin, variant);
  try {
    const first = await client.machines.listPage({ limit: 1 });
    const second = await client.machines.listPage({ limit: 1, cursor: first.next_cursor });
    const machines = [...first.items, ...second.items];
    check(machines.map((item) => item.machine_id).join() === "first,second", "pagination lost a machine");
    check(!second.next_cursor, "last page should end pagination");
    const usage = await client.account.usage();
    check(usage.availability === "unavailable" && usage.scope === "worker" &&
      usage.issues.runtime.code === "WORKER_SCOPE_AMBIGUOUS" && usage.platform.active_access_holds === 0,
      "system usage lost scope or the unavailable reason");
    const capabilities = await client.credentialAccounts.capabilities("git", "github");
    check(capabilities.browser_login === "configuration_required" && capabilities.auth_types.join() === "personal_token",
      "credential capabilities did not preserve the unconfigured provider");
    const partial = await client.waitOperation("partial");
    check(partial.effect === "partial", "legacy wait lost the reported effect");
    await rejects(() => client.operations.waitSuccess("partial"), (error) => {
      check(error.operation?.effect === "partial" && error.operation?.operation_id === "partial",
        "success wait lost the original partial operation");
      check(error.code === "OPERATION_PARTIAL", "partial operation returned the wrong error code");
      check(error.operation.children.map((child) => child.machine_id).join() === "first,second",
        "success wait lost the child outcomes");
    });
    await rejects(() => client.operations.get("rejected"), (error) => {
      check(error.status === 409 && error.code === "OPERATION_IN_PROGRESS", "structured error lost status or code");
      check(error.requestId === "req_fixture" && error.operationId === "active", "structured error lost receipt IDs");
      check(error.effect === "none" && error.retry === "poll_operation", "structured error lost recovery information");
    });
    await rejects(() => client.operations.wait("pending", { timeoutMs: 100 }), (error) => {
      check(error.name === "WaitTimeoutError", "deadline failed with " + String(error));
    });
    const abort = new AbortController();
    const stopped = new Error("local observation cancelled");
    abort.abort(stopped);
    await rejects(() => client.operations.wait("pending", { signal: abort.signal }), (error) => {
      check(error === stopped, "local wait cancellation lost the abort reason");
    });
    const file = await client.files.read("first", "/fixture", { offset: 2, length: 3 });
    check(file.source === "live-stream" && new TextDecoder().decode(file.bytes) === "cde",
      "file offset or bound changed");
    const upload = await client.files.upload("first", "/fixture", new Blob(["test"]), {
      intent: { epoch: EPOCH, key: variant + "-upload" }, revision: 3,
    });
    check(upload.state === "uploaded" && upload.size === 4, "Blob upload failed");

    const events = [];
    for await (const event of client.followEvents({ reconnectDelayMs: 0 })) {
      events.push(event);
      if (events.length === 2) break;
    }
    check(events.map((event) => event.id).join() === [EPOCH + ":1", EPOCH + ":2"].join(),
      "SSE was lost, duplicated or out of order");
    check(events[1].data.state === "succeeded", "SSE lost the final update");

    const intent = { epoch: EPOCH, key: variant + "-original" };
    const spec = { name: "uncertain" };
    await rejects(() => client.machines.create(spec, { intent }), (error) => {
      check(error.effect === "unknown" && error.intent?.epoch === intent.epoch && error.intent?.key === intent.key,
        "unknown write lost its intent");
      check(error.method === "POST" && error.path.endsWith("machines"), "unknown write lost its method or path");
      check(error.operationId === "original-" + variant && error.retry === "poll_operation",
        "unknown write lost the original Operation from the acceptance headers");
    });
    const original = await client.machines.create(spec, { intent });
    check(original.operation_id === "original-" + variant, "same-key replay lost the original operation");
  } finally {
    await client.close();
  }
}

async function live(spec) {
  const { NodeClient } = await import("../../sdk/typescript/dist/node.js");
  const { mkdtemp, readFile, rm, writeFile } = await import("node:fs/promises");
  const { tmpdir } = await import("node:os");
  const { join } = await import("node:path");
  const client = new NodeClient(process.env.SANDBOX_URL, process.env.SANDBOX_TOKEN);
  const intent = (key) => ({ epoch: process.env.M04A_EPOCH, key: "m04a-ts-" + key });
  const options = (machine, key) => ({
    intent: intent(key), revision: machine.revision, generation: machine.binding_generation,
  });
  const complete = (accepted) => client.operations.waitSuccess(accepted.operation_id, { timeoutMs: 120_000 });
  const file = "/tmp/m04a-ts-file";
  const marker = "m04a-ts-bytes";
  const directory = await mkdtemp(join(tmpdir(), "m04a-node-"));
  try {
    const create = await client.machines.create(spec, { intent: intent("create") });
    const machine = (await complete(create)).machine_id;
    let view = await client.machines.get(machine);
    const usage = await client.machines.usage(machine);
    check(usage.scope && usage.source && usage.platform, "machine usage lost its observation scope");
    const placement = await client.regions.list();
    check(Array.isArray(placement.route_domains) && "default_zone" in placement, "region placement is incomplete");
    const trust = await client.environment.hostBoundTrust(machine);
    check(trust.status === "not_configured", "host-bound trust did not report the fixture state");
    const ingress = await client.ingress.get(machine);
    check(ingress.settings.https_mode === "auto" && !ingress.bot_protection_available,
      "ingress did not report installation capabilities");
    const source = join(directory, "source");
    const target = join(directory, "download");
    await writeFile(source, marker, { mode: 0o600 });
    const upload = await client.uploadFromPath(machine, file, source, options(view, "file"));
    check(upload.state === "uploaded", "missing the file receipt");
    check((await client.fs.stat(machine, file)).size === marker.length, "file v2 metadata differed");
    await client.downloadToPath(machine, file, target);
    check(await readFile(target, "utf8") === marker, "live file download to path failed");
    const bytes = await client.files.read(machine, file, { offset: 5, length: 2 });
    check(new TextDecoder().decode(bytes.bytes) === "ts", "live file offset failed");

    view = await client.machines.get(machine);
    const started = await client.execs.start(machine, { argv: ["/bin/cat", file] }, options(view, "exec"));
    await client.execs.wait(started.exec_id, { timeoutMs: 30_000 });
    const output = await client.execs.readOutput(started.exec_id);
    check(output.done && output.exit_code === 0, "Exec did not cleanly exit");
    check(Buffer.concat(output.output.map((chunk) => chunk.bytes)).toString() === marker, "Exec bytes differed");

    const metaDeadline = Date.now() + 30000;
    do {
      view = await client.machines.get(machine);
      if (view.task_metadata_status === "complete") break;
      await new Promise((resolve) => setTimeout(resolve, 200));
    } while (Date.now() < metaDeadline);
    const task = await client.tasks.start(machine, { argv: ["/bin/cat", file] }, options(view, "task"));
    const taskID = (await complete(task)).result.task_id;
    const result = await client.tasks.wait(taskID, { timeoutMs: 30_000 });
    check(result.state === "succeeded", "Task did not succeed: " + JSON.stringify(result));
    const taskOutput = await client.tasks.readOutput(taskID);
    check(new TextDecoder().decode(taskOutput.bytes) === marker, "Task bytes differed");

    view = await client.machines.get(machine);
    const stop = await client.machines.power(machine, "stop", options(view, "stop"));
    await complete(stop);
    view = await client.machines.get(machine);
    const remove = await client.machines.delete(machine, options(view, "delete"));
    await complete(remove);
    console.log(JSON.stringify({ client: "ts-node", machine, create: create.operation_id,
      task: taskID, taskOperation: task.operation_id, exec: started.exec_id,
      upload: upload.upload_id, stop: stop.operation_id, delete: remove.operation_id }));
  } finally {
    await client.close();
    await rm(directory, { force: true, recursive: true });
  }
}

if (typeof window === "undefined" && typeof process !== "undefined") {
  const [mode, argument] = process.argv.slice(2);
  if (mode === "live") {
    await live(JSON.parse(argument));
  } else if (mode === "controlled") {
    await controlled(argument, "ts-node");
    console.log("TypeScript Node loopback contract passed");
  }
}

import assert from 'node:assert/strict';
import { once } from 'node:events';
import { mkdtemp, mkdir, rm } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { setTimeout as delay } from 'node:timers/promises';
import { ClaudeBridge } from './bridge.mjs';

const nativeFixture = process.env.SANDBOX_CLAUDE_NATIVE_TEST === '1';

function sendMessage(response, request, content, stopReason = 'end_turn') {
  response.writeHead(200, { 'content-type': 'text/event-stream' });
  const emit = (type, fields) => response.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...fields })}\n\n`);
  emit('message_start', { message: {
    id: `msg_fixture_${request.count}`, type: 'message', role: 'assistant', model: request.body.model, content: [],
    stop_reason: null, stop_sequence: null, usage: { input_tokens: 11, output_tokens: 1 },
  } });
  const isTool = content.type === 'tool_use';
  emit('content_block_start', { index: 0, content_block: isTool ? { ...content, input: {} } : { ...content, text: '' } });
  emit('content_block_delta', { index: 0, delta: isTool
    ? { type: 'input_json_delta', partial_json: JSON.stringify(content.input) }
    : { type: 'text_delta', text: content.text } });
  if (stopReason === 'held') return;
  emit('content_block_stop', { index: 0 });
  emit('message_delta', { delta: { stop_reason: stopReason, stop_sequence: null }, usage: { output_tokens: 7 } });
  emit('message_stop', {});
  response.end();
}

test('official Claude root init, streamed permission, resume, interrupt and exact fork against loopback',
  { skip: !nativeFixture, timeout: 30_000 }, async (t) => {
    const sandbox = await mkdtemp(join(tmpdir(), 'claude-native-test-'));
    const cwd = join(sandbox, 'workspace');
    await mkdir(cwd);
    // This opt-in fixture expects its whole process to be in an isolated network
    // namespace. It uses a dummy credential and an in-process loopback server.
    assert.equal(process.getuid(), 0);
    const requests = [];
    const server = createServer(async (incoming, response) => {
      const chunks = [];
      for await (const chunk of incoming) chunks.push(chunk);
      const payload = Buffer.concat(chunks).toString();
      if (!incoming.url.startsWith('/v1/messages')) {
        response.writeHead(404, { 'content-type': 'application/json' });
        response.end('{"error":{"type":"not_found_error","message":"Fixture supports /v1/messages"}}');
        return;
      }
      const body = JSON.parse(payload);
      const entry = { count: requests.length + 1, body };
      requests.push(entry);
      const lastUser = body.messages.findLast((message) => message.role === 'user');
      const prompt = JSON.stringify(lastUser);
      if (prompt.includes('start-bash')) {
        sendMessage(response, entry, { type: 'tool_use', id: 'toolu_fixture_bash', name: 'Bash',
          input: { command: 'printf managed-claude-fixture', description: 'Print a short fixture marker' } }, 'tool_use');
      } else if (prompt.includes('interrupt-this-prompt')) {
        sendMessage(response, entry, { type: 'text', text: 'waiting-fixture' }, 'held');
      } else if (prompt.includes('toolu_fixture_bash')) {
        sendMessage(response, entry, { type: 'text', text: 'tool-result-fixture' });
      } else {
        sendMessage(response, entry, { type: 'text', text: `text-fixture-${requests.length}` });
      }
    });
    server.listen(0, '127.0.0.1');
    await once(server, 'listening');
    const bridgeEnv = {
      ANTHROPIC_API_KEY: 'sandbox-fixture-credential',
      ANTHROPIC_BASE_URL: `http://127.0.0.1:${server.address().port}`,
      CLAUDE_CONFIG_DIR: join(sandbox, 'claude'),
      CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: '1', DISABLE_TELEMETRY: '1', DISABLE_ERROR_REPORTING: '1',
    };
    for (const [key, value] of Object.entries(bridgeEnv)) process.env[key] = value;
    const events = [];
    const resultFrames = [];
    const makeBridge = () => {
      const bridge = new ClaudeBridge(({ event }) => events.push(event));
      const handle = bridge.handleMessage.bind(bridge);
      bridge.handleMessage = (message) => {
        if (message.type === 'result') resultFrames.push({
          subtype: message.subtype, aborted: message.terminal_reason, hasPromptID: Boolean(message.user_message_uuid),
        });
        return handle(message);
      };
      t.after(() => bridge.close());
      return bridge;
    };
    t.after(async () => {
      server.closeAllConnections();
      await new Promise((resolve) => server.close(resolve));
      await rm(sandbox, { recursive: true, force: true });
    });
    const wait = async (predicate) => {
      for (let i = 0; i < 400; i++) {
        const found = events.find(predicate);
        if (found) return found;
        await delay(25);
      }
      assert.fail(`Expected fixture event; observed ${JSON.stringify(events)} after ${requests.length} requests`);
    };
    const parent = makeBridge();
    const info = await parent.initialize({ cwd });
    assert.equal(info.descriptor.available, true);
    assert.equal(info.descriptor.installed_version, '0.3.332');
    assert.equal(info.descriptor.auth_state, 'credential_configured');
    assert.ok(info.descriptor.models.length);
    assert.equal(requests.length, 0);
    await parent.start({ turn_id: 'first', input: 'stream-first-prompt' });
    const first = await wait((event) => event.type === 'turn.finished' && event.turn_id === 'first');
    assert.equal(first.finish_reason, 'done');
    assert.ok(first.boundary_id);
    assert.ok(events.some((event) => event.type === 'usage' && event.turn_usage && event.payload.input_tokens > 0));
    assert.ok(events.some((event) => event.type === 'message.delta' && event.text.includes('text-fixture')));
    await parent.start({ turn_id: 'tool', input: 'start-bash' });
    const permission = await wait((event) => event.type === 'provider.blocked' && event.turn_id === 'tool');
    assert.equal(permission.payload.method, 'Bash');
    await parent.steer({ turn_id: 'tool', message_id: 'fixture-steer', input: 'inserted-in-flight' });
    assert.ok(!events.find((event) => event.type === 'message.joined'));
    parent.respond({ request_id: permission.request_id, response: { decision: 'deny' } });
    const toolResult = await wait((event) => event.type === 'turn.finished' && event.turn_id === 'tool');
    assert.equal(toolResult.finish_reason, 'done');
    assert.ok(toolResult.boundary_id);
    const joined = events.find((event) => event.type === 'message.joined');
    assert.equal(joined.turn_id, 'tool');
    assert.equal(joined.item_id, 'fixture-steer');
    assert.ok(events.indexOf(joined) < events.indexOf(toolResult));
    assert.ok(requests.some(({ body }) => JSON.stringify(body.messages).includes('inserted-in-flight')));

    assert.ok(events.some((event) => event.type === 'tool.started' && event.item_id === 'toolu_fixture_bash'));
    assert.ok(events.some((event) => event.type === 'tool.finished' && event.item_id === 'toolu_fixture_bash' && event.payload.status === 'failed'));
    const beforeLimit = requests.length;
    await parent.start({ turn_id: 'limited', input: 'start-bash with limit', max_steps: 1 });
    const limitedPermission = await wait((event) => event.type === 'provider.blocked' && event.turn_id === 'limited');
    parent.respond({ request_id: limitedPermission.request_id, response: { decision: 'deny' } });
    const limited = await wait((event) => event.type === 'turn.finished' && event.turn_id === 'limited');
    assert.equal(limited.finish_reason, 'max_steps');
    assert.equal(requests.length - beforeLimit, 1, 'Claude made another model request after its limit');
    assert.equal(limited.provider_session_id, info.provider_session_id);
    await parent.start({ turn_id: 'after-limit', input: 'after-limited-tool' });
    const continued = await wait((event) => event.type === 'turn.finished' && event.turn_id === 'after-limit');
    assert.equal(continued.finish_reason, 'done');
    assert.equal(continued.provider_session_id, info.provider_session_id);
    const continuedContext = JSON.stringify(requests.at(-1).body.messages);
    assert.match(continuedContext, /stream-first-prompt/);
    assert.match(continuedContext, /start-bash with limit/);
    await parent.start({ turn_id: 'interrupted', input: 'interrupt-this-prompt' });
    await wait((event) => event.type === 'message.delta' && event.turn_id === 'interrupted');
    await assert.rejects(parent.steer({ turn_id: 'interrupted', message_id: 'fallback', input: 'streaming fallback' }),
      { code: 'NO_STEERING_WINDOW' });
    await parent.interrupt({ turn_id: 'interrupted' });
    const cancelled = await wait((event) => event.type === 'turn.finished' && event.turn_id === 'interrupted');
    assert.equal(cancelled.finish_reason, 'interrupted');
    assert.equal(cancelled.boundary_id, undefined);
    parent.close();

    const resumed = makeBridge();
    await resumed.initialize({ cwd, provider_session_id: info.provider_session_id, model: info.model });
    await resumed.start({ turn_id: 'resumed', input: 'resume-followup' });
    assert.equal((await wait((event) => event.type === 'turn.finished' && event.turn_id === 'resumed')).finish_reason, 'done');
    assert.ok(requests.some(({ body }) => JSON.stringify(body.messages).includes('resume-followup') &&
      JSON.stringify(body.messages).includes('stream-first-prompt')));
    resumed.close();

    const child = makeBridge();
    const branched = await child.initialize({ cwd, model: info.model, boundary: {
      provider_session_id: info.provider_session_id, provider_turn_id: first.boundary_id,
    } });
    assert.notEqual(branched.provider_session_id, info.provider_session_id);
    assert.notEqual(branched.boundary_id, first.boundary_id);
    await child.start({ turn_id: 'child', input: 'branched-followup' });
    assert.equal((await wait((event) => event.type === 'turn.finished' && event.turn_id === 'child')).finish_reason, 'done');
    const branchedInput = JSON.stringify(requests.find(({ body }) => JSON.stringify(body.messages).includes('branched-followup'))?.body.messages);
    assert.match(branchedInput, /stream-first-prompt/);
    assert.doesNotMatch(branchedInput, /start-bash|interrupt-this-prompt|resume-followup/);
    child.close();
    assert.deepEqual(resultFrames.map((result) => result.hasPromptID), [true, true, true, true, true, true, true], JSON.stringify(resultFrames));
  });

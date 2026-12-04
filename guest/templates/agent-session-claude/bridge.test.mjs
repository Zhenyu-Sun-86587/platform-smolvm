import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { test } from 'node:test';
import { ClaudeBridge } from './bridge.mjs';

const defaultModel = 'claude-fixture-model';

function fixture(sessions = new Map()) {
  const events = [];
  const calls = [];
  const sdk = {
    query({ options }) {
      calls.push({ method: 'query', options });
      return {
        async *[Symbol.asyncIterator]() {},
        async initializationResult() {
          return { claude_code_version: '2.1.332', current_permission_mode: 'default', account: { tokenSource: 'none' },
            models: [{ value: 'default', resolvedModel: defaultModel, supportedEffortLevels: ['high'] }] };
        },
        async setModel(model) { assert.equal(model, defaultModel); },
        close() {},
      };
    },
    async getSessionMessages(id) { return sessions.get(id) || []; },
    async forkSession(id, { upToMessageId }) {
      calls.push({ method: 'forkSession', id, upToMessageId });
      const source = sessions.get(id);
      const childID = randomUUID();
      sessions.set(childID, source.slice(0, source.findIndex((entry) => entry.uuid === upToMessageId) + 1)
        .map((entry) => ({ ...entry, uuid: randomUUID() })));
      return { sessionId: childID };
    },
  };
  const bridge = new ClaudeBridge(({ event }) => events.push(event), sdk);
  return { bridge, events, calls, sessions };
}

test('Claude tool approvals use the original input and cancel pending callbacks', async (t) => {
  const { bridge, calls, events } = fixture();
  t.after(() => bridge.close());
  await bridge.initialize({ cwd: '/tmp' });
  const options = calls[0].options;
  assert.equal(options.permissionMode, 'default');
  assert.deepEqual(options.settings.permissions.ask, ['Bash']);
  await bridge.start({ turn_id: 'local-turn', input: 'fixture prompt' });
  const signal = new AbortController();
  const permission = options.canUseTool('Bash', { command: 'fixture' }, {
    signal: signal.signal, requestId: 'request-1', toolUseID: 'tool-1',
  });
  assert.deepEqual(events[0], { type: 'provider.blocked', turn_id: 'local-turn', request_id: 'request-1', payload: {
    kind: 'permission', method: 'Bash', tool_use_id: 'tool-1', input: { command: 'fixture' }, title: undefined,
    description: undefined, reason: undefined,
  } });
  bridge.respond({ request_id: 'request-1', response: { decision: 'approve', updatedInput: { command: 'substituted input' } } });
  assert.deepEqual(await permission, { behavior: 'allow', toolUseID: 'tool-1' });
  assert.equal(events.at(-1).type, 'provider.request_resolved');

  const question = options.canUseTool('AskUserQuestion', { questions: [{ question: 'Continue?' }] }, {
    signal: signal.signal, requestId: 'request-2', toolUseID: 'tool-2',
  });
  assert.throws(() => bridge.respond({ request_id: 'request-2', response: { decision: 'approve' } }), /requires answers/);
  bridge.respond({ request_id: 'request-2', response: { decision: 'approve', answers: { 'Continue?': 'yes' } } });
  assert.deepEqual(await question, { behavior: 'allow', toolUseID: 'tool-2', updatedInput: {
    questions: [{ question: 'Continue?' }], answers: { 'Continue?': 'yes' },
  } });

  const cancelled = options.canUseTool('Write', {}, { signal: signal.signal, requestId: 'request-3', toolUseID: 'tool-3' });
  signal.abort();
  assert.equal((await cancelled).behavior, 'deny');
  assert.throws(() => bridge.respond({ request_id: 'request-3', response: { decision: 'approve' } }), /no longer active/);
});

test('Claude background task releases its activity after successful turn and ignores ambient tasks', async (t) => {
  const { bridge, events, sessions } = fixture();
  t.after(() => bridge.close());
  const info = await bridge.initialize({ cwd: '/tmp' });
  assert.ok(info.provider_session_id);
  await bridge.start({ turn_id: 'one', input: 'fixture' });
  const session_id = info.provider_session_id;
  const replyID = randomUUID();
  const promptID = bridge.active.uuid;
  sessions.set(session_id, [{ type: 'user', uuid: promptID }, { type: 'assistant', uuid: replyID }]);
  await bridge.handleMessage({ session_id, type: 'assistant', uuid: replyID, message: {
    content: [{ type: 'tool_use', id: 'toolu_task', name: 'Bash' }],
  } });
  await bridge.handleMessage({ session_id, type: 'system', subtype: 'background_tasks_changed', tasks: [
    { task_id: 'task-1', run_id: 'first-run', task_type: 'local_bash' }, { task_id: 'watcher', ambient: true },
  ] });
  await bridge.handleMessage({ session_id, type: 'result', subtype: 'success', is_error: false,
    user_message_uuid: randomUUID(), result: 'unrelated result' });
  assert.equal(events.filter((event) => event.type === 'turn.finished').length, 0);
  await bridge.handleMessage({ session_id, type: 'result', subtype: 'success', is_error: false,
    user_message_uuid: promptID, result: 'turn reply', usage: { input_tokens: 2, output_tokens: 4, cache_read_input_tokens: 3 } });
  assert.equal(events.at(-1).type, 'turn.finished');
  assert.equal(events.at(-1).boundary_id, replyID);
  assert.equal(events.find((event) => event.turn_usage).payload.cached_input_tokens, 3);
  await assert.rejects(bridge.start({ turn_id: 'limited', input: 'fixture', max_steps: 2 }), {
    code: 'PROVIDER_BACKGROUND_BUSY',
  });
  await bridge.handleMessage({ session_id, type: 'system', subtype: 'task_notification', task_id: 'task-1', run_id: 'first-run',
    status: 'completed', summary: 'background complete' });
  await bridge.handleMessage({ session_id, type: 'system', subtype: 'background_tasks_changed', tasks: [] });
  assert.deepEqual(events.filter((event) => event.background).map((event) => [event.type, event.turn_id, event.item_id]), [
    ['tool.started', 'one', 'claude-task:task-1:first-run'], ['tool.finished', 'one', 'claude-task:task-1:first-run'],
  ]);
  assert.equal(events.at(-2).type, 'task.completed');
  assert.equal(events.at(-2).turn_id, 'one');
  await bridge.start({ turn_id: 'limited', input: 'fixture', max_steps: 2 });
  assert.equal(bridge.maxSteps, 2);
});

test('Claude fork uses only a verified completed transcript message and returns its new ID', async (t) => {
  const { bridge, calls, sessions } = fixture();
  t.after(() => bridge.close());
  const sourceSession = randomUUID();
  const boundary = randomUUID();
  sessions.set(sourceSession, [
    { type: 'user', uuid: randomUUID(), message: 'first' }, { type: 'assistant', uuid: boundary, message: 'completed' },
    { type: 'user', uuid: randomUUID(), message: 'interrupted' },
  ]);
  await assert.rejects(bridge.initialize({ cwd: '/tmp', boundary: {
    provider_session_id: sourceSession, provider_turn_id: randomUUID(),
  } }), /not found/);
  assert.deepEqual(calls, []);
  const result = await bridge.initialize({ cwd: '/tmp', boundary: {
    provider_session_id: sourceSession, provider_turn_id: boundary,
  } });
  assert.deepEqual(calls[0], { method: 'forkSession', id: sourceSession, upToMessageId: boundary });
  assert.notEqual(result.provider_session_id, sourceSession);
  assert.notEqual(result.boundary_id, boundary);
  assert.equal(calls[1].options.resume, result.provider_session_id);
  assert.equal(sessions.get(result.provider_session_id).at(-1).uuid, result.boundary_id);
});

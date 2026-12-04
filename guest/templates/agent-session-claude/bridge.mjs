import { randomUUID } from 'node:crypto';
import { mkdir, readFile } from 'node:fs/promises';
import { isAbsolute } from 'node:path';
import { createInterface } from 'node:readline';
import { setTimeout as delay } from 'node:timers/promises';
import { isDeepStrictEqual } from 'node:util';
import * as officialSDK from '@anthropic-ai/claude-agent-sdk';

const sdkRelease = '0.3.332';
const cliRelease = '2.1.332';
const sdkManifest = new URL('./node_modules/@anthropic-ai/claude-agent-sdk/package.json', import.meta.url);
const uuid = /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/i;
const maximumText = 128 * 1024;

class BridgeError extends Error {
  constructor(code, message) {
    super(message);
    this.code = code;
  }
}

// One managed turn is allowed at a time. Keep streaming input open while idle
// so the SDK can deliver tasks and tool results that outlive that turn.
function promptStream() {
  let waiting;
  let queued;
  let ended = false;
  return {
    async *[Symbol.asyncIterator]() {
      while (!ended) {
        if (!queued) await new Promise((resolve) => { waiting = resolve; });
        if (ended) break;
        if (!queued) continue;
        const item = queued;
        queued = undefined;
        try {
          yield item.prompt;
          item.dispatched(true);
        } finally {
          // A disposed query can stop consuming this iteration at the yield.
          item.dispatched(false);
        }
      }
    },
    push(prompt) {
      return new Promise((dispatched) => {
        queued = { prompt, dispatched };
        waiting?.();
      });
    },
    withdraw(id) {
      if (queued?.prompt.uuid !== id) return false;
      queued.dispatched(false);
      queued = undefined;
      return true;
    },
    close() {
      ended = true;
      queued?.dispatched(false);
      waiting?.();
    },
  };
}

function modelCatalogue(rows) {
  const models = new Map();
  for (const row of rows) {
    if (!row.resolvedModel && row.value === 'default') continue;
    const id = row.resolvedModel || row.value;
    const model = models.get(id) || { id, efforts: [], default: false };
    model.efforts = [...new Set([...model.efforts, ...(row.supportedEffortLevels || [])])];
    model.default ||= row.value === 'default';
    models.set(id, model);
  }
  return [...models.values()];
}

function authentication(account) {
  if (account?.apiKeySource || process.env.ANTHROPIC_API_KEY || process.env.ANTHROPIC_AUTH_TOKEN) {
    return 'credential_configured';
  }
  if (account?.apiProvider && account.apiProvider !== 'firstParty') return 'provider_configuration';
  if (account?.tokenSource && account.tokenSource !== 'none') return 'guest_login';
  return 'auth_required';
}

function finishReason(message, interrupted) {
  if (interrupted || ['aborted_streaming', 'aborted_tools'].includes(message.terminal_reason)) return 'interrupted';
  if (message.subtype === 'error_max_turns') return 'max_steps';
  if (message.stop_reason === 'max_tokens') return 'max_tokens';
  if (message.stop_reason === 'refusal') return 'refused';
  if (message.subtype !== 'success' || message.is_error) return 'failed';
  return 'done';
}

function toolSummary(input) {
  const value = JSON.stringify(input);
  return value?.length <= 16384 ? input : { truncated: true };
}

export class ClaudeBridge {
  constructor(send, sdk = officialSDK) {
    this.send = send;
    this.sdk = sdk;
    this.maxSteps = 0;
    this.tools = new Map();
    this.backgroundTasks = new Map();
    this.permissions = new Map();
  }

  async initialize({ cwd, provider_session_id: saved, boundary, instructions, model, effort, probe, max_steps = 0 }) {
    const { version } = JSON.parse(await readFile(sdkManifest, 'utf8'));
    if (version !== sdkRelease) throw new BridgeError('CAPABILITY_UNSUPPORTED', 'Claude Agent SDK release differs from the supported version');
    this.cwd = cwd;
    this.instructions = instructions;
    this.effort = effort;
    const profile = process.env.CLAUDE_CONFIG_DIR;
    if (profile) {
      if (!isAbsolute(profile)) throw new BridgeError('INVALID_REQUEST', 'Claude config directory must be absolute');
      await mkdir(profile, { recursive: true, mode: 0o700 });
    }
    if (saved && !uuid.test(saved)) throw new BridgeError('INVALID_REQUEST', 'saved Claude session identity is invalid');
    let branch;
    if (!saved && boundary) branch = await this.fork(boundary);
    this.sessionID = branch?.sessionID || saved || randomUUID();
    const resume = branch || (saved && (await this.messages(saved)).length > 0);
    const next = await this.createQuery(resume, max_steps, probe);
    this.useQuery(next, max_steps);
    const { init } = next;
    const models = modelCatalogue(init.models);
    const wanted = init.models.find((row) => row.value === (model || 'default'));
    const selected = models.find((entry) => entry.id === (wanted?.resolvedModel || wanted?.value || model));
    if (!probe) {
      if (!selected) throw new BridgeError('INVALID_REQUEST', 'Claude model is not in the installed model catalogue');
      if (effort && !selected.efforts.includes(effort)) throw new BridgeError('INVALID_REQUEST', 'Claude model does not support the requested reasoning effort');
      this.model = selected.id;
      await this.query.setModel(this.model);
      this.observe(this.query);
    }
    return {
      descriptor: {
        harness: 'claude', installed_version: sdkRelease, protocol_revision: `agent-sdk / Claude Code ${cliRelease}`,
        models, auth_modes: ['api_key', 'guest_login', 'provider_configuration'], auth_state: authentication(init.account),
        mid_turn_input: true, fork_boundary_capability: true, root_permission_mode: 'default_with_permission_callback',
        available: true,
      },
      provider_session_id: this.sessionID,
      model: selected?.id,
      effort,
      boundary_id: branch?.boundaryID,
      max_steps_supported: true,
    };
  }

  async createQuery(resume, maxSteps, probe) {
    const prompts = promptStream();
    const abort = new AbortController();
    const query = this.sdk.query({
      prompt: prompts,
      options: {
        cwd: this.cwd,
        ...(resume ? { resume: this.sessionID } : { sessionId: this.sessionID }),
        ...(this.instructions ? { systemPrompt: { type: 'preset', preset: 'claude_code', append: this.instructions } } : {}),
        ...(this.effort ? { effort: this.effort } : {}),
        ...(maxSteps > 0 ? { maxTurns: maxSteps } : {}),
        permissionMode: 'default',
        settings: { permissions: { ask: ['Bash'] } },
        canUseTool: (name, input, options) => this.permission(name, input, options),
        settingSources: [],
        strictMcpConfig: true,
        includePartialMessages: true,
        abortController: abort,
        persistSession: !probe,
      },
    });
    try {
      const init = await query.initializationResult();
      if (init.claude_code_version !== cliRelease || init.current_permission_mode !== 'default') {
        throw new BridgeError('CAPABILITY_UNSUPPORTED', 'Claude Code version or permission mode differs from the supported configuration');
      }
      if (this.model) await query.setModel(this.model);
      return { query, prompts, abort, init };
    } catch (error) {
      prompts.close();
      abort.abort();
      query.close();
      throw error;
    }
  }

  useQuery(next, maxSteps) {
    const prior = { query: this.query, prompts: this.prompts, abort: this.abort };
    this.query = next.query;
    this.prompts = next.prompts;
    this.abort = next.abort;
    this.maxSteps = maxSteps;
    prior.prompts?.close();
    prior.abort?.abort();
    prior.query?.close();
  }

  async messages(id) {
    return this.sdk.getSessionMessages(id, { dir: this.cwd });
  }

  async fork({ provider_session_id: parent, provider_turn_id: boundary }) {
    if (!uuid.test(parent) || !uuid.test(boundary)) {
      throw new BridgeError('CAPABILITY_UNSUPPORTED', 'Claude fork requires a completed SDK transcript message');
    }
    const source = await this.messages(parent);
    const at = source.findIndex((entry) => entry.uuid === boundary);
    if (at < 0) throw new BridgeError('CAPABILITY_UNSUPPORTED', 'completed Claude transcript message was not found');
    const { sessionId } = await this.sdk.forkSession(parent, { dir: this.cwd, upToMessageId: boundary });
    if (!uuid.test(sessionId) || sessionId === parent) throw new Error('Invalid fork session identity');
    const child = await this.messages(sessionId);
    if (child.length !== at + 1 || !child.every((entry, index) =>
      entry.type === source[index].type && isDeepStrictEqual(entry.message, source[index].message))) {
      throw new BridgeError('CAPABILITY_UNSUPPORTED', 'Claude fork transcript differs from the completed source boundary');
    }
    const boundaryID = child.at(-1)?.uuid;
    if (!uuid.test(boundaryID)) throw new Error('Invalid fork message identity');
    return { sessionID: sessionId, boundaryID };
  }

  async start({ turn_id, input, max_steps = 0 }) {
    if (!this.query || this.closed || this.active) throw new BridgeError('CONFLICT', 'Claude is not ready for a new turn');
    if (max_steps !== this.maxSteps) {
      // The native CLI fixes maxTurns for the life of the query. Resume the same
      // transcript before switching it, and keep running background work alive.
      if (this.backgroundTasks.size) throw new BridgeError('PROVIDER_BACKGROUND_BUSY', 'Wait for Claude background tasks before changing the step limit');
      let transcript;
      for (const pause of [0, 25, 50, 100, 200, 400]) {
        if (pause) await delay(pause);
        transcript = await this.messages(this.sessionID);
        if (!this.lastPrompt || transcript.some((entry) => entry.uuid === this.lastPrompt)) break;
      }
      if (this.lastPrompt && !transcript.some((entry) => entry.uuid === this.lastPrompt)) {
        throw new BridgeError('SESSION_UNAVAILABLE', 'The Claude turn has not been saved for resuming with a new step limit');
      }
      const next = await this.createQuery(transcript.length > 0, max_steps, false);
      this.useQuery(next, max_steps);
      this.observe(this.query);
    }
    this.active = { id: turn_id, uuid: randomUUID(), boundary: '' };
    this.prompts.push({ type: 'user', message: { role: 'user', content: input }, uuid: this.active.uuid,
      session_id: this.sessionID, parent_tool_use_id: null, client_composed: true });
    return { turn_id };
  }

  async steer({ turn_id, message_id, input }) {
    const active = this.active;
    if (!active || active.id !== turn_id || active.steering ||
        ![...this.permissions.values()].some((request) => request.turnID === turn_id)) {
      throw new BridgeError('NO_STEERING_WINDOW', 'Claude can take current-turn input while a tool request is paused');
    }
    const id = randomUUID();
    active.steering = { id, messageID: message_id };
    // "now" interrupts the existing query. "next" at a held tool boundary
    // lets the native CLI merge this UUID into the same model turn.
    const dispatched = await this.prompts.push({ type: 'user', message: { role: 'user', content: input },
      uuid: id, priority: 'next', session_id: this.sessionID, parent_tool_use_id: null, client_composed: true });
    if (!dispatched) throw new BridgeError('OUTCOME_UNKNOWN', 'The Claude steering receipt could not be confirmed');
    return {};
  }

  async interrupt({ turn_id }) {
    if (!this.active || this.active.id !== turn_id) throw new BridgeError('NOT_FOUND', 'Claude turn is no longer active');
    const active = this.active;
    if (this.prompts.withdraw(active.uuid)) {
      this.complete(active, 'interrupted');
      return {};
    }
    active.interrupted = true;
    try {
      const receipt = await this.query.interrupt();
      if (this.active === active && receipt?.still_queued?.includes(active.uuid)) {
        this.complete(active, 'interrupted');
        this.close();
        setImmediate(() => this.onDisconnect?.());
      }
    } catch (err) {
      active.interrupted = false;
      throw err;
    }
    return {};
  }

  permission(name, input, { signal, requestId, toolUseID, title, description, decisionReason }) {
    if (this.closed || signal.aborted || !requestId || this.permissions.has(requestId)) {
      return { behavior: 'deny', message: 'Managed permission request is unavailable.' };
    }
    const turnID = this.active?.id || '';
    return new Promise((resolve) => {
      const finish = (decision) => {
        if (!this.permissions.delete(requestId)) return;
        signal.removeEventListener('abort', cancel);
        this.event('provider.request_resolved', { turn_id: turnID, request_id: requestId });
        resolve(decision);
      };
      const cancel = () => finish({ behavior: 'deny', message: 'Managed permission request was cancelled.' });
      this.permissions.set(requestId, { finish, cancel, input, name, toolUseID, turnID });
      signal.addEventListener('abort', cancel, { once: true });
      this.event('provider.blocked', { turn_id: turnID, request_id: requestId, payload: {
        kind: name === 'AskUserQuestion' ? 'question' : 'permission', method: name, tool_use_id: toolUseID,
        title, description, reason: decisionReason, input: toolSummary(input),
      } });
    });
  }

  respond({ request_id, response }) {
    const pending = this.permissions.get(request_id);
    if (!pending) throw new BridgeError('NOT_FOUND', 'Claude permission request is no longer active');
    if (!['approve', 'deny'].includes(response?.decision)) {
      throw new BridgeError('INVALID_REQUEST', 'Claude permission response requires decision approve or deny');
    }
    const { decision, answers } = response;
    const question = pending.name === 'AskUserQuestion';
    if (decision === 'approve' && question && (!answers || Array.isArray(answers) || typeof answers !== 'object' ||
      Object.keys(answers).length === 0 || !Object.values(answers).every((value) => typeof value === 'string'))) {
      throw new BridgeError('INVALID_REQUEST', 'Claude question approval requires answers keyed by question');
    }
    pending.finish(decision === 'deny'
      ? { behavior: 'deny', message: 'Denied by the managed session user.', toolUseID: pending.toolUseID }
      : { behavior: 'allow', toolUseID: pending.toolUseID, ...(question ? { updatedInput: { ...pending.input, answers } } : {}) });
    return {};
  }

  async observe(query) {
    try {
      for await (const message of query) {
        if (query !== this.query) return;
        await this.handleMessage(message);
      }
    } catch {
      // The adapter treats process EOF as a lost provider connection.
    } finally {
      if (!this.closed && query === this.query) this.onDisconnect?.();
    }
  }

  async handleMessage(message) {
    if (message.session_id !== this.sessionID) return;
    const active = this.active;
    const turnID = active?.id || '';
    const uuids = message.user_message_uuids || [];
    if (!message.parent_tool_use_id && active?.steering &&
        uuids.includes(active.uuid) && uuids.includes(active.steering.id)) {
      this.event('message.joined', { turn_id: turnID, item_id: active.steering.messageID });
      active.steering = undefined;
    }
    switch (message.type) {
      case 'user':
        this.toolResults(message, active);
        break;
      case 'assistant':
        this.assistant(message, active);
        break;
      case 'stream_event': {
        if (!active || message.parent_tool_use_id) break;
        const delta = message.event?.delta;
        if (delta?.type === 'text_delta') this.event('message.delta', { turn_id: turnID, text: delta.text });
        if (delta?.type === 'thinking_delta' && delta.thinking) this.event('thinking.delta', { turn_id: turnID, text: delta.thinking });
        break;
      }
      case 'system':
        this.system(message, turnID);
        break;
      case 'auth_status':
        this.event('provider.auth', { turn_id: turnID, payload: {
          state: message.error ? 'auth_required' : message.isAuthenticating ? 'authenticating' : 'auth_status_changed',
        } });
        break;
      case 'result':
        await this.result(message, active);
        break;
    }
  }

  assistant(message, active) {
    if (['authentication_failed', 'unauthorized', 'billing_error'].includes(message.error)) {
      this.event('provider.auth', { turn_id: active?.id, payload: { state: 'auth_required', reason: message.error } });
    }
    if (active && !message.parent_tool_use_id && !message.error) {
      if (uuid.test(message.uuid)) active.boundary = message.uuid;
    }
    for (const block of message.message?.content || []) {
      if (block.type !== 'tool_use' || !block.id || this.tools.has(block.id)) continue;
      this.tools.set(block.id, active?.id || '');
      this.event('tool.started', { turn_id: active?.id, item_id: block.id, payload: { name: block.name } });
      if (block.name === 'TodoWrite') this.event('plan.updated', { turn_id: active?.id, payload: toolSummary(block.input) });
    }
  }

  toolResults(message, active) {
    if (!Array.isArray(message.message?.content)) return;
    for (const block of message.message.content) {
      if (block.type !== 'tool_result' || !block.tool_use_id || !this.tools.has(block.tool_use_id)) continue;
      const linkedTurn = this.tools.get(block.tool_use_id);
      if (active && active.id === linkedTurn && !message.parent_tool_use_id && uuid.test(message.uuid)) active.boundary = message.uuid;
      if (message.tool_use_result?.detachedToolCall) continue;
      this.tools.delete(block.tool_use_id);
      this.event('tool.finished', { turn_id: linkedTurn, item_id: block.tool_use_id,
        payload: { status: block.is_error ? 'failed' : 'completed' } });
    }
  }

  system(message, turnID) {
    if (message.subtype === 'background_tasks_changed') {
      const next = new Map();
      for (const task of message.tasks || []) {
        if (task.ambient || !task.task_id) continue;
        const id = `claude-task:${task.task_id}:${task.run_id || ''}`;
        next.set(id, this.backgroundTasks.get(id) ?? turnID);
        if (!this.backgroundTasks.has(id)) this.event('tool.started', { turn_id: turnID, item_id: id, background: true,
          payload: { task_id: task.task_id, name: task.task_type } });
      }
      for (const [id, origin] of this.backgroundTasks) {
        if (!next.has(id)) this.event('tool.finished', { turn_id: origin, item_id: id, background: true });
      }
      this.backgroundTasks = next;
      return;
    }
    const events = { task_started: 'task.started', task_updated: 'task.updated',
      task_progress: 'task.progress', task_notification: 'task.completed' };
    if (events[message.subtype] && !message.ambient) {
      const backgroundID = `claude-task:${message.task_id}:${message.run_id || ''}`;
      this.event(events[message.subtype], { turn_id: this.backgroundTasks.get(backgroundID) ?? turnID, payload: {
        task_id: message.task_id, run_id: message.run_id, tool_use_id: message.tool_use_id, status: message.status || message.patch?.status,
        description: message.description?.slice(0, 4096), summary: message.summary?.slice(0, 4096), usage: message.usage,
      } });
    }
  }

  async result(message, active) {
    if (!active) return;
    const uuids = message.user_message_uuids || (message.user_message_uuid ? [message.user_message_uuid] : []);
    if (!uuids.includes(active.uuid) && (uuids.length || !message.startup_failure_reason)) return;
    const reason = finishReason(message, active.interrupted && message.is_error);
    if (reason === 'done' && message.result) {
      this.event('message.completed', { turn_id: active.id, item_id: active.boundary, text: message.result.slice(0, maximumText) });
    }
    if (message.usage) this.event('usage', { turn_id: active.id, turn_usage: true, payload: {
      ...message.usage,
      cached_input_tokens: message.usage.cache_read_input_tokens,
      cache_write_input_tokens: message.usage.cache_creation_input_tokens,
      cumulative_model_usage: message.modelUsage,
      cumulative_estimated_cost_usd: message.total_cost_usd,
    } });
    if (reason === 'done' || reason === 'max_steps') this.lastPrompt = active.uuid;
    let boundaryID;
    if (reason === 'done' && active.boundary) {
      // Result frames may precede the CLI's buffered transcript write. Anchor
      // only when the actual completed conversation UUID is readable.
      for (const pause of [0, 25, 50, 100, 200, 400]) {
        if (pause) await delay(pause);
        if (this.closed) return;
        const transcript = await this.messages(this.sessionID).catch(() => []);
        const promptIndex = transcript.findIndex((entry) => entry.uuid === active.uuid);
        const boundaryIndex = transcript.findIndex((entry) => entry.uuid === active.boundary);
        if (promptIndex >= 0 && boundaryIndex > promptIndex) {
          boundaryID = active.boundary;
          break;
        }
      }
    }
    if (this.active === active) {
      if (active.steering) {
        this.event('message.steer_unknown', { turn_id: active.id, item_id: active.steering.messageID });
        this.complete(active, reason, boundaryID);
        // Do not allow an unconfirmed provider-queued message to run as a
        // fresh managed turn or to be replayed by the adapter.
        this.close();
        setImmediate(() => this.onDisconnect?.());
      } else {
        this.complete(active, reason, boundaryID);
      }
    }
  }

  complete(active, finishReason, boundaryID) {
    this.active = undefined;
    for (const [id, turnID] of this.tools) {
      if (turnID === active.id) this.tools.delete(id);
    }
    this.event('turn.finished', { turn_id: active.id, finish_reason: finishReason, boundary_id: boundaryID,
      provider_session_id: this.sessionID, error: finishReason === 'failed' ? 'Claude Agent SDK reported a turn failure' : undefined });
  }

  event(type, fields = {}) {
    if (!this.closed) this.send({ event: { type, ...fields } });
  }

  close() {
    this.closed = true;
    for (const pending of this.permissions.values()) pending.cancel();
    this.prompts?.close();
    this.abort?.abort();
    this.query?.close();
  }
}

async function serve() {
  const lines = createInterface({ input: process.stdin, crlfDelay: Infinity });
  const send = (packet) => process.stdout.write(`${JSON.stringify(packet)}\n`);
  const bridge = new ClaudeBridge(send);
  const shutdown = () => { bridge.close(); lines.close(); };
  bridge.onDisconnect = shutdown;
  process.stdout.on('error', shutdown);
  try {
    for await (const line of lines) {
      const { id, method, params } = JSON.parse(line);
      try {
        let result;
        switch (method) {
          case 'initialize': result = await bridge.initialize(params); break;
          case 'start': result = await bridge.start(params); break;
          case 'steer': result = await bridge.steer(params); break;
          case 'interrupt': result = await bridge.interrupt(params); break;
          case 'respond': result = bridge.respond(params); break;
          default: throw new BridgeError('INVALID_REQUEST', 'Unknown Claude bridge method');
        }
        send({ id, result });
      } catch (err) {
        const error = err instanceof BridgeError
          ? { code: err.code, message: err.message }
          : { code: method === 'initialize' ? 'CAPABILITY_UNSUPPORTED' : 'OUTCOME_UNKNOWN',
            message: method === 'initialize' ? 'Claude Agent SDK initialization failed' : 'Claude bridge request failed' };
        send({ id, error });
      }
    }
  } finally {
    shutdown();
  }
}

if (process.argv[2] === 'serve') await serve();

import { SessionPreset } from "@composio/core";

const noRetries = { maxRetries: 0 };

function rawTool(tool) {
  return {
    slug: tool.slug,
    name: tool.name,
    toolkit: tool.toolkit?.slug,
    version: tool.version,
    input_schema: tool.input_parameters,
    output_schema: tool.output_parameters,
  };
}

function rawTrigger(trigger) {
  return {
    slug: trigger.slug,
    name: trigger.name,
    toolkit: trigger.toolkit.slug,
    version: trigger.version,
    config_schema: trigger.config,
    payload_schema: trigger.payload,
  };
}

function trace(error) {
  let status, requestID, logID;
  // Core wraps client errors in one or more typed errors.
  for (let cause = error, depth = 0; cause && depth < 8; cause = cause.cause, depth++) {
    status ??= cause.status;
    requestID ??= cause.requestId ?? cause.headers?.get("x-request-id");
    logID ??= cause.details?.log_id ?? cause.error?.log_id ?? cause.headers?.get("x-composio-log-id");
  }
  return {
    provider_status: Number.isInteger(status) ? status : undefined,
    provider_request_id: typeof requestID === "string" ? requestID : undefined,
    provider_log_id: typeof logID === "string" ? logID : undefined,
  };
}

export const toolOperations = {
  async tool_catalogue(composio, { toolkit }) {
    // Core 0.32.0's getRawComposioTools returns only the first page and
    // does not accept a cursor. Its public client retains pagination and
    // returns the original JSON Schema keywords.
    const client = composio.getClient();
    const tools = [];
    const triggerSlugs = new Set();
    const cursors = new Set();
    let cursor;
    do {
      const page = await client.tools.list({ toolkit_slug: toolkit, limit: 100, cursor }, noRetries);
      tools.push(...page.items.filter(tool => tool.toolkit?.slug?.toLowerCase() === toolkit).map(rawTool));
      cursor = page.next_cursor;
      if (!cursor) break;
      if (cursors.has(cursor) || cursors.size >= 99) throw new Error("Composio tool catalogue cursor limit");
      cursors.add(cursor);
    } while (cursor);
    cursors.clear();
    do {
      const page = await composio.triggers.listTypes({ toolkits: [toolkit], limit: 100, cursor }, noRetries);
      for (const trigger of page.items) {
        if (trigger.toolkit.slug.toLowerCase() === toolkit) triggerSlugs.add(trigger.slug);
      }
      cursor = page.nextCursor;
      if (!cursor) break;
      if (cursors.has(cursor) || cursors.size >= 99) throw new Error("Composio trigger catalogue cursor limit");
      cursors.add(cursor);
    } while (cursor);

    const triggers = [];
    const slugs = [...triggerSlugs].sort();
    for (let index = 0; index < slugs.length; index += 4) {
      const batch = await Promise.all(slugs.slice(index, index + 4).map(slug => composio.triggers.getType(slug, noRetries)));
      for (const trigger of batch) {
        if (trigger.toolkit.slug.toLowerCase() !== toolkit) continue;
        triggers.push(rawTrigger(trigger));
      }
    }
    return { tools, triggers };
  },

  async trigger_schema(composio, { slug }) {
    return rawTrigger(await composio.triggers.getType(slug, noRetries));
  },

  async tool_schema(composio, { slug }) {
    // Read the same upstream wire schema as discovery to make hashes comparable.
    return rawTool(await composio.getClient().tools.retrieve(slug, {}, noRetries));
  },

  async tool_session(composio, { toolkit, slug, user_id, connected_account_id }) {
    const session = await composio.sessions.create(user_id, {
      toolkits: [toolkit],
      tools: { [toolkit]: [slug] },
      connectedAccounts: { [toolkit]: connected_account_id },
      sessionPreset: SessionPreset.DIRECT_TOOLS,
      sandbox: { enable: false },
      instant: false,
    }, noRetries);
    return { session_id: session.sessionId };
  },

  async tool_execute(composio, { slug, session_id, connected_account_id, arguments: args }) {
    let session;
    try {
      session = await composio.sessions.use(session_id, undefined, noRetries);
    } catch (error) {
      return { result_type: "not_dispatched", ...trace(error) };
    }
    try {
      const result = await session.execute(slug, args, { account: connected_account_id }, noRetries);
      return {
        result_type: result.resultType,
        data: result.data,
        provider_log_id: result.logId || undefined,
        provider_block_type: result.blockReason?.type,
      };
    } catch (error) {
      const refs = trace(error);
      const knownRejection = [400, 401, 403, 404, 422, 429].includes(refs.provider_status);
      return {
        result_type: knownRejection ? "not_dispatched" : "unknown",
        ...refs,
      };
    }
  },

  async tool_log(composio, { log_id, session_id, slug }) {
    let log;
    if (log_id) {
      log = await composio.logs.get(log_id, noRetries);
    } else {
      // Each execution gets its own direct-tool session. Never guess when
      // the provider cannot correlate one log to the execution.
      const result = await composio.logs.search({
        filters: [
          { field: "session_id", operator: "==", value: session_id },
          { field: "tool_slug", operator: "==", value: slug },
        ],
        limit: 2,
      }, noRetries);
      if (result.logs.length !== 1 || result.nextCursor) return {};
      [log] = result.logs;
    }
    // Project logs contain raw arguments/results and other credential context.
    return { id: log.id, status: log.status, timestamp: log.timestamp };
  },
};

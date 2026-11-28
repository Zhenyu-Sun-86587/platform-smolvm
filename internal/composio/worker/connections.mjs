import { SessionPreset } from '@composio/core';

const noRetries = { maxRetries: 0 };

export const connectionOperations = {
  async 'project.usage'(sdk, { from, to }) {
    const summary = await sdk.experimental.usage.summary({ from, to }, noRetries);
    const entities = Object.fromEntries(Object.entries(summary.entities).map(([name, total]) => [name, {
      unit: total.unit, total_quantity: total.totalQuantity, event_count: total.eventCount,
    }]));
    return { entities, instant_charge_usd: summary.instantCharge };
  },
  async 'connection.authorize'(sdk, input) {
    const session = await sdk.sessions.create(input.userID, {
      toolkits: [input.toolkit],
      sessionPreset: SessionPreset.DIRECT_TOOLS,
      sandbox: { enable: false },
      instant: false,
    }, noRetries);
    const request = await session.authorize(input.toolkit, {
      alias: input.alias,
      callbackUrl: input.callbackURL || undefined,
    }, noRetries);
    return { id: request.id, redirectURL: request.redirectUrl ?? '' };
  },
  async 'connection.get'(sdk, input) {
    // A single retrieval is the durable poll used by the browser/CLI across
    // platform restarts. The SDK's waitForConnection uses the same endpoint.
    const account = await sdk.connectedAccounts.get(input.id);
    return {
      id: account.id,
      toolkit: account.toolkit.slug,
      authConfigID: account.authConfig.id,
      status: account.status,
      disabled: account.isDisabled || account.authConfig.isDisabled,
    };
  },
  async 'connection.cancel'(sdk, input) {
    await sdk.connectedAccounts.delete(input.id, noRetries);
    return null;
  },
  async 'trigger.upsert'(sdk, input) {
    const type = await sdk.triggers.getType(input.slug, noRetries);
    if (type.toolkit.slug.toLowerCase() !== input.toolkit) throw { status: 400, error: { code: 'TRIGGER_TOOLKIT_MISMATCH' } };
    const result = await sdk.triggers.create(input.userID, input.slug, {
      connectedAccountId: input.connectedAccountID,
      triggerConfig: input.config,
      type: input.type,
      pollingInterval: input.pollingInterval,
    }, noRetries);
    return result;
  },
  async 'webhook.set'(sdk, input) {
    const subscriptions = sdk.webhooks.subscriptions;
    const result = await subscriptions.set({
      webhookUrl: input.url,
      enabledEvents: ['composio.trigger.message', 'composio.connected_account.expired'],
      version: 'V3',
    }, noRetries);
    const { secret } = result.secret ? result : await subscriptions.get(result.id, noRetries);
    return { id: result.id, url: result.webhookUrl, secret: secret ?? '' };
  },
};

import { readFileSync } from 'node:fs';
import { Composio } from '@composio/core';
import { connectionOperations } from './connections.mjs';
import { toolOperations } from './catalogue.mjs';

const operations = { ...connectionOperations, ...toolOperations };
const write = process.stdout.write.bind(process.stdout);

// The only stdout payload is the response frame. SDK diagnostics can contain
// provider data and stay outside the worker protocol.
for (const level of ['debug', 'info', 'log', 'warn', 'error']) {
  console[level] = () => {};
}

function providerError(error) {
  for (let cause = error, i = 0; cause && i < 5; cause = cause.cause, i++) {
    if (!Number.isInteger(cause.status)) continue;
    const header = name => cause.headers?.get?.(name) ?? cause.headers?.[name];
    const logID = cause.error?.log_id ?? cause.error?.error?.log_id
      ?? header('x-composio-log-id') ?? '';
    const code = cause.error?.code ?? cause.error?.error?.code ?? '';
    const printable = value => typeof value === 'string' && /^[a-z0-9_.:-]{1,160}$/i.test(value);
    return {
      status: cause.status,
      code: printable(code) ? code : 'PROVIDER_HTTP_ERROR',
      logID: printable(logID) ? logID : '',
    };
  }
  return { status: 0, code: 'PROVIDER_RESPONSE_UNKNOWN', logID: '' };
}

try {
  const { apiKey, baseURL, operation, input } = JSON.parse(readFileSync(0, 'utf8'));
  if (!apiKey || !Object.hasOwn(operations, operation)) {
    write(JSON.stringify({ error: { status: 0, code: 'WORKER_INVALID_REQUEST', logID: '' } }));
  } else {
    const sdk = new Composio({
      apiKey,
      baseURL,
      allowTracking: false,
      dangerouslyAllowAutoUploadDownloadFiles: false,
    });
    write(JSON.stringify({ result: await operations[operation](sdk, input) ?? null }));
  }
} catch (error) {
  write(JSON.stringify({ error: providerError(error) }));
}

# Run agents on Sandbox Platform

Run these examples in Bash on the client. Set `SANDBOX_URL` to the Platform origin (for example, `https://sandbox.example.org`), `SANDBOX_TOKEN` to a manage token and `MACHINE` to a running machine ID. The CLI examples use `jq`. Fork examples require a System machine with independent Fork support and permission to create children.

## Run Claude Code, Codex or Antigravity

Discover the harnesses and accounts available in this Guest. Use the row with `available: true` and check its authentication state. The three harness identifiers are `claude`, `codex` and `antigravity`. The examples select the Guest's login. For a managed provider account, substitute `--account "$ACCOUNT_ID"` for `--guest-account`.

```bash
sandboxctl --json agents harnesses "$MACHINE" | jq '.items[] | {harness, available, auth_state, fork_boundary_capability}'
for harness in claude codex antigravity; do
  sandboxctl --json agents harnesses "$MACHINE" |
    jq -e --arg h "$harness" 'any(.items[]; .harness == $h and .available)' >/dev/null || continue
  sandboxctl --json agents run "$MACHINE" 'Summarize this workspace in two sentences.' \
    --harness "$harness" --guest-account | jq '{session_id, reply}'
done
```

`run` waits for the turn and closes its new session. For a conversation, start a session on a harness that advertises Fork boundary support, send a request and follow its events. In this example choose a signed-in Codex harness.

```bash
SID=$(sandboxctl --json agents start "$MACHINE" --harness codex --guest-account | jq -er .session_id)
MSG=$(sandboxctl --json agents send "$SID" 'List three questions to investigate in this workspace.')
sandboxctl --json agents watch "$SID"
```

Press Ctrl-C to detach the observer. `watch --after-seq N` resumes after the last observed sequence. Wait for the request by its receipt and send a follow-up to the same session.

```bash
sandboxctl --json agents wait "$SID" "$(jq -er .request_id <<<"$MSG")" | jq .last_reply
sandboxctl --json agents run "$MACHINE" 'Expand on the first question.' --session "$SID" | jq .reply
sandboxctl agents runs --machine "$MACHINE"
```

To interrupt a pending or active message, address its receipt. A turn can also be interrupted with `--turn TURN_ID`.

```bash
MSG=$(sandboxctl --json agents send "$SID" 'Review the workspace in more detail.')
sandboxctl agents interrupt "$SID" --message "$(jq -er .message_id <<<"$MSG")"
```

## Delegate from inside a sandbox

In a machine created with guest access, use its own attested identity. The CLI can create a child, run commands there and supervise agent sessions started by this parent. From the parent shell:

```bash
sandboxctl guest identity
sandboxctl guest create review-child
sandboxctl guest exec review-child -- pwd
sandboxctl guest agent harnesses review-child
SID=$(sandboxctl --json guest agent start review-child --harness codex | jq -er .session_id)
MSG=$(sandboxctl --json guest agent send "$SID" 'Read the project README and summarize the setup steps.')
sandboxctl guest agent wait "$SID" "$(jq -er .request_id <<<"$MSG")"
sandboxctl guest agent runs --machine review-child
sandboxctl guest agent close "$SID" --when-done
```

With the release CLI installed and no saved platform login, the same shell also accepts `sandboxctl new [NAME]`, `sandboxctl ls`, `sandboxctl exec` and `sandboxctl agent` directly. An explicit URL, token or client profile selects that connection.

The first managed session installs a missing harness from the pinned official distribution on a managed Debian child. To prepare ahead of time, run `sudo sandboxctl-install-agent codex`, `claude-code` or `antigravity` on the child and sign in there. Both `claude-code` and `claude` select Claude Code. See [the Debian template instructions](../guest/templates/system-debian/README.md). The parent can disconnect after `send` and later use the same session ID. For a single reply, use `sandboxctl guest agent run review-child 'Read the README' --harness codex`.

The owner can opt out at creation with `sandboxctl new --no-guest-access`, or grant an existing machine access with `sandboxctl machines guest-access MACHINE --enable`. Use `--disable` to revoke the bundled grants. Children share the permitted network and cannot create further machines with this grant. To remove the test child, run `sandboxctl guest stop review-child` followed by `sandboxctl guest delete review-child --yes`.

## Continue the captured conversation on a child

Finish a turn and leave the source session open. Use a fresh child name. A managed session Fork records the conversation boundary in the operation. Use the **ready child's machine ID**, the **source session ID** and the **same operation ID** to start the child session with the captured configuration.

```bash
CUT=$(sandboxctl --json --strict-result machines fork-batch "$MACHINE" review-branch \
  --memory-fork-backend auto --managed-agent-sessions)
CHILD=$(jq -er '.children[] | select(.state == "ready") | .machine_id' <<<"$CUT")
OP=$(jq -er .operation_id <<<"$CUT")
BRANCH=$(sandboxctl --json agents branch "$CHILD" "$SID" "$OP" | jq -er .session_id)
sandboxctl --json agents run "$CHILD" 'Continue with question two.' --session "$BRANCH" | jq .reply
sandboxctl agents close "$BRANCH" --when-done
sandboxctl agents close "$SID" --when-done
```

## Use the SDKs

Run both snippets from the `platform-smolvm` checkout with the same three environment variables. The TypeScript example uses Node 24 and the checked-in SDK distribution. `client.agents` is the `AgentSessionsResource` instance.

```bash
node --input-type=module-typescript <<'TS'
import { Client } from "./sdk/typescript/dist/index.js"
const { SANDBOX_URL, SANDBOX_TOKEN, MACHINE } = process.env
if (!SANDBOX_URL || !SANDBOX_TOKEN || !MACHINE) throw Error("Set SANDBOX_URL, SANDBOX_TOKEN and MACHINE")
const client = new Client(SANDBOX_URL, SANDBOX_TOKEN)
try {
  const prompt: string = "Summarize this workspace."
  const result = await client.agents.run(MACHINE, { input: prompt }, {
    start: { harness: "codex", guest_account: true },
  })
  console.log(result.reply)
} finally {
  client.close()
}
TS
```

For Python 3.10 or later, install the local SDK in your virtual environment.

```bash
python -m pip install ./sdk/python
python - <<'PY'
import os
from sandbox_platform import Client

with Client(os.environ["SANDBOX_URL"], os.environ["SANDBOX_TOKEN"]) as client:
    result = client.agents.run(
        os.environ["MACHINE"], {"input": "Summarize this workspace."},
        start={"harness": "codex", "guest_account": True},
    )
    print(result["reply"])
PY
```

### Delegate from a guest

Install the SDK bundled with this release in a parent machine with Guest access enabled. Set `CHILD_MACHINE` to the ID of a running child that this parent created. The child needs a working harness login. `GuestClient` uses the parent machine's verified identity, so these examples do not require a platform token.

```bash
node --input-type=module <<'JS'
import { GuestClient } from "@sandbox-platform/client/node"
const child = process.env.CHILD_MACHINE
if (!child) throw Error("Set CHILD_MACHINE to a child you created")
const guest = new GuestClient()
try {
  const session = await guest.agents.start(child, { harness: "codex", guest_account: true })
  await guest.agents.send(session.session_id, { input: "Review this workspace's tests.", when: "now" })
  for await (const event of guest.agents.watch(session.session_id, { afterSeq: session.last_seq })) {
    console.log(event)
    if (event.type === "turn.finished") break
  }
  for await (const run of guest.agents.history(child)) console.log(run.finish_reason)
  await guest.agents.close(session.session_id, true)
} finally {
  guest.close()
}
JS
```

```bash
python - <<'PY'
import os
from sandbox_platform import GuestClient

with GuestClient() as guest:
    child = os.environ["CHILD_MACHINE"]
    result = guest.agents.run(
        child, {"input": "Review this workspace's tests."},
        start={"harness": "codex", "guest_account": True}, keep=True,
    )
    session = result["session_id"]
    follow_up = guest.agents.run(child, {"input": "Summarize the most important finding."}, session_id=session)
    print(follow_up["reason"], follow_up["reply"])
    guest.agents.close(session, when_done=True)
PY
```

`start` returns a session ready for `send`. Use `startOperation` or `start_operation` to submit start and receive the operation ID immediately. `send` returns when the message is accepted. Use `when: "now"` to send an instruction during a turn. `watch` resumes from `afterSeq` or `after_seq` for a saved session ID, and `history` reads finished turns for the child machine. `run` closes a new session after the turn and any background work unless you pass `keep`. A reused session stays open.

## Run scheduled and webhook-triggered jobs

Use a Guest with the Automation template and a writable `/workspace`. From the client, generate and upload a heartbeat that increments a persistent counter every 15 minutes.

```bash
PROJECT=$(mktemp -d)
sandboxctl run init "$PROJECT"
sandboxctl files put "$MACHINE" "$PROJECT/heartbeat.run.ts" /workspace/heartbeat.run.ts
JOB=$(sandboxctl --json run /workspace/heartbeat.run.ts --machine "$MACHINE" | jq -er .job_id)
sandboxctl run jobs --machine "$MACHINE"
sandboxctl run status "$JOB"
sandboxctl run logs "$JOB" --follow
```

Detach from the logs with Ctrl-C. `sandboxctl run stop "$JOB"` stops future deliveries. For webhooks, the installation needs a Composio project delivering signed events to `/v1/integrations/composio/webhook`. Authorize the GitHub account and generate its typed trigger catalogue.

```bash
sandboxctl run auth github --alias work
sandboxctl run toolkit github work --typescript > "$PROJECT/github.ts"
```

Use the event and configuration type exported by that file. For a catalogue exposing `commitEvent` with a required `repo` string, set `REPO` to an authorized repository in the format expected by its schema, then register the handler.

```bash
: "${REPO:?Set REPO for the selected GitHub trigger}"
cat > "$PROJECT/commits.run.ts" <<EOF_TS
import { github } from "./github.ts"
const account = github.scoped("work")
account.on(account.events.commitEvent, { repo: $(jq -Rn --arg repo "$REPO" '$repo') }, () => {
  console.log("Received a commit event")
})
EOF_TS
sandboxctl files put "$MACHINE" "$PROJECT/github.ts" /workspace/github.ts
sandboxctl files put "$MACHINE" "$PROJECT/commits.run.ts" /workspace/commits.run.ts
HOOK=$(sandboxctl --json run /workspace/commits.run.ts --machine "$MACHINE" | jq -er .job_id)
sandboxctl run logs "$HOOK" --follow
```

A matching repository event produces a log entry. Use `sandboxctl run stop "$HOOK"` to stop the subscription.

## Delegate independent work across machines

Create three children in one Fork and dispatch one bounded review per ready child. This workflow starts a fresh conversation on each child. Ensure each child can access the selected harness and account. Run with a fresh target prefix each time.

```bash
CUT=$(sandboxctl --json --strict-result fork "$MACHINE" review-worker --count 3) || exit 1
mapfile -t children < <(jq -r '.children[] | select(.state == "ready") | .machine_id' <<<"$CUT")
[[ ${#children[@]} == 3 ]] || { echo 'Inspect the Fork receipt before dispatching' >&2; exit 1; }
topics=('setup instructions' 'test coverage' 'error handling')
results=$(mktemp -d)
pids=()
for i in "${!children[@]}"; do
  sandboxctl --json agents run "${children[i]}" "Review ${topics[i]} and report one finding." \
    --harness codex --guest-account > "$results/${children[i]}.json" &
  pids+=("$!")
done
failed=0
for pid in "${pids[@]}"; do wait "$pid" || failed=1; done
[[ $failed == 0 ]] && jq '{session_id, reply}' "$results"/*.json
```

Each file holds one child's result. Closing a session leaves its machine available. Inspect the Fork receipt for child IDs before retiring machines you created.

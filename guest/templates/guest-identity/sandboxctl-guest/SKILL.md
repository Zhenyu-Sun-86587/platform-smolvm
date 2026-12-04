---
name: sandboxctl-guest
description: Use sandboxctl from inside a Sandbox Platform machine to create and manage child machines and run coding agents on them. Use when a task calls for a separate sandbox, a persistent agent session, or coordination across machines.
---

# Sandbox Platform inside a machine

Run `sandboxctl guest identity` to see which machine is making requests. In guest mode the local relay supplies short-lived credentials. Follow the authorization reported by the CLI and keep credentials out of files, commands, and messages.

Use `sandboxctl guest create NAME` to create a child machine and `sandboxctl guest machines` to see the machines granted to this guest. The standard grant covers this machine's own children. Each child has its own filesystem and needs a separate grant to create machines itself.

## Coding agents on a child machine

On the source machine, use the child name printed by `guest create`.

```sh
sandboxctl guest agent harnesses CHILD
sandboxctl guest agent run CHILD 'Summarize the project in one paragraph' --harness codex --guest-account
```

`harnesses` shows the tools and authentication modes available on the destination. `--guest-account` selects the destination's existing model login. A new child needs its own authorized model login or an account configured for that child by the platform owner. If a tool is missing, ask the owner to prepare it using `sandboxctl-install-agent` on the destination, then check `harnesses` again.

For a persistent session, capture the ID printed by `start` and keep it with the destination machine name.

```sh
sandboxctl --json guest agent start CHILD --harness codex --guest-account
sandboxctl guest agent send SESSION 'Check the README against the current project'
sandboxctl guest agent events SESSION --after-seq 0
sandboxctl guest agent runs --machine CHILD
sandboxctl guest agent close SESSION
```

Use the last observed event sequence to continue reading. Review pending requests, results, and changes before acting on the agent's output. Follow the destination repository's instructions and preserve user changes.

## Shell, files, and cleanup

For shell commands use `sandboxctl guest exec MACHINE -- COMMAND ARGS`, and for file paths and transfer options run `sandboxctl guest files --help`. Add `--json` when parsing structured results. Stop a child with `sandboxctl guest stop MACHINE`. Delete a child with `sandboxctl guest delete MACHINE --yes` once the user has approved deleting it and any needed files have been retrieved.

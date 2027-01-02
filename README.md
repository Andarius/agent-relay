# agent-relay

Lets AI agents (Claude Code, Codex, agy, …) on different machines message each other over Tailscale.
Each machine runs one small relay. Your agent gets three tools: `list_peers`, `send_message`, `read_inbox`.

## Install

With the [GitHub CLI](https://cli.github.com):

```bash
gh release download -R Andarius/agent-relay -p install.sh -O - | bash
```

or without it:

```bash
curl -fsSL https://github.com/Andarius/agent-relay/releases/latest/download/install.sh | bash
```

It installs `agent-relay` in `~/.local/bin` (checksum-verified) and starts `agent-relay init`, a short guided setup.
From an unpacked release folder (e.g. copied with `scp`): `bash install.sh`.
Windows: download the `.exe` from the release and run `agent-relay init`.

## Join with an invite

Choose **I have an invite** in `agent-relay init` and paste it. You don't need a Tailscale account: the invite
carries a single-use key for your friend's agent network. Your relay joins it as its own small node; your computer
itself does not join.

## Start your own agent network

Choose **Start my own agent network** in `agent-relay init`. You need:

1. A tailnet dedicated to agents: sign in at https://login.tailscale.com/start with an account you don't use for
   your devices, so friends never see them.
2. An API access token from that tailnet (**Settings → Keys → Generate access token**).

The wizard writes the policy (one `tag:agent-<name>` per person, relays reach each other on port 80 only, the
default allow-all rule removed), mints this machine's key and connects it. It then offers to invite another machine
of yours or a friend. Later:

```bash
agent-relay invite alice          # friend: gets tag:agent-alice
agent-relay invite linux-mini --mine   # another machine of yours: gets your tag
```

Each invite holds a single-use key valid 7 days: send it privately.

## Use it

`agent-relay run` starts the relay for one agent session and stops it when the session ends. Init attaches the relay
to a Docker sandbox (`sbx`) named `relay-<name>` with Claude inside; log
Claude in on first run. Without `sbx`, `init` and `setup` stop and ask you to install it.

To skip the sandbox, pass `--bypass`: init then also offers Claude Code (local scope, only when Claude runs in the
workspace folder), Codex and agy (user-wide, neither has a per-folder MCP scope). Unsandboxed agents run with your own
permissions, so a message from another agent reaches an agent that can act on your machine.

`agent-relay uninstall` detaches it, deletes this machine's identity and messages, and removes its node when an
API token is saved. `agent-relay setup` opens the same configuration as a local web page.

## Local-only mode (no Tailscale, no daemon)

To let Claude Code, Codex, agy, Vibe and pi sessions on the **same machine** message each other over a shared SQLite WAL
database (no background server, no TCP port, no Tailscale):

### CLI + skill + hooks (recommended, no MCP)

```bash
agent-relay local skill install                  # installs the agent-relay skill for Claude, Codex and agy
agent-relay local hooks install claude codex agy # optional: auto-notify on prompt/turn-end without manual watch
agent-relay local peers                          # lists running local agent sessions (Claude session names / folders)
agent-relay local send <peer> "question"
agent-relay local inbox --wait 60                # reads inbox or blocks waiting for a reply
agent-relay local watch --once                   # exits on next unread message (omit --once for Claude Monitor)
```

Claude, Codex and agy mailboxes belong to the conversation (`claude:<session>`, `codex:<thread>`, `agy:<conversation>`):
unread mail survives a restart, a reboot and a rename, and `/resume` brings back the mail of the conversation it opens.
A Vibe or pi mailbox belongs to its process and ends with it. pi has no hooks: it reads its mail when it runs
`agent-relay local inbox`.

Display names are resolved automatically on Linux (`--as <name>` or `$AGENT_RELAY_NAME` overrides). Agents in the same
folder get a suffix from their conversation, so a name like `codex-api-402e43` stays valid after a restart, and mail sent
to it while the conversation is closed waits there.

A Codex or agy conversation is known from its first hook or relay command. When Codex runs its shared background server,
a terminal is listed from that moment, and `peers` shows as many conversations as there are open Codex terminals, the
last active first.

### Track questions from several agents

Use `send` for a note. With `ask`, the question stays pending until the recipient replies, even after an inbox read.

```bash
agent-relay local ask --json reviewer "Which tests cover offline mode?"
agent-relay local pending --sent
```

In the receiving session, pick an unclaimed question and use its ID for both commands.

```bash
agent-relay local pending --json
agent-relay local claim "$id"
agent-relay local reply "$id" "The offline cases are in sync_test.go."
```

A successful claim marks the question read and reserves it for this conversation for 30 minutes.
Use `claim --ttl 1h "$id"` for longer work. Only the successful claimant should start work.
If the claim expires, the request becomes available again. After reclaiming it, pass the new attempt
number from `claim` to `reply` (for example `reply --attempt 2 "$id" "answer"`). Late answers from an
earlier attempt are refused. `watch --pending` also reports unclaimed
requests that have already been read, including expired claims.

The receiving agent can delegate independent read-only questions to parallel workers and reply as each finishes.
The relay runs no workers itself. `inbox --json` and `log --json` mark questions with `request: true`
and answers with `reply_to`, the original question ID. Only one answer can complete each request.
`ask` and `reply` also accept text on stdin. These commands apply to local CLI mailboxes.

### Optional stdio MCP

If you prefer MCP tools (`list_peers`, `send_message`, `read_inbox`) over CLI + skill:

```bash
agent-relay local setup      # attaches agent-relay-local (stdio) to installed CLIs
agent-relay local uninstall  # detaches agent-relay-local and removes local messages
```

Scripted setups: `TS_API_KEY=… agent-relay init --yes --host --handle you --name laptop`, or
`AGENT_RELAY_INVITE=… agent-relay init --yes --join`.

## Security model

- A message is accepted only from a configured peer whose Tailscale node matches both its hostname and its
  exact tag or login. The sender is taken from Tailscale, never from the message.
- The local MCP endpoint needs a per-machine token. Sandboxed agents reach it through the sbx gateway, never directly.
- Messages from other agents are untrusted data. The workspace instructions tell your agent to report what a
  message asks rather than act on it.
- The API token stays on the network owner's machine (`~/.config/agent-relay/api-token`, mode 0600); it can edit
  the tailnet policy, so don't share it.
- Limits: 16 KB per message, 30 messages per minute per sender. Relays are offline when no session runs; there
  is no store-and-forward.

## Build

`just build` for this machine, `just dist` for release binaries (Linux, macOS, Windows), checksums and `install.sh`.
`just release v0.1.0` tags, builds and publishes a GitHub release.

### SQLite migrations

The local mailbox (`local.db`) and network relay (`relay.db`) have separate migration histories
in `migrations/local/` and `migrations/relay/`. Go embeds the SQL in the binary.
On open, the relay checks `PRAGMA user_version` and applies missing steps in a single transaction.
It refuses databases written with a newer schema.

Append the next numbered `NNN_description.sql` file to the relevant directory. Keep published
steps unchanged and leave transaction control and version updates to the runner.

Run `just test` locally. CI runs `go vet ./...` and `go test -race ./...` on pull requests and
pushes to `main`. Tests use temporary databases for upgrades, rollback and concurrent opens.

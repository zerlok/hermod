## Why

JetBrains Air runs Claude Code as a local process, so an Air chat or terminal works only on the machine Air runs on.
[`docs/air-integration.md`](../../../docs/air-integration.md) shows that replacing what Air starts is enough to move
the agent to a remote machine while Air stays local, and a bash prototype has proven each mechanism. Hermod already
syncs a project to a remote and keeps a process alive there in tmux; bringing the bridge into Hermod gives Air chats
that outlive their tab and the IDE, keep Air's secrets local, and share a project's relays with sessions started by
hand.

## What Changes

- **BREAKING** `hermod attach [REMOTE] [-- COMMAND…]` replaces the bare `hermod <sandbox>` form. The remote falls
  back to `HERMOD_REMOTE`, and the command to the remote user's login shell; an argument always wins.
  `-R REMOTE_PORT:LOCAL_PORT` relays a remote port to a port on the local loopback.
- The `hermod` binary started under the name `claude` runs `hermod attach -- claude ARGS…` (the stand-in), which is
  what Air's terminal mode starts. Arguments that name no conversation run once on the remote.
- `hermod air configure claude [REMOTE]` writes one `~/.jetbrains/acp.json` entry per remote, which runs
  `hermod air acp claude REMOTE`.
- `hermod air acp` is Air's chat agent for one remote. Each project's chats run in one ACP adapter on the remote,
  and `air acp` routes Air's one connection between them. The connection start, the chat lists and loads are
  answered by an adapter in the remote's home, and a chat it does not hold is found in the agent program on the
  remote. Every message is parsed in full, and a method that neither ACP nor Air defines is rejected. Each
  connection numbers its own requests. A closed tab or a quit IDE leaves a chat running; "mark done" ends it, and
  ending a project's last running chat ends its adapter.
- Hermod is rebuilt around workspaces: the relays (files, stdio, calls) and the workers (tmux sessions) of one
  project on one remote. Sessions share a workspace's relays, which are paused while a worker remains and removed
  when none does. An agent's hooks reach Air through a relayed port with a token of the worker's own.
- **BREAKING** File relays are identified by the remote and their two ends, and carry edits both ways without
  picking a winner; mirrors under path-only names are no longer found. A new relay creates both its roots first,
  and a failed status probe is never read as a missing relay (the `ensure-remote-sync-root` and
  `fix-mirror-status-error-swallow` changes, folded in here).
- Every command ends in two steps: the first SIGINT, SIGTERM or SIGHUP ends its work, and giving up what it holds then has
  a deadline (`--teardown-timeout`, `HERMOD_TEARDOWN_TIMEOUT`, 10 s), cut short by a second SIGINT or SIGTERM.
- `hermod status [REMOTE]` shows every component of the current directory's workspace, found as `attach` finds
  it: its file and port relays, the local processes that lease them, and its workers on the remote with the
  conversations they run. It only reads; `--json` prints it for scripts.
- **BREAKING** The notification back-channel (`hermod notify`, `-N`, `HERMOD_NOTIFY_SOCK`) is removed, and the
  `add-notify-backchannel` and `add-remote-agent` changes are withdrawn.

The command line, what Air expects and the decisions are in [design.md](design.md).

## Capabilities

### New Capabilities

- `claude-stand-in`: the `hermod` binary run under the name `claude`, its stdout contract, log, and link.
- `agent-session`: a conversation run in a worker: deciding from the agent's and the worker's states, one-shot
  calls, terminal sessions, and chats routed to a workspace's adapter.
- `path-mapping`: the (local root, remote root) map applied to strings and JSON values.
- `hook-proxy`: an agent's hooks carried to Air through a Net relay, with a token of the worker's own.
- `air-registration`: `hermod air configure`, and `hermod air acp` as Air's agent for one remote.

### Modified Capabilities

- `cli`: `hermod attach` with environment fallbacks replaces the single-command invocation; a `claude` command is
  no longer passed through untouched; `hermod status` shows a directory's workspace.
- `file-sync`: relays identified by the remote and their two ends, the remote end checked on connect,
  `two-way-safe` relays, transcript relays, Mutagen as the registry of synced roots, roots created before a new
  relay, and status probes that never read a failure as absence.
- `remote-session`: workers are tmux sessions tagged with their workspace and origin.
- `session-orchestration`: leases on relays, given up by suspending or releasing as the workspace's workers
  decide.

## Impact

- Code: Hermod is rebuilt as [ARCHITECTURE](../../../docs/ARCHITECTURE.md) describes; `hermod notify` is removed.
- Files: `~/.jetbrains/acp.json` locally, and a private directory per worker on the remote.
- Dependencies: no new Go module; Hermod uses no third-party ACP SDK. The remote needs what
  [docs/air-integration.md](../../../docs/air-integration.md#nothing-of-hermods-runs-on-the-remote) lists, and
  `claude-agent-acp` for chat mode. Nothing of Hermod's is installed on the remote.
- Docs: README.md, docs/ARCHITECTURE.md and docs/air-integration.md follow the new command line.

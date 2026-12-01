## Context

[`docs/air-integration.md`](../../../docs/air-integration.md) records how JetBrains Air runs Claude Code, what a
bridge must do to move that agent to another machine, and what Air was seen to send. This design gives the command
line the change adds, what Air expects of it, and the decisions the change is built on with their reasons. How
Hermod is built to carry them out is in [ARCHITECTURE](../../../docs/ARCHITECTURE.md).

Hermod connects a local workstation to a **remote** one. Sandboxing an agent, which the Air document describes, is
one use of a remote; nothing in Hermod depends on what the remote is for.

The bare `hermod <sandbox>` form runs one flow for one interactive terminal. The Air bridge adds two callers that
are programs. Air's terminal tab starts Hermod as its `claude` and expects Claude's own CLI on a terminal. Air's
chat UI speaks the Agent Client Protocol (ACP) to an agent it starts from `acp.json`, and expects
`claude-agent-acp`, the adapter that translates ACP for Claude, to answer.

## Goals / Non-Goals

**Goals:**
- One binary and one session flow. A person's `hermod attach`, Air's terminal tab and an Air chat run the same
  flow and differ only in what they hand it.
- Chat mode registered with Air as one `acp.json` entry per remote, written by Hermod.
- Each Hermod process reads its own arguments and environment once, an argument winning over the environment.
- A chat outlives its tab and the IDE: only "mark done" ends it.
- One project attached to several remotes at once, and several sessions in one project sharing its relays.

**Non-Goals:**
- Translating ACP. The adapter does that, on the remote; Hermod routes ACP messages and maps the paths in them.
- Rewriting MCP configuration. The MCP servers a chat or a command line names are passed on as given and run on
  the remote; a server that needs a local program is not bridged.
- Holding calls to local endpoints while no client is attached ([later](#a-disconnected-relay-holds)).
- Deleting chats (Air offers no delete).
- Ordering the file, transcript and event channels against each other.
- Resolving sync conflicts between remotes
  ([Concurrent remotes](#concurrent-remotes-are-allowed-conflicts-are-the-developers)).
- A local record of sessions or chats (state files or a database).
- A command that sets up a workspace ahead of its first session, or prints a workspace's state.
- Keeping two sessions in one directory from editing the same files
  ([File isolation](#file-isolation-is-the-workers)).
- Agents other than Claude Code. The command line names the agent (`hermod air acp claude`), but only `claude` is
  implemented.

## Command line

```
hermod attach         [REMOTE] [-s NAME] [-C DIR] [-R PORT:ADDRESS]… [-n] [--teardown-timeout=DURATION] [-- COMMAND…]
hermod air configure  {claude} [REMOTE] [--name=NAME] [--origin=NAME] [-n] [--teardown-timeout=DURATION]
hermod air acp        {claude} [REMOTE] [--teardown-timeout=DURATION]
claude ARGS…          (a link to hermod)  ≡  hermod attach -- claude ARGS…
```

| Variable            | Meaning                                                                                     |
|---------------------|---------------------------------------------------------------------------------------------|
| `HERMOD_REMOTE`     | The remote when `REMOTE` is not given. A command with neither fails before doing anything.   |
| `HERMOD_REMOTE_CMD` | `attach`'s command when no `-- COMMAND` is given: a command line run by the remote's shell.  |
| `HERMOD_ORIGIN`     | The name this machine is given on the remote; the local hostname when unset. Set to empty, nothing on the remote names the machine. |
| `HERMOD_TEARDOWN_TIMEOUT` | How long a command may take to give up what it holds, from the first SIGINT, SIGTERM or SIGHUP or the start of its teardown, whichever is first; `--teardown-timeout` on every command, 10 s by default. |

An argument always wins over the environment.

### `hermod attach`

Runs a session: the workspace the directory belongs to, a worker in it running `COMMAND` on the remote, and the
caller attached to both. It replaces the bare `hermod <sandbox>` form.

- `-s` names the worker, `-C` gives the directory, `-n` prints the plan and changes nothing.
- `-R PORT:ADDRESS` relays calls to `PORT` on the remote to `ADDRESS` locally, unfiltered, for a listener the user
  runs themselves. It may be given more than once.

### The stand-in: `hermod` named `claude`

Air's terminal tab starts Claude as an executable path followed by Claude's arguments; no setting lets anything be
put in front. So Hermod is given the name: a symlink called `claude` points to `hermod`, and a `hermod` started as
`claude ARGS…` runs exactly what `hermod attach -- claude ARGS…` runs. Every other name runs the normal command
line.

- The stand-in has no `REMOTE` argument, so its remote is `HERMOD_REMOTE`.
- Its command is given, so `HERMOD_REMOTE_CMD` does not apply.
- It runs a conversation on a terminal only. Without one it runs calls that end by themselves and refuses a
  conversation, naming `hermod air acp` as the way a program holds one.
- Its stdout belongs to Claude's caller: Hermod's own output goes to stderr and a log.
- `make install` creates the link, and where is the installer's choice: outside `PATH`, beside a local `claude`,
  or on `PATH` as the machine's only `claude`. Hermod itself never writes it.

Chat mode does not use the stand-in.

### `hermod air configure claude [REMOTE]`

Registers a remote with Air by merging one entry into `~/.jetbrains/acp.json`, keeping every other entry and key:

```json
{
  "agent_servers": {
    "Claude (prod-box)": {
      "command": "/home/<you>/go/bin/hermod",
      "args": ["air", "acp", "claude", "prod-box"]
    }
  }
}
```

- `command` is an absolute path, since Air does not load the user's shell.
- `--name` sets the entry's name, `Claude (<remote>)` by default. Configuring the same name again replaces the
  entry. One entry per remote makes each remote its own agent in Air's picker.
- `--origin=NAME` writes `HERMOD_ORIGIN` into the entry's `env`; `--origin=` writes it empty, which leaves the
  machine unnamed. With neither the flag nor the variable, the entry has no `env` and each chat uses the hostname.
- `-n` prints the entry and changes nothing.

That entry is all chat mode needs. For terminal mode, which `acp.json` plays no part in, `configure` also prints
the stand-in link's path when it finds one (the `claude` on its `PATH` that is a link to `hermod`, else the link
at `make install`'s default place), to be entered as Air's Claude executable, and the `HERMOD_REMOTE=<remote>`
line that Air's own environment needs.

### `hermod air acp claude [REMOTE]`

What the entry runs: Air's agent for one remote. Each project's chats run in one adapter on the remote, a worker
of the project's workspace, and `air acp` routes Air's one ACP connection between them. To Air it is the adapter;
to each adapter it is Air.

- **It starts** when Air starts the entry's command: once per IDE run, when Air first needs the agent, and not
  once per chat.
- **It ends** when Air ends it: at an IDE quit Air closes its stdin and sends SIGTERM, and a vanished IDE leaves
  it with a closed stdin. Either way it detaches every project it holds and exits; nothing on the remote ends with
  it. A detach still running at the teardown deadline, or at a second signal, is abandoned.

## What Air expects

Observed in [`docs/air-integration.md`](../../../docs/air-integration.md); each row is a fact of Air's that the
change answers.

| Air | What answers it |
|-----|-----------------|
| Terminal mode starts the configured executable with Claude's arguments and nothing in front ([Terminal mode](../../../docs/air-integration.md#terminal-mode)). | [The stand-in](#the-stand-in-hermod-named-claude) |
| Terminal mode lists and resumes conversations from the local `~/.claude` ([Terminal mode](../../../docs/air-integration.md#terminal-mode)). | [A terminal session's transcripts travel both ways](#a-terminal-sessions-transcripts-travel-both-ways) |
| Air reads extra agents from `~/.jetbrains/acp.json`, each a `command`, `args` and `env`, and does not load the user's shell ([Chat mode](../../../docs/air-integration.md#chat-mode-acp)). | [`hermod air configure`](#hermod-air-configure-claude-remote) |
| Each running IDE starts one agent process for all chats of all its open projects. A chat names its directory when it is opened; every later message carries only its session ID ([Session lifecycle](../../../docs/air-integration.md#session-lifecycle)). | [`air acp` routes, the adapters translate](#air-acp-routes-the-adapters-translate), [The agent program knows where a chat belongs](#the-agent-program-knows-where-a-chat-belongs) |
| Air numbers its requests from 1 in one sequence across projects. An adapter numbers its own from 0 across its chats, and Air answers under the same ID. Air shows no request under a large ID ([Session lifecycle](../../../docs/air-integration.md#session-lifecycle)). | [Each connection numbers its own requests](#each-connection-numbers-its-own-requests) |
| Air sends `session/close` for every closed tab and for every open chat at an IDE quit; ACP defines it as cancelling the session's work and freeing it ([Session lifecycle](../../../docs/air-integration.md#session-lifecycle)). | [A closed tab is a suspend](#a-closed-tab-is-a-suspend) |
| "Mark done" sends `session/close` if the chat is open, then `_session/archive`, which only the adapter acts on ([Session lifecycle](../../../docs/air-integration.md#session-lifecycle)). | [The last close ends the adapter](#the-last-close-ends-the-adapter) |
| Air loads a chat it imports with `session/load`, and drops it without a `session/close` when another chat takes its view ([Session lifecycle](../../../docs/air-integration.md#session-lifecycle)). | [A load attaches nothing](#a-load-attaches-nothing) |
| Air polls `session/list` every 60 s for each open project directory ([Session lifecycle](../../../docs/air-integration.md#session-lifecycle)). | [Hermod answers what names no chat](#hermod-answers-what-names-no-chat), [Each remote's chats are listed by its own agent](#each-remotes-chats-are-listed-by-its-own-agent) |
| Air declares itself with `_meta.jetbrains.air` at `initialize`, which turns on the adapter's Air extensions ([Chat mode](../../../docs/air-integration.md#chat-mode-acp)). | [Messages are typed; an unknown one is rejected](#messages-are-typed-an-unknown-one-is-rejected) |
| Air runs the configured `claude -p …` outside any chat to read Claude's settings ([Chat mode](../../../docs/air-integration.md#chat-mode-acp)). | The stand-in runs it once on the remote, which then reports the remote's settings |
| Air's hook settings call `localhost:<port>` with a Bearer token, both new with every IDE run, and time out after 1 s ([Terminal mode](../../../docs/air-integration.md#terminal-mode)). | [The remote never holds Air's secrets](#the-remote-never-holds-airs-secrets) |
| Air hands the agent an MCP server whose command is the local IDE binary ([MCP servers](../../../docs/air-integration.md#9-mcp-servers-that-run-local-programs--decided-not-bridged)). | Not bridged (Non-Goals) |

## Decisions

### The adapter runs on the remote, one per workspace
ACP has to be translated for Claude, and `claude-agent-acp` does that and carries Air's extensions. Where it runs
decides what Hermod has to understand. On the remote, beside the Claude it starts, Hermod carries ACP: a public,
typed protocol that already has what a returning client needs (a chat is opened again with a replay of its
history). The adapter also resumes chats from the remote's own transcripts, so no files are copied for them.

- **Alternative — the adapter local, starting Hermod as its `claude` for each chat:** rejected. Hermod would map
  paths in the SDK's stream, which is not a public protocol, and invent how a new client catches up on it; and
  the local adapter would need every remote's transcripts copied to a directory of their own to list the chats.
- **Alternative — Hermod speaks ACP itself, with no adapter:** rejected. It would follow two protocols Hermod does
  not own, and Air's extensions with them.

The adapter ends every chat it runs when its ACP connection ends, so its stdin stays open on the remote with no
client, and a chat outlives its tab.

One adapter serves all the chats of a workspace, as it serves all of Air's chats locally. A project then has one
worker, one stream and one hooks port however many chats it runs, and a new chat starts nothing but its agent.

- **Alternative — one adapter per chat:** rejected. Every chat would cost an adapter process, a stream and a port
  of its own, and a new chat's worker could not be named until its adapter had answered with the session ID.

The cost is that a tab cannot be detached on its own: a workspace is detached with its last shown chat, and with
it the hooks' relay, so Air hears no hook of a hidden chat until one of the project's chats is shown again. The
remote must also have one more program, `claude-agent-acp`, which ships as a standalone executable.

### `air acp` routes, the adapters translate
Air holds all its chats on one ACP connection, and each project has an adapter of its own. So `air acp` cannot be
a pipe: it sends each message to its chat's adapter. It understands only what that takes (the connection start,
the chat list, which directory a new chat names, which chat a message belongs to, and the lifecycle messages) and
never the content of a conversation.

- **Alternative — ACP's proxy chains:** not used. They are a draft that the client has to take part in, and Air
  is not known to.

### Hermod answers what names no chat
A client's connection start and its chat lists belong to no one chat, while every project's adapter serves one
workspace. They are answered by one more adapter, started in the remote user's home for as long as `air acp` runs,
which serves no project. Its handshake is what Air is told, and its lists are the agent program's own on the
remote, so a list needs no workspace attached and lists every conversation of the directory, shown or not. Every
project's adapter is offered Air's `initialize` when it starts, and must offer at least what Air was told.

- **Alternative — Hermod answers both itself, from the agent program:** rejected. Hermod would invent a handshake
  the adapter it later starts may not match, and read the program's transcripts beside the adapter that already
  lists them.

### Opening a chat again is a reload
Air may ask for a chat it already shows, as a reload or as two quick loads of one chat. The chat opens for the
later request; the answer to the earlier one still reaches Air but opens nothing, and a question held for the chat
is delivered after the later answer. Refusing the later request instead would leave the chat unusable for the
rest of the connection.

Two chats opened at once in one directory attach its project once: the second waits for the first's attach, and
attaches again only if that attach failed.

### A closed tab is a suspend
ACP defines `session/close` as cancelling the session's work and freeing it, so an adapter that received it would
stop the agent. Hermod answers it itself and the adapter never sees it: a closed tab or a quit IDE only hides a
chat, and only "mark done" ends one.

A question the agent asks while its chat is hidden is held until the chat is shown again, since nobody can answer
it now; the rest of the chat's output is dropped, and the adapter replays it when the chat is opened again.

### The agent program knows where a chat belongs
Hermod keeps no record of chats. While a project is attached, `air acp` knows its chats from their opening; a chat
whose project has detached, or that `air acp` has not seen since a restart, reaches it by its ID alone. The agent
program on the remote holds every conversation with its directory, so `air acp` asks it and attaches the workspace
of that directory. "Mark done" after the project's last tab was closed, and a reopen after an IDE restart, then
reach the right adapter. A chat the program does not have is an error for that request only.

- **Alternative — keep the owner of a chat after its project detaches:** rejected. It is lost with the process,
  so a restart would still need the agent program, and the map would be a second copy of what the program holds.

### A load attaches nothing
Air loads a chat to show its history, and drops a chat it imported without any close when another takes its view.
A load that attached the project would keep its relays and its adapter attached until the IDE went away. So a
load is replayed by the home adapter, which then closes it there; the project is attached only when Air acts on
the chat, which is first resumed in the project's adapter, and what Air sent waits for that resume. A chat never
runs in two adapters.

### The last close ends the adapter
An adapter left with no running conversation keeps its workspace's relays until the remote ends it. So when a
"mark done" leaves a project with no chat shown, `air acp` asks the agent program whether a conversation of the
workspace, in its root or a directory under it, still runs, and with none it closes the adapter, which releases
the relays. One adapter runs every chat of its workspace, so it is ended only when none runs; a hidden chat's
adapter runs on.

"Mark done" with the tab open is a `session/close` followed by `_session/archive`. The close may let the project
go before the archive arrives, so an archive whose chat ends before answering it is sent once more, to the chat
found again.

### Each connection numbers its own requests
A request passed on is a new request on the next connection, under that connection's own ID, and its answer
returns to the asker under the asker's ID: ACP lets each side number its own requests, and an ID means something
only between two neighbours. Two adapters that number alike therefore never meet on Air's connection, and nothing
renumbers. A cancel follows its request the same way.

A connection to an adapter starts its count anew from a random point, since the adapter's stream outlives each
connection to it and an answer to an earlier connection's request must not match. The connection to Air counts from
1, because Air shows no request under a large ID.

### An agent acts on the remote only
ACP lets an agent ask its client to read or write a file and to run a terminal, when the client's `initialize`
says it can. Those act on the client's machine, which here is the other workstation: a command would run locally
while the agent works on the remote. `air acp` removes both capabilities from `initialize`, so the adapter does all
of it on the remote, and the FS relay carries the result.

The cost is that the agent reads a file as it is on disk, not as it stands unsaved in Air's editor.

### The stand-in is `attach` under another name
One binary, one resolver, one flow. The alternatives each added a second way in: a hidden environment variable
telling `hermod` to act as Claude, a generated wrapper script, or a separate stand-in command with its own flow.
Naming the binary needs none of them, and a session typed by hand
(`hermod attach prod-box -- claude --resume <uuid>`) is the same session Air's terminal would open.

The cost is that the stand-in cannot take Hermod's flags, since all its arguments are Claude's. Its remote comes
from the environment, and so would any other option it comes to need.

### Messages are typed; an unknown one is rejected
`air acp` routes by what a message means, so every message is parsed in full and validated against its method, or
rejected. ACP's
`_meta` is carried with its paths mapped, so Air's extensions reach the adapter and a path in them crosses mapped.

A method neither ACP nor Air defines is rejected: a request is answered with JSON-RPC's `-32601`, method not found,
and a notification is logged and dropped. Routing only what Hermod understands keeps every path that crosses a
mapped one.

- **Alternative — pass an unknown method on unparsed:** rejected. Hermod would carry paths it never maps.

### Teardown is bounded
A first signal ends the run; giving up the relays then has a deadline of its own, counted from that signal or the
teardown's start, whichever is first, so the relays are settled when the network allows, and a second signal or
the deadline exits at once. A closed terminal's SIGHUP stops the run as SIGTERM does, but never as a second signal:
one hangup arrives more than once. What the deadline cuts is left for the next session to settle.

### Two sources say what a conversation is doing
Whether a conversation runs is the agent program's to say, and whether a process exists under Hermod's name is
tmux's. Neither is inferred from the other or from files left behind, and what looks like a further state is a
pair of them: "running outside Hermod" is a running conversation with no worker, and a stale worker is one whose
conversation is not running.

### A disconnected relay holds
A worker outlives its clients, so a relay must say what happens to traffic that arrives with nobody attached: it
is held and delivered at the next connect. An agent that asks its user a question therefore waits for the next
client instead of losing the question. For ACP the adapter replays a chat's history when the chat is opened again.

Calls from the remote to a local port are the exception in this change: holding one needs a listener on the remote
that outlives the client, and nothing of Hermod's runs there. When that is added (a local tool or MCP server the
remote's agent calls, queued until its user returns), a held call still lasts only as long as its caller waits.

### Relays are kept while a worker runs
Several sessions share a project's relays, and a worker may outlive all of them. A session that leaves therefore
removes the relays only when no worker of the workspace remains; while one does, the relays are paused and resumed
by the next session. A Hermod process that is killed leaves nothing to clean up.

### File isolation is the worker's
Several sessions in one project share the project's files, so two agents in one directory edit the same files.
Keeping them apart is the worker's choice, and both ways need nothing new from Hermod:

- **Inside the project relay:** an agent that works in a subdirectory of its own (Claude's `--worktree`) is
  carried by the relay already there.
- **A relay of its own:** a session started in a directory outside the project relay, such as a worktree beside
  the project, gets a file relay for it in the same workspace.

### A terminal session's transcripts travel both ways
In terminal mode Air reads Claude's local config directory itself, so a conversation that ran on the remote has to
be there. Transcripts are files, so they are carried by a file relay between where Claude keeps them on each
workstation, both ways: a conversation that exists only locally is on the remote before Claude resumes it, and the
remote's conversations appear locally for Air to list.

The cost is that every conversation of the project in the local config directory reaches the remote, those started
locally included. Chats need no such relay: their adapter reads the remote's transcripts where they are.

### The remote never holds Air's secrets
Air's hook token changes with every IDE run and is local by design. The remote gets a token of the worker's own,
and a local filter swaps it for Air's current one. A running Claude's settings therefore stay valid across IDE
restarts, and Air's token never leaves the local machine. Secrets reach the remote only inside the worker's
private directory or its own stdin, never on a command line.

### Each remote's chats are listed by its own agent
Air lists chats by asking the agent (`session/list`). Each entry `configure` writes is one remote's `air acp`, and
it asks the agent program on that remote. "Claude (A)" then lists only A's chats and "Claude (B)" only B's, so a
chat can only be reopened on the remote it lives on, and Hermod needs no record of which remote holds which chat.
The user's local sessions stay out of both lists.

Two cases stay unseparated. Hermod's documentation advises against several remotes for one project in them; no
code guards against it:

- **Air's terminal mode.** Air reads `~/.claude` itself there, so every remote's conversations share one list, and
  one reopened while another remote is configured forks onto it.
- **Claude started by hand.** `hermod attach B -- claude --resume <uuid of a chat on A>` forks the chat onto B.

### Relay names carry the remote
A mirror named after the project's remote path alone (`dev-api`) is found again by a session on any remote: in a
project mirrored to A, attaching to B would resume the mirror to A, and the session would run on B while the files
went to A. A file relay is therefore identified by its remote and both ends, and connecting one checks its remote
end first.

Mirrors made under path-only names are not found under the new ones, and are left to the user to terminate.

### An FS relay never picks a winner
The developer has to see what the remote changed in the project's files, and to bring local changes to the remote,
so every file relay is Mutagen's `two-way-safe`.

- **Alternative — local wins (`two-way-resolved`):** rejected. A local edit silently overwrites the agent's, so
  what the remote changed can no longer be seen.
- **Alternative — one-way:** rejected. One side's changes never reach the other.

### Concurrent remotes are allowed; conflicts are the developer's
One project can be attached to several remotes at once: each has its own workspace, with its own relays, workers
and ports. The local directory then relays between them, so one agent's edits reach the other remotes too. Hermod
allows this and does not manage it. It neither orders nor resolves the edits; what Mutagen reports as a conflict
is the developer's to settle, and so is excluding per-machine build output.

### Mutagen is the registry of synced roots
Which local roots are present on a remote, and where, is state Mutagen already holds: a file relay's ends are the
root pair. Hermod reads them from Mutagen and keeps no file of its own that could drift.

### The notification back-channel is removed
`hermod notify`, the `-N` flag and `HERMOD_NOTIFY_SOCK` go. The channel does not fit what this design makes of
Hermod:

- **It wants Hermod on the remote.** Its sender is `hermod notify` run there, which is what the
  `add-remote-agent` proposal exists to install. Nothing of Hermod's runs on the remote.
- **It is one socket per remote user**, owned by the most recent attach. With several sessions attached at once,
  all but one lose it.
- **Air does not need it.** Claude's hooks reach Air through the relayed port, and Air shows "needs input" and
  "done" itself.

What is lost is the desktop toast for a session attached from a plain terminal. If that is wanted again, a relayed
port is the transport to build it on: Claude's own `Stop` and `Notification` hooks, received locally.

The `add-notify-backchannel` and `add-remote-agent` changes are withdrawn with it.

## Risks / Trade-offs

- **Returning to a running adapter is unproven.** That the adapter reuses a chat it still runs when the chat is
  opened again was read in its source (0.109.0), not observed with Air. → Verify with Air.
- **A conversation that runs in a terminal worker and is opened as a chat is started a second time** by the
  adapter, which knows nothing of the first. → Unguarded in this change.
- **The remote's adapter must suit the local Air.** Air pins the adapter version it ships; the remote has
  whichever was installed there, and Air sees the home adapter's handshake, not each project's. → A project's
  adapter that offers less than Air was told is refused; documentation says to install the version Air uses.
- **A method with no handler is rejected.** A method Air or the adapter adds, or one not yet observed, gets
  `method not found` or is dropped, and a field no message declares, outside ACP's `_meta`, does not reach the
  other side. → The log names each rejected method; a new one is a message type added.
- **Air's extension files may be expected locally.** The adapter writes plan files and reads the directories Air
  adds (`air-views`), which exist only locally. → Verify with Air; if Air needs them, they are file relays of
  their own.
- **Where Air's hook settings travel in ACP has not been observed.** → Verify on the ACP stream. If they are not
  in the messages `air acp` reads, chats run without Air's hooks.
- **The adapter hands a chat's MCP servers and settings to Claude on its command line** when it is told which
  `claude` to run, where the remote's other users can read them. → Run the Claude that ships with the adapter, or
  accept it on a remote that is not shared.
- **A chat's MCP server may name a local program**, which the remote does not have. → The server fails to start on
  the remote and the chat goes on without it. A server Air serves over the ACP connection itself is carried like
  any other message.
- **A held hook call does not outlast Claude's hook timeout**, and how long Claude waits for a tool or MCP call is
  not known. → Measure before holding calls to local ports.
- **A relay leased from another workspace is paused or removed by the workspace that gives up its last lease**,
  from that workspace's workers, not the owner's. → No case in this change borrows across workspaces. Guard it
  when a case appears.
- **A linked worktree's pointer files hold paths.** → They resolve on both workstations only as
  [relative paths](../../../docs/air-integration.md#mirrors-cover-roots-worktrees-resolve-by-path).
- **A Detached workspace shows nothing locally** until the next attach. → Accepted: a client that wants the
  files attaches.
- **The agent program's IDs are taken for Air's chat IDs.** Locating a chat and listing chats assume that the
  adapter uses Claude's session UUID as the ACP session ID. → Verify on the ACP stream.
- **Reopening a chat marked done gets an error for its `_session/unarchive`**, which names a chat no project holds
  any more. → Unguarded in this change.
- **A chat opened, closed or marked done in a subdirectory of a project with a chat shown gets an error.** It asks
  for the same workspace's adapter a second time, which is refused; `air acp` goes on serving every other chat.
  → Unguarded in this change.
- **A question asked while a project has no chat shown reaches Air before a new chat is open.** It waits in the
  adapter's stream and is delivered when a chat of the project opens, ahead of that open's answer. → Unguarded in
  this change.
- **An adapter whose chats were only hidden runs on.** Its workspace's relays stay paused until a "mark done"
  leaves none of its conversations running. → Accepted: a paused relay costs a Mutagen session and nothing
  travels on it.

## Open Questions

- **Which ACP version does Air ask for?** The adapter serves v1 and the v2 preview. They differ in how a chat is
  reopened: v1 with `session/load`, which replays and ends the replay with its answer; v2 with `session/resume`
  and a `replay_complete` update. Hermod has to read the one Air uses.
- **Terminal mode has not been observed.** Switching Air to it still opened the chat UI. That Air starts the
  configured path under its own name is assumed.
- **`HERMOD_REMOTE` in terminal mode.** It has to be in Air's own environment (e.g. `~/.config/environment.d/`).
  Whether Air's terminal-mode setting can carry environment of its own is not known.
- **Subscription use.** Air ships the adapter with `--hide-claude-auth`; whether running it without that flag is
  within Anthropic's terms has to be settled before a release.
- The questions in [`docs/air-integration.md`](../../../docs/air-integration.md#open-questions) still stand.

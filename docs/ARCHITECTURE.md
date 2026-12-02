# Hermod — Architecture

This document describes **how Hermod is built**: the model, its components and their states, where each state is
stored, the packages and their layers, and the flows that drive the components. What a component's code declares
and how it carries a rule out are in the package's own documentation.

Hermod is small on purpose. It composes Mutagen, ssh and tmux, and for JetBrains Air the Claude ACP adapter, into
one command. It keeps no second copy of any state: each state has one store, which is read every time the state is
needed ([Storage](#storage)).

## The model

> A **session** attaches a local client to a **workspace** on a remote: the **relays** that carry files, stdio and
> calls between the two workstations, and the **workers** that keep running there when the client is gone.

```mermaid
flowchart LR
    subgraph L["LOCAL workstation"]
        client["client<br/>you, Air's terminal, Air's chat UI"]
        lfiles["directories"]
        lport["a port"]
        session
    end
    subgraph W["workspace: one project on one remote"]
        fs["FS relay"]
        net["Net relay"]
        io["IO relay"]
    end
    subgraph R["REMOTE workstation"]
        rfiles["directories"]
        rport["a port"]
        worker
    end
    client <-->|stdio| session
    lfiles <-->|syncs changes| fs
    net -->|forwards| lport
    rfiles <-->|syncs changes| fs
    worker <--> |reads & writes| rfiles
    worker --> |calls| rport
    rport -->|forwards| net
    io <-->|stdio| worker
    session <-->|stdio| io
```

## Components

From the one that drives a command down to what everything runs on. Each component is described in its own terms
and in terms of the components below it, never of those above, and one package represents it.

### Proxy

A proxy stands between an ACP client and an agent: to the client it is the agent, and to the agent it is the
client. It is how Hermod serves its features over ACP: it routes each chat to the connection of the agent it is
handed, which runs the chat in a [session](#session) of the chat's project, and holds what the client sees of each
chat. Nothing records it, and it lasts as long as the client's connection.

- **It routes by meaning alone.** It gives each message one of a few meanings (start the connection, list the
  chats, open, suspend or close a chat, or pass through) and routes by that. Which method has which meaning is the
  wire format's.
- **It knows no project and no path.** Where a chat runs, and how its paths map, is the agent's connection's,
  through its sessions.
- **Each chat has a state**, which decides what of the agent's output for it reaches the client:

| State     | The client waits on it | The agent's output for the chat                                                       |
|-----------|------------------------|---------------------------------------------------------------------------------------|
| Unopened  | no                     | dropped: the adapter replays it when the chat is opened                               |
| Opening   | yes                    | sent to the client                                                                    |
| Open      | yes                    | sent to the client                                                                    |
| Suspended | no                     | a question is held until the chat is opened again; anything else is dropped, and replayed then |
| Closed    | no                     | none: the proxy no longer holds the chat                                              |

```mermaid
stateDiagram-v2
    [*] --> Unopened: a chat the connection found
    Unopened --> Opening: open
    Unopened --> Unopened: suspend
    Opening --> Open: the open is answered
    Opening --> Opening: open
    Open --> Opening: open
    Opening --> Suspended: suspend
    Open --> Suspended: suspend
    Suspended --> Suspended: suspend
    Suspended --> Opening: open
    Unopened --> Closed: close
    Opening --> Closed: close
    Open --> Closed: close
    Suspended --> Closed: close
    Closed --> [*]
```

Any other event is an error, which ends the serving.

### Session

A session is one attachment of a client: a local Hermod process that holds the relays of one workspace connected
and joins the client to one of that workspace's workers. Nothing records it, and it has no states: while it exists
it is attached.

- **It decides.** A session reads the worker's state and, when the worker runs an agent, the agent's, and chooses
  from the pair: start, resume, join, or refuse.
- **It delegates to an agent.** It asks the agent about conversations, and has the agent start one in a worker the
  workspace hosts: the agent runs, the workspace hosts. Nothing below a session knows what a conversation is.
- **It leases what it uses.** A session takes a lease on every relay it uses, through the workspace, and those
  leases end with it.
- **Leaving ends only the session.** A session ends when its client leaves (a closed terminal, a closed chat tab,
  a lost connection), when the worker exits, or when the process dies. The worker runs on, and so does its agent.
- **One per workspace in use.** `hermod attach` and the stand-in hold one session. `hermod air acp` holds one for
  every project with a chat shown, each joined to the project's ACP adapter rather than to one conversation
  ([Chat](#chat-hermod-air-acp)).

### Workspace

A workspace is the relays and the workers of one project on one remote. Its identity is the remote and the
project's root directory, so it is neither created nor removed: a project Hermod has never touched, or has finished
with, has an Empty workspace. It is the only component that puts relays and workers together.

- **One name.** It names its relays and tags its workers after itself, so everything of one project on one remote
  is found again by that name ([Names and tags](#names-and-tags)).
- **Relays are connected and detached together.** Attaching takes a lease on each relay for the caller, and
  detaching gives them up.
- **Its workers keep its relays.** On detach the workspace reads its workers. While one remains, it suspends the
  leases and the relays stay Disconnected; with none left, it releases them and the relays are removed. Workers
  that cannot be read count as running, which never removes something in use.
- **The path map.** The two ends of its FS relays are the map between local and remote paths
  ([How relays enter a workspace](#how-relays-enter-a-workspace)).

| State    | Meaning                                                                         |
|----------|---------------------------------------------------------------------------------|
| Empty    | No relay and no worker.                                                         |
| Detached | It has a worker or a relay, and no relay of it is leased: they are Disconnected. |
| Attached | A lease is held on its relays: they are Connected.                              |

The state is computed from the relays and workers every time and never kept.

```mermaid
stateDiagram-v2
    [*] --> Empty
    Empty --> Attached: its relays are connected for the first time
    Attached --> Detached: last lease is suspended, a worker remains
    Detached --> Attached: its relays are connected
    Attached --> Empty: last lease is released, no worker
```

### Relay

A relay is one channel between the two workstations, identified by its kind and its two ends. Three kinds share one
set of states:

| Kind | Carries                                                       | Mechanism                         | What Disconnected buffers, and where          |
|------|---------------------------------------------------------------|-----------------------------------|-----------------------------------------------|
| FS   | files between two directories                                 | a Mutagen session, `two-way-safe` | file changes, on each side's disk             |
| IO   | the stdin, stdout and stderr of one process on the remote     | copies over ssh                   | what the process writes, in its [worker](#worker) |
| Net  | calls from a remote port to a local address, optionally filtered | `ssh -R` to a local listener   | nothing ([Leases](#leases))                   |

| State        | Meaning                                                                                    |
|--------------|--------------------------------------------------------------------------------------------|
| Absent       | No relay: nothing is exchanged and nothing is buffered.                                    |
| Disconnected | The relay exists and delivers nothing. Each end accepts what arrives there and buffers it. |
| Connected    | At least one lease is held: both ends exchange continuously.                               |

```mermaid
stateDiagram-v2
    [*] --> Absent
    Absent --> Connected: first lease (the relay is made)
    Connected --> Disconnected: last lease is suspended
    Disconnected --> Connected: a lease is taken (the buffers are delivered first)
    Connected --> Absent: last lease is released (an FS relay is flushed first)
```

A relay changes state only when its last lease is given up; nothing disconnects or removes it directly. A relay
also says when it stops serving on its own, such as an FS relay whose Mutagen session was terminated by hand, and
that ends the session holding it.

#### Leases

A lease is a claim that a relay delivers. A relay counts its leases and knows nothing else about who holds them or
why.

- **A lease is a lock the kernel holds.** It is a shared lock on a local file per relay, held by a live Hermod
  process. A killed process holds no lock, so no lease is ever left behind.
- **The holder says how it is given up.** *Suspend* leaves the relay Disconnected when it was the last lease;
  *release* removes it, flushing an FS relay first.
- **The last one out settles.** Giving up a lease tries to take the lock exclusively, without waiting. Only the
  process that gets it acts on the relay; otherwise other leases remain and the relay is left as it is.
- **Only a lease given up settles a relay.** A relay whose last holder died stays Disconnected until it is next
  connected, and the lease taken then decides again.
- **A Net relay is never Disconnected.** Its local end is a listener inside the process that connected it, so
  nothing could buffer for it: suspending its last lease removes it, as releasing does.

A lock was chosen over a local daemon that owns the relays because not every Hermod command has a process that
outlives it to be one.

### Worker

A worker is one process on the remote that outlives whoever started it: a tmux session running a command. It is
identified by a key its caller chooses, carries the tags its caller gives it, and knows nothing about what the
process is or who it is for.

| State   | Meaning                                                                 |
|---------|-------------------------------------------------------------------------|
| Absent  | No tmux session under the key.                                          |
| Running | The process is alive.                                                   |
| Exited  | The process failed; its pane is kept to show the error and exit status. |

```mermaid
stateDiagram-v2
    [*] --> Absent
    Absent --> Running: start
    Running --> Absent: clean exit, or close
    Running --> Exited: failed exit
    Exited --> Absent: remove
```

A worker offers its process's stdio in one of two forms, fixed when it starts. Each buffers what the process writes
while nobody reads:

| Form        | How the stdio is reached                        | Buffered in   |
|-------------|-------------------------------------------------|---------------|
| Terminal    | joining the tmux session on a tty               | tmux's screen |
| Line stream | writing whole lines to it, reading its logs     | the logs      |

Everything a worker runs on the remote is a script Hermod sends with the command, so nothing of Hermod's is
installed there.

### Agent

An agent is two things under one name: one conversation of an agent program, and the contract that program offers.
A conversation is identified by the program's own session ID. Claude Code is the one implementation.

| State   | Meaning                                                                                                      |
|---------|--------------------------------------------------------------------------------------------------------------|
| Running | The agent program lists the conversation as running: it works on the last message or waits for the next one. |
| Stopped | The conversation was ended, or the program exited. Its transcript stays and can be resumed.                  |

```mermaid
stateDiagram-v2
    [*] --> Stopped
    Stopped --> Running: the agent program starts or resumes the conversation
    Running --> Stopped: it is asked to end, or the program exits
```

A conversation's state does not depend on whether anyone reads its output: a Running conversation with no reader
stays Running and waits.

The contract is behaviour: an agent lists the conversations of a directory, looks one up, says the process that
starts or resumes one, says where the program keeps its transcripts, and reads and rewrites the hooks of its
settings. Serving a chat client through the program's ACP adapter is a separate, optional contract. An agent starts
nothing itself: a worker the workspace hosts runs the process it says.

### Workstation

A workstation is a machine with a shell: the **local** one, where the client and Hermod run, and the **remote**,
where the work runs. Hermod reaches both by running commands, and a command may be printed instead of run (dry
run); commands that only read a state always run.

| Workstation | What is there                                                                                       |
|-------------|-----------------------------------------------------------------------------------------------------|
| Local       | the client, the Hermod process, the Mutagen daemon, the lease locks, the listener of every Net relay |
| Remote      | the project's directories, the tmux server, the agent program and its adapter, each worker's files   |

Hermod runs no process of its own on the remote: everything there is tmux, the agent program, or a script a worker
was started with.

## Storage

Every state has one store and is read from there every time it is needed. Hermod keeps no second copy, so there is
nothing to drift, and no local database of sessions, workspaces or chats.

| State                                              | Stored in                               | Read by       |
|----------------------------------------------------|-----------------------------------------|---------------|
| Which FS relays exist, their ends and whether they sync | Mutagen, by label                  | Relay         |
| Which workers exist, their state and workspace     | tmux on the remote, by tag              | Worker        |
| Which conversations exist, where, and whether they run | the agent program on its workstation | Agent         |
| A relay's leases                                   | the kernel, as locks on local files     | Relay         |
| What a Disconnected IO relay buffers               | tmux's screen, or a worker's logs       | Relay         |

The only files Hermod writes itself are the lock files, which hold nothing, a worker's directory on the remote,
which holds what its process was started with ([A worker's directory](#a-workers-directory)), and the
[logs](#logs), which nothing reads back.

## Packages

Each group of the [dependencies](#package-dependencies) is a directory: `cmd/`, `internal/adapters/`, and
`internal/core/` with `application/`, `domain/` and `foundation/` under it.

| Package     | Group       | Represents                                                                       |
|-------------|-------------|----------------------------------------------------------------------------------|
| `cmd`       | —           | the commands and the composition root: the only package that reads arguments, environment and streams, makes a root context and builds the adapters |
| `git`       | adapters    | the developer's git facts, read-only                                             |
| `logfile`   | adapters    | Hermod's own log files: rotated by size, written by several processes at once    |
| `acp`       | adapters    | the ACP wire format: every message parsed in full into a type of its own, or rejected |
| `air`       | adapters    | JetBrains Air's own facts: `acp.json`, the stand-in link, its hook endpoint, its own ACP messages |
| `claude`    | adapters    | Claude Code: its command line, files, settings and ACP adapter                   |
| `shell`     | adapters    | how a command runs (real or dry run), the library the other adapters build on; the only package that starts a process; the local [Workstation](#workstation) as a run once's `Runner` |
| `openssh`   | adapters    | the remote [Workstation](#workstation) over ssh: the ssh and login wrappers, the hosts the user's ssh configuration names, a Net relay's forward and a run once |
| `tmux`      | adapters    | the remote's workers as tmux sessions, reached over ssh, and the scripts each runs there |
| `mutagen`   | adapters    | the FS relays' syncs as Mutagen sessions of the local daemon                     |
| `session`   | application | [Session](#session): decides from the agent's and the worker's states            |
| `proxy`     | application | [Proxy](#proxy): between an ACP client and an agent, routing each chat           |
| `workspace` | domain      | [Workspace](#workspace): the only package that puts relays and workers together, and names them; a run once as the `Runner` port |
| `relay`     | domain      | [Relay](#relay) and its [leases](#leases); what an FS and a Net relay need as the `Syncs` and `Forwards` ports |
| `worker`    | domain      | [Worker](#worker): its model, and the remote it needs as the `Remote` port       |
| `agent`     | domain      | [Agent](#agent): the contract an agent program offers                            |
| `pathmap`   | foundation  | the map between local and remote paths, on strings and JSON                      |
| `serder`    | foundation  | values as bytes and back                                                         |
| `fsm`       | foundation  | the state pattern                                                                |
| `envs`      | foundation  | variables as `KEY=VALUE` pairs                                                   |
| `secret`    | foundation  | a value that must not be printed                                                 |
| `iosync`    | foundation  | a writer several goroutines share                                                |
| `loglines`  | foundation  | a log between lines of text and `log/slog` records                               |

### Package dependencies

`cmd` builds everything and imports anything; nothing imports it but `main.go`. An **adapter** imports the
**core**, and the core imports no adapter: where the core needs an adapter's work, it declares an interface and the
adapter implements it. An adapter may build on a lower one: every command runs through `shell`, and every one that
reaches the remote through `openssh`. Inside the core a package imports only its own layer or a lower one. The **domain** layer
holds the components, the **application** layer drives them for one command, and the **foundation** is what they
are built on. `proxy` imports nothing of Hermod's but `fsm`: what it routes to is the agent it is handed.

```mermaid
flowchart TD
    cmd
    subgraph adapters["Adapters"]
        git
        acp
        air
        claude
        tmux
        mutagen
        openssh
        shell
        logfile
    end
    subgraph core["Core"]
        subgraph app["Application"]
            session
            proxy
        end
        subgraph domain["Domain"]
            workspace
            worker
            relay
            agent
        end
        subgraph foundation["Foundation"]
            envs
            secret
            pathmap
            serder
            fsm
            iosync
            loglines
        end
    end
    cmd --> git
    cmd --> logfile
    cmd --> acp
    cmd --> air
    cmd --> claude
    cmd --> tmux
    cmd --> mutagen
    cmd --> openssh
    cmd --> session
    cmd --> proxy
    acp --> proxy
    air --> acp
    claude --> acp
    claude --> session
    claude --> proxy
    claude --> agent
    claude --> workspace
    git --> shell
    session --> workspace
    session --> agent
    session -->|filter| relay
    proxy --> fsm
    workspace --> relay
    workspace --> worker
    tmux --> worker
    tmux --> openssh
    mutagen --> relay
    mutagen --> openssh
    openssh --> relay
    openssh --> workspace
    openssh --> shell
    shell --> workspace
    domain --> foundation
```

## Flows

### Attach: `hermod attach`, and `claude` on a terminal

`hermod attach` runs its command, whatever it is, as a long-running process in a worker named after the directory.
Started as `claude`, Hermod reads Claude's command line once to choose the session:

| Claude's command line | The session |
|-----------------------|-------------|
| a subcommand (`auth`, `mcp`, …), `--version`, `--help`, or `-p` with no session | [runs once](#run-once) |
| `--session-id <uuid>`, `--resume <uuid>` | a conversation's worker, and an FS relay of Claude's transcripts |
| anything else | a worker, as `hermod attach` runs one |

A conversation needs a terminal on the caller's side: a program holds one through `hermod air acp`. Every session
that keeps a worker runs these steps:

1. **Open the workspace.** Find [the workspace the directory belongs to](#which-workspace-a-directory-belongs-to),
   connect the FS relay that covers the directory, and flush it. The path map is fixed for the run.
2. **Read the states** of the worker and, for a worker that runs an agent, of its conversation.
3. **Decide.**

   | Agent   | Worker            | Action |
   |---------|-------------------|--------|
   | Running | Running           | attach |
   | Running | Absent            | refuse: it runs outside Hermod, and a start would be a second copy |
   | Stopped | Running or Exited | remove the worker, then decide as Absent |
   | Stopped | Absent            | start, with the caller's arguments as given |

   A worker that runs no agent has only the worker column: Absent starts it, Running attaches, Exited is removed
   first. Whether a Stopped conversation can be resumed is the agent program's to say.
4. **Start**, when decided. The relays the start needs, such as the transcripts', are connected and flushed first,
   so the agent finds its files on the remote. The agent then starts in a worker the workspace hosts, in the
   directory's remote path, its arguments mapped to the remote.
5. **Attach.** The remaining relays, the IO relay to the worker among them, are connected: the client now works in
   the worker. What the session set up without, such as a Net relay whose remote port is taken, is a warning: it is
   logged as found and shown on the worker's screen once joined, since that screen hides the log. A strict attach
   stops on a warning before it joins instead, and detaches as a failed attach does; a worker the attach started
   itself, rather than joined, is closed, so the stop leaves no worker nobody joined.
6. **Detach.** Stdin EOF, a signal, a dropped connection or a relay that stops serving ends the attach, and the
   session [detaches](#detach) the workspace within the teardown deadline ([Shutdown](#shutdown)). The worker
   keeps running, and Hermod exits at once.

```mermaid
sequenceDiagram
    participant client
    participant session
    participant agent
    participant workspace
    participant relay
    participant worker
    client ->> session: attach
    session ->> workspace: open (remote, directory)
    workspace ->> relay: connect and flush the project's FS relay
    session ->> workspace: the worker's state
    opt the worker runs an agent
        session ->> agent: the conversation's state
    end
    Note over session: decides from the two states
    opt start
        session ->> workspace: connect the relays the start needs
        session ->> agent: start, hosted by the workspace
        agent ->> worker: runs in a new worker
    end
    session ->> workspace: attach the client
    workspace ->> relay: connect the IO and Net relays
    Note over client,worker: the client works in the worker
    session ->> workspace: detach
```

### Run once

A call that ends by itself, such as `claude auth status` or Air's read of Claude's settings, runs on the remote
under the login shell with the caller's stdio, and Hermod exits with its code. It runs in the directory's remote
path when that exists, else in the remote user's home. No worker starts and no relay is made, connected or
leased: the workspace is only looked up.

### Detach

Detaching gives up every lease the process holds on the workspace's relays, suspending or releasing them as the
[workspace's workers](#workspace) decide. Every error met is reported, and the other leases are given up all the
same.

Relays left Disconnected stay so when their last worker then exits on its own, since only a lease given up settles
a relay. The next session that attaches the workspace and detaches finds no worker, and releases them.

### Close

Closing a worker ends its process with SIGHUP, so an agent saves its transcript. The workspace connects its relays
first, so the decision cannot race another session, then closes the worker and [detaches](#detach): with another
worker left the relays stay, and with none they go. An Exited worker is removed instead, in the same steps.

```mermaid
sequenceDiagram
    participant session
    participant workspace
    participant worker
    participant relay
    session ->> workspace: close (worker)
    workspace ->> relay: connect each relay (a lease while it decides)
    workspace ->> worker: close
    workspace ->> worker: is another worker left?
    alt another worker is left
        workspace ->> relay: suspend each lease
    else none
        workspace ->> relay: release each lease (FS relays flushed first)
    end
```

### Chat: `hermod air acp`

A chat client holds one ACP connection for every chat of every project. `hermod air acp` serves it for one remote:
each project's chats run in one ACP adapter on the remote, a line-stream worker of the project's workspace, and
Hermod routes the client's connection between them through a [proxy](#proxy). It translates nothing: the adapter
speaks to Claude.

#### Proxy, connection and chats

| Level      | Is                                                         | Decides                                                       |
|------------|------------------------------------------------------------|---------------------------------------------------------------|
| proxy      | the one client connection                                  | [Proxy](#proxy)                                               |
| connection | the agent's: an adapter in the remote's home, and the projects | which adapter answers a list or runs a chat, and when a project is attached, given up, or its adapter ended |
| chat       | one conversation, in its project's adapter                 | nothing: its adapter runs it                                  |

The connection knows nothing of what the client shows.

```mermaid
flowchart LR
    client["chat client"] <--> proxy
    proxy <-->|hello, lists| conn["agent's connection"]
    proxy <--> c1["chat"]
    proxy <--> c2["chat"]
    proxy <--> c3["chat"]
    conn <--> home["adapter in the remote's home"]
    c1 --- pa["project A: its adapter"]
    c2 --- pa
    c3 --- pb["project B: its adapter"]
```

- **What names no chat** (the connection start and the chat lists) is answered by an adapter in the remote's home,
  which serves no project and starts no workspace. Lists come from the agent program on the remote, with paths
  mapped, so each remote's agent in Air lists only that remote's chats.
- **A chat runs in its project's adapter.** Opening a chat attaches its project, starting the adapter when none
  runs; a chat that only names its ID is found in the agent program, which knows each conversation's directory.
  Hermod keeps no record of chats.
- **Paths are mapped on every message**: to the remote's on the way to an adapter, back to the local ones on the
  way to the client, by the project's path map.
- **Each hop numbers its own requests.** A request passed on is a new request on the next connection, and its
  answer returns to the asker under the asker's ID, so adapters that number alike never meet on the client's
  connection. A cancel follows its request the same way.
- **The agent acts on the remote only.** The client's `fs` and `terminal` capabilities are withheld from the
  adapters, so every file and command is the remote's, and the FS relay carries the result.
- **Hiding a chat leaves it running.** Closing a tab or quitting the IDE suspends the chat: Hermod answers it and
  the adapter never sees it, since the adapter would end the chat. When a project shows no chat, its workspace
  detaches and the adapter runs on: its stdin is a line stream, so its connection never ends.
- **Marking a chat done ends it.** That reaches the adapter, which ends the chat. When it leaves the project with
  no chat shown and no conversation running, the adapter worker is [closed](#close).
- **A load needs no workspace.** The client loads a chat to show its history. The home adapter replays it, and the
  project is attached only when the client then acts on the chat, which is first resumed in the project's
  adapter. A chat never runs in two adapters.

#### The client's connection

```mermaid
sequenceDiagram
    participant Air
    participant proxy
    participant conn as agent's connection
    participant home as adapter in the remote's home
    participant session
    participant adapter as a project's adapter
    Air ->> proxy: initialize
    proxy ->> conn: connect
    conn ->> home: start, then initialize without fs and terminal
    home -->> Air: its handshake
    Air ->> proxy: session/list (a directory)
    proxy ->> conn: the list
    conn ->> home: session/list, the directory mapped to the remote
    home -->> Air: the chats, mapped back
    Air ->> proxy: session/new (a directory)
    proxy ->> conn: the chat's project
    conn ->> session: attach the project's adapter worker
    opt the attach started it
        conn ->> adapter: initialize, which must offer what Air was told
    end
    proxy ->> adapter: session/new, paths mapped to the remote
    adapter -->> Air: answers and updates, paths mapped back
    Air ->> proxy: session/close (a hidden tab)
    proxy -->> Air: answered, not passed to the adapter
    opt the project shows no chat
        conn ->> session: detach, the adapter runs on
    end
    Air ->> proxy: _session/archive (mark done)
    proxy ->> adapter: the adapter ends the chat
    opt no chat shown and no conversation running
        conn ->> session: close the adapter worker
    end
    Air ->> proxy: stdin EOF or SIGTERM
    proxy ->> conn: every project detaches within the teardown deadline
```

### Shutdown

`cmd` makes the two contexts every command runs and tears down under; every context below it is derived from one
it is handed.

| Context  | Ends                                                                                   | Bounds                                     |
|----------|----------------------------------------------------------------------------------------|--------------------------------------------|
| run      | at the first SIGINT, SIGTERM or SIGHUP                                                 | the command's work: an attach, a chat connection |
| teardown | at its deadline, counted from the start of the teardown or the first signal, whichever is first, or at a second SIGINT or SIGTERM | giving up what the run holds: detaching, the last lines written to the client |

SIGHUP is a closed terminal. It never ends a teardown, since one hangup arrives more than once: the shell passes it on
to its jobs and the kernel sends it again as the shell exits. The ssh attached to the terminal dies of the same
hangup; the detach reads which workers remain over connections of its own, and a write to the gone terminal fails
only that write. Under nohup, which ignores SIGHUP, Hermod leaves it ignored.

A terminal's attach outlives the run and ends in the teardown, as a detach from the keyboard does, since ssh and
tmux undo what they set on the terminal only when the client detaches. Giving up the IO relay's lease detaches the
attach's tmux client over a connection of its own, finding it by a mark the client carries in its environment, so
another terminal joined to the same worker stays: tmux resets mouse tracking and the alternate screen, and the ssh
exits on its own, restoring the tty's mode. An attach still running 5 s later, or when the teardown is cut, is sent
SIGTERM, which ssh handles by restoring the tty, and is killed 2 s after that. As a last guard, `cmd` puts back the
attributes the terminal on stdin had when Hermod started, when they changed.

The deadline is `--teardown-timeout`, else `HERMOD_TEARDOWN_TIMEOUT`, else 10 s. What it cuts is abandoned: the
kernel unlocks the process's leases, its FS and IO relays are left Disconnected, its Net relays end with it, and
the next session settles them.

## Mechanisms

### Which workspace a directory belongs to

Decided once, when a session starts:

1. the workspace whose project FS relay covers the directory;
2. else, for a linked git worktree, the workspace that covers its main working tree, where the worktree gets an FS
   relay of its own;
3. else a new workspace, whose project FS relay joins the directory to the corresponding remote path. A root that
   holds existing roots gets one too, with a warning: the inner workspaces stay, so their files are carried twice.

### How relays enter a workspace

A relay is its two ends, so the same two ends are never joined twice: a session that needs a relay already there
leases it.

| Relay | Added for | Shared by the workspace's sessions |
|-------|-----------|------------------------------------|
| FS, the project | the workspace itself | yes |
| FS, another directory | a directory outside the project relay, or a place a start needs, such as Claude's transcripts | yes |
| Net | an agent's hooks aimed at the client, or the user's `-R` | no: its listener is inside one process |
| IO | each worker | no: one per worker, and a line stream takes one reader at a time |

- **The path map.** The (local root, remote root) ends of a workspace's FS relays are its path map. A path is
  mapped by the root that is its longest prefix at a path-segment boundary; a path under no root is left as it is.
  Paths cross between the workstations in a worker's arguments, ACP messages, hook bodies and the files
  themselves, and the first three are mapped by the one map the fourth defines.
- **An FS relay never picks a winner.** Edits on either side reach the other, and a file changed on both sides is
  left as a Mutagen conflict for the developer to settle.
- **Mutagen is the registry of FS relays.** Which local roots are on a remote, and where, are the ends of the FS
  relays Mutagen lists under the remote's label.

### Names and tags

Everything of a workspace is found again from its name, with the tool that owns it:

| Thing | Name | Tags |
|---|---|---|
| Workspace | the name of its project FS relay | — |
| FS relay (Mutagen, local) | `hermod-<project>-<hash>`: the local end's base name, and a hash of the remote and both ends | labels `hermod-remote`, `hermod-workspace` |
| Worker (tmux, remote) | `hermod-<uuid>` for a conversation, `hermod-acp-<project>-<hash>` for an adapter; a plain `attach` keeps its name | options `@hermod-workspace`, `@hermod-origin` |
| Log of a project (local) | the workspace's name, `.log` | `pid`, `command`, `project` on every line |
| Log of a worker's own output (local) | `~/.cache/hermod/air/<worker key>.log` | — |

- **The hash tells relays apart.** One project attached to two remotes has a relay to each, and two projects of
  one base name have one each. Connecting a relay checks its remote end first.
- **Origin** is the machine a worker was started from: its hostname, or `HERMOD_ORIGIN`; empty leaves the tag out.
- **The agent's own session name is not Hermod's to set**: a conversation Hermod runs is recognized by its worker.

### A worker's directory

Each worker has a private directory on the remote holding what its process was started with and nothing that
decides a state: its variables, the agent's rewritten settings and MCP configuration, the hooks' port and token,
and, for a line stream, its FIFO and logs.

- **Only declared variables reach the remote.** The agent takes from the caller's environment only the variables
  it declares, with the git identity, so a local credential never travels by default.
- **Secrets never sit on a command line.** They reach the remote only inside this directory, written over ssh
  stdin, or on the worker's own stdin.
- **Setup leaves stdin for the worker.** No setup command reads the caller's stdin, so a client that writes its
  first message at once reaches the agent.

### Line streams

A line-stream worker reads its stdin from a FIFO its tmux session holds open, so the process never sees end of
input, and appends its stdout and stderr to logs. Attaching tails the logs and copies the client's input into the
FIFO one whole line at a time, so a connection dropped mid-line never hands the process part of a message. What
the process writes while nobody is attached waits in the logs for the next attach.

### Hooks

An agent's hooks reach the local client through a Net relay and a filter. The agent's settings are rewritten so
each hook aimed at the client calls a port on the remote with a token of the worker's own; hooks to any other
local endpoint are left out. The filter passes only calls with that token and to the routes it aimed, maps the
paths in their bodies, and forwards them with the client's current token.

- **The client's secrets stay local.** Air's hook token changes with every IDE run and never reaches the remote.
- **A running agent's settings stay valid** across reattaches and IDE restarts, since its port and token are the
  worker's and are recorded in its directory.
- **A token of the worker's own is needed** because a loopback port on a shared remote is reachable by every user
  there.
- **Hooks reach the client only while attached.** A hidden agent's hook calls fail, which Air's hooks treat as
  passing.

## The command-line seam

`cmd` is the only package that reads the process: its arguments, its environment, its streams and the name it was
started under. It resolves each value once, an argument winning over its variable, builds what the command needs,
and calls one use case. Started as `claude`, the binary builds what `hermod attach -- claude ARGS…` builds. Nothing
below `cmd` reads the environment.

Started as `claude`, stdout belongs to Claude's caller: all of Hermod's own output goes to stderr, to the log of
the worker's own output and to the project's [log](#logs).

## Logs

Every Hermod process logs with `log/slog` to the stream it reports on, as it always has, and to files in one
directory shared by every Hermod process: one per project, named as its workspace, and a general one, `hermod.log`,
for what concerns no single project, such as each process's start and end, `air acp`'s connection to the client
and `air configure`. `cmd` resolves the directory, the size limit, the number of rotated files kept and the level
from the environment, and attaches the process's PID and command to every line once, with `With`.

- **A session logs to its project once it knows it.** It is handed a log and a way to the project's log by the
  workspace's name; after the workspace opens, what it logs goes to the project's. A served program's log reaches
  its caller with the server's readiness, so the project's ACP connection logs there too.
- **The stream keeps its lines.** A command's stream gets each line at the info level and above as the message
  alone; the file gets every line at the level asked for, with its time, level and fields.
- **The debug level traces ACP.** A connection logs every message it reads and writes with its peer, method, ID
  and chat, what it carries encoded with each field tagged `secret` masked as a `secret.Token` prints. A line it
  drops is logged by its size, never its content.
- **Writers share a file without a lock per line.** Each file is opened with `O_APPEND` and a line is written whole
  in one `write`, so lines of several processes interleave whole. A writer that sees the file past its limit, by
  `fstat`, takes `flock` on it to rotate, and rotates only when the path still names that file; one that finds the
  path naming another file reopens it before it writes. A library that counts its own writes would rotate late
  under several writers, and keep writing into the renamed file.
- **A worker's own output stays in its own log.** What the stand-in prints of a terminal session and what an
  adapter writes to its stderr are the worker's output, kept under `~/.cache/hermod/air/` by the worker's key:
  they are no lines of Hermod's.

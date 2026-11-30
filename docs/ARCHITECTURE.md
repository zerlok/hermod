# Hermod — Architecture

This document describes **what Hermod is built from**: its components and their states, the packages, the types and
interfaces each package declares, and which package calls which in every flow.

Hermod is small on purpose. It composes Mutagen, ssh and tmux, and for JetBrains Air the ACP adapter, into one
command. It keeps no second copy of any state: each state has one store, which is read every time the state is
needed. [Storage](#storage) lists the stores, most of them the tools' own.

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
%%    session -->|leases and connects the relays of| W
    lfiles <-->|syncs changes| fs
    net -->|Forwards| lport
    rfiles <-->|syncs changes| fs
    worker <--> |Reads & Writes| rfiles
    worker --> |Sends net|rport
    rport -->|Forwards| net
    io <-->|stdio| worker
    session <-->|stdio| io
```

## Components

The components of the model, from the one that drives a command down to what everything runs on. Each section
describes its component in its own terms and in terms of the components below it, never of those above. Every
component has a limited responsibility, and one package represents it.

### Session

A session is one attachment of a client: a local Hermod process that holds the relays of one workspace Connected
and joins the client to one of that workspace's workers. It is a running function of the `session` package.
Nothing records it, and it has no states: while it exists it is attached.

- **It decides.** A session reads the worker's state and, when the worker runs an agent, the agent's, and chooses
  what to do from the pair: start, resume, join, or refuse.
- **It delegates to an agent.** It asks the agent about conversations, and has the agent start one through an
  executor the workspace hosts as a worker: the agent runs, the workspace hosts. Nothing below a session knows
  what a conversation is.
- **It leases what it uses.** A session takes a connect lease on every relay it uses, through the workspace, and
  those leases end with it.
- **Leaving ends only the session.** A session ends when its client leaves (a closed terminal, a closed chat tab,
  a lost connection), when the worker exits, or when the process dies. The worker runs on, and an agent it runs
  stays Running.
- **One per workspace in use.** `hermod attach` and the stand-in hold one session. `hermod air acp` holds one for
  every project that has a chat open, each joining the workspace's ACP adapter rather than a conversation's
  worker ([Chat](#chat-hermod-air-acp)); the agent program says where any other chat belongs.

### Workspace

A workspace is the relays and the workers of one project on one remote. Its identity is the remote and the
project's root directory, so it is neither created nor removed: a project that Hermod has never touched, or has
finished with, has an Empty workspace. The `workspace` package represents it, and is the only package that puts
relays and workers together.

- **One name.** It names its relays and tags its workers after itself, so everything of one project on one remote
  is found again by that name.
- **Relays are connected and detached together.** Connecting takes a connect lease on each relay for the caller,
  and detaching gives them up.
- **Its workers keep its relays.** When the caller detaches, the workspace reads its workers. While one
  remains, it suspends the leases and the relays stay Disconnected; with none left, it releases them and the relays
  are removed. Workers that cannot be read count as running, which never removes something in use.
- **The path map.** The two ends of its FS relays, longest root first, are the map between local and remote
  paths.

| State    | Meaning                                                                                  |
|----------|------------------------------------------------------------------------------------------|
| Empty    | No relay and no worker.                                                                  |
| Detached | It has a worker or a relay, and no relay of its has a connect lease: they are Disconnected. |
| Attached | A connect lease is held on its relays: they are Connected.                               |

A workspace's state is computed from its relays and workers every time and never kept. Which root a directory
belongs to, and how relays enter a workspace, are in
[Which workspace a directory belongs to](#which-workspace-a-directory-belongs-to) and
[How relays enter a workspace](#how-relays-enter-a-workspace).

```mermaid
stateDiagram-v2
    [*] --> Empty
    Empty --> Attached: its relays are connected for the first time
    Attached --> Detached: last connect lease is suspended, a worker remains
    Detached --> Attached: its relays are connected
    Attached --> Empty: last connect lease is released, no worker
```

### Relay

A relay is one channel between the two workstations, identified by its kind and its two ends. The `relay`
package represents it, with its leases: three kinds behind one set of states.

| Kind | Carries                                                                  | Mechanism                                                        | What Disconnected buffers, and where            |
|------|--------------------------------------------------------------------------|------------------------------------------------------------------|-------------------------------------------------|
| FS   | files between two directories                                            | a Mutagen session                                                | file changes, on each side's disk               |
| IO   | the stdin, stdout and stderr of one process on the remote                | copies between local streams and a remote stdio it is handed     | what the process writes, at the remote stdio    |
| Net  | calls from a remote port to a local address, optionally through a filter | `ssh -R` to a local listener                                     | nothing: a Net relay goes from Connected to Absent |

Each relay has one of the following states, and its leases decide which:

| State        | Leases on the relay        | Meaning                                                                                    |
|--------------|----------------------------|--------------------------------------------------------------------------------------------|
| Absent       | none                       | No relay: nothing is exchanged and nothing is buffered.                                    |
| Disconnected | none: the last was suspended, or its process died | The relay exists and delivers nothing. Each end accepts what arrives there and buffers it. |
| Connected    | at least one connect lease | Both ends exchange continuously. The pace is the mechanism's and the network's.            |

```mermaid
stateDiagram-v2
    [*] --> Absent
    Absent --> Connected: first connect lease (the relay is made)
    Connected --> Disconnected: last connect lease is suspended
    Disconnected --> Connected: a connect lease is taken (the buffers are delivered first)
    Connected --> Absent: last connect lease is released (an FS relay is flushed first)
```

#### Leases

A lease is a claim on a relay. A relay counts its leases and knows nothing else about who holds them or why.

| Lease   | Claims that the relay | Is                                                                                                       | Ends when                                                                 |
|---------|-----------------------|----------------------------------------------------------------------------------------------------------|---------------------------------------------------------------------------|
| Connect | delivers              | a shared lock on the relay's lock file, `$XDG_RUNTIME_DIR/hermod/lease/<relay>`, held by a local process | the process suspends or releases it, or dies and the kernel unlocks it    |

Whoever holds a lease says how it is given up, and the relay acts on that only when it was the last:

| Giving up | The relay, when it was the last lease                          |
|-----------|----------------------------------------------------------------|
| Suspend   | stays, Disconnected: it exists and buffers                     |
| Release   | is removed, Absent; an FS relay is flushed first               |

- **No lease is left behind.** A lease is not a record someone must remember to delete: a killed process holds no
  lock.
- **The last one out settles.** A process that gives up a connect lease tries to lock the file exclusively,
  without waiting. If it gets the lock, no other connect lease is left: the relay disconnects or removes itself,
  as the holder chose.
- **Only a lease given up settles a relay.** A relay whose last lease was suspended, or whose process died, stays
  Disconnected until it is next connected, and the lease taken then decides again when it is given up.
- **A Net relay is never Disconnected.** Its local end is a listener inside the process that connected it, so
  nothing could buffer for it: suspending its last lease removes it, as releasing does.
- **A lease says when its relay stops.** An FS lease watches its Mutagen session, and reports when the session
  disappears.

A lock was chosen over a local daemon that owns the relays because not every Hermod command has a process that
outlives it to be one.

### Worker

A worker is one process on the remote that outlives whoever started it: a tmux session running a command. It is
identified by a key its caller chooses, and carries the tags its caller gives it. The `worker` package represents
it and knows nothing about what the process is or who it is for.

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

A worker offers its process's stdio in one of two forms, fixed when it starts. Each buffers what the process
writes while nobody reads:

| Form        | How the stdio is reached                                          | Buffered in        |
|-------------|-------------------------------------------------------------------|--------------------|
| Terminal    | joining the tmux session on a tty                                 | tmux's screen      |
| Line stream | writing lines to a FIFO and reading the process's appended logs   | the logs           |

### Agent

An agent is two things under one name: one conversation of an agent program, and the contract that program
offers. A conversation is identified by the program's own session ID. The `agent` package declares the contract
and `claude` implements it for Claude Code.

| State   | Meaning                                                                                                                  |
|---------|--------------------------------------------------------------------------------------------------------------------------|
| Running | The agent program lists the conversation as running: it works on the last message or waits for the next one.             |
| Stopped | The conversation was ended: it was asked to end, or the program exited. Its transcript stays and can be resumed.         |

```mermaid
stateDiagram-v2
    [*] --> Stopped
    Stopped --> Running: the agent program starts or resumes the conversation
    Running --> Stopped: it is asked to end, or the program exits
```

A conversation's state does not depend on whether anyone reads its output. A Running conversation with no reader
stays Running and waits.

The contract is behaviour. An agent performs its operations through a `shell.Executor` it is handed, and can:

- list the conversations of a directory and of the directories under it;
- look up one conversation: its directory and state, or that the program does not have it;
- start or resume a conversation through an executor it is handed for that start;
- say where the program keeps the state of a directory's conversations;
- read the hooks of its settings, and rewrite them through a function it is handed.

Serving a chat client is a separate, optional contract: start the program's ACP adapter through an executor it is
handed, and answer a client's connection start.

An agent is handed a path map and executors, and never learns which workstation an executor reaches or how.

### Workstation

A workstation is a machine with a shell: the **local** one, where the client and Hermod run, and the **remote**,
where the work runs. Hermod reaches workstations by running commands there using `shell`.

| Workstation | What is there                                                                                         |
|-------------|-------------------------------------------------------------------------------------------------------|
| Local       | the client, the Hermod process, the Mutagen daemon, the lock files, the listener of every Net relay   |
| Remote      | the project's directories, the tmux server, the agent program and its adapter, each process's logs    |

Hermod runs no process of its own on the remote: everything there is tmux, the agent program or a
[script](#remote-scripts) a process was started with.

## Storage

Every state has one store and is read from there every time it is needed. Hermod keeps no second copy, so there
is nothing to drift.

| State                                                   | Stored in                                                                     | Read with                                            | Read by                                                          |
|---------------------------------------------------------|-------------------------------------------------------------------------------|------------------------------------------------------|------------------------------------------------------------------|
| Which FS relays exist, their ends and whether they sync | Mutagen                                                                       | `mutagen sync list`, by label                        | **Relay**, asked by **Workspace**                                |
| Which workers exist, their state and workspace          | tmux on the remote                                                            | `tmux ls`, by tag                                    | **Worker**, asked by **Workspace**                               |
| Which conversations exist, their directories, and whether they run | the agent program                                    | the transcripts for which exist and where; `claude agents --json` for which run | **Agent**, asked by **Session**                                  |
| A relay's connect leases                                | the kernel, as locks on the relay's lock file on the local workstation        | trying to take the lock exclusively, without waiting | **Relay**                                                        |
| What a Disconnected IO relay buffers                    | tmux's screen, or the logs in the worker's directory on the remote            | joining the tmux session, or reading the logs        | **Relay**                                                        |

Two of these stores are files Hermod writes itself:

| File                  | Where                                   | Holds                                                                                        |
|-----------------------|-----------------------------------------|----------------------------------------------------------------------------------------------|
| A lock file per relay | local, `$XDG_RUNTIME_DIR/hermod/lease/` | Nothing: the state is the lock on it, which the kernel holds. The file itself may be left.   |
| A worker's directory  | remote                                  | A line stream's FIFO and logs, and the files the process was started with (its settings).    |

## Packages

| Package     | Represents                                           | Constraints                                                                                                                                                                                                      | Declares                                                                     |
|-------------|------------------------------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------------------------------------------------------------------------|
| `cli`       | the process's interface | The only package that reads the arguments, the environment and the process's streams, and the one place every variable Hermod reads is named. Builds everything a command needs from the other adapters and hands it into the core: the agent implementation and the chat server it serves through, the shells, the developer's git facts, the ACP connection and Air's own messages, and the contexts a command runs and tears down under ([Shutdown](#shutdown)): the only package that makes a root context. Decides nothing from a state. | the commands |
| `session`   | [Session](#session) | Decides from states what to do for a pair of agent and worker states. Reaches relays and workers only through `workspace` (`relay.Filter` excepted), and an agent only through `agent.Agent`. Three calls take the same options: `Attach` runs a command in a worker, `Serve` hosts a `Server`, a program that serves the caller over its stdio, in the workspace's one server worker, the way `Attach` hosts a conversation's worker, and `Run` runs a command once. Builds an agent's `Launch`: the caller's directory and paths as the remote has them, and the caller's files read where the caller is. Keeps nothing past the process. | `Attach`, `Serve`, `Run`, `AttachRequest`, `Server`, `ErrServed`, `ExitStatus` |
| `proxy`     | a chat client's one connection | Routes only: one loop waits on every side's channel (the client's, the agent's connection's, each chat's), and sends each message on to the side it is for: the client's hello and lists to the connection, a chat's messages to that chat's channel, found when it is not held yet, and every answer back to the side whose request it answers, under the token that request was sent with. Keeps what the client sees of each chat. Declares the messages it routes by what they mean to it (start the connection, list the chats, open, suspend or close a chat, or pass through) and the channels they travel on; never a wire format, a request ID, a path map or a workspace. Imports no package of Hermod's but `fsm`. | `Serve`, `Agent`, `Connection`, `Channel`, `Inbound`, `Outbound`, `Token`, `Message`, `Kind`, `Result`, `Handshake` |
| `workspace` | [Workspace](#workspace) | The only package that imports both `relay` and `worker`, and the one that names and tags them. Its state is computed on every call. | `Workspace`, `State`, `Members` |
| `relay`     | [Relay](#relay), [Leases](#leases) | The only package that takes a lock. FS runs the `mutagen` command; Net runs `ssh -R` and a listener in this process; IO copies between local streams and a remote stdio it is handed. The one place Mutagen's rules for a name and a label value are kept. | `Relay`, `State`, `Lease`, `Filter`, `Roots`, `Label`, `NameWord`; a constructor for each kind |
| `worker`    | [Worker](#worker)                                    | Lifecycle only: key, tags, state, start, close and remove, through `shell`'s tmux on the remote; builds no tmux command, and keeps each tag as a tmux user option. Does not know what its process is. Holds the [scripts](#remote-scripts) a worker starts with. | `Worker`, `State`, `Spec`, `Form`, `Stdio`, `List`                           |
| `agent`     | [Agent](#agent), the contract                        | Interfaces of behaviour, performed through a `shell.Executor` an agent is handed. No dependency but the foundation. | `Agent`, `State`, `Conversation`, `Launch`, `Hook`, `ErrUnknown` |
| `claude`    | [Agent](#agent), for Claude Code | The only package that knows Claude Code's arguments, files, settings format and ACP adapter program. Three parts: Claude as an agent; the [attach](#session) a `claude` command line asks for, as `session` options; and the `Server` that serves a chat client through Claude's ACP adapter ([Chat](#chat-hermod-air-acp)). Runs its commands through the `shell.Executor` it is built with, and a project's adapter through `session.Serve`. Decides which of the client's capabilities its adapters are offered; knows nothing of Air, ports or tokens. | `Agent` (implements `agent.Agent`; `AttachOptions`), `Server` (implements `proxy.Agent`) |
| `acp`       | the ACP wire format, and its messages as the proxy's | A JSON-RPC 2.0 connection, one message per line, that knows no method, numbers its own requests and writes every message as it is given. A registry of typed handlers, one Go type for each of ACP's messages, decodes and validates a message fully or rejects it, and gives each the `Kind`, chat, directory, `Result` and paths the proxy reads. Routes nothing itself. | `Conn` (implements `proxy.Channel`), `Registry`, `Standard`, `WithClientCapabilities` |
| `air`       | JetBrains Air's own facts | The only package that knows the `acp.json` document, the stand-in link, Air's hook endpoint and Air's own `_session/*` methods, whose typed handlers it adds to `acp`'s registry. Writing `acp.json` keeps every entry and key it does not own. | `Configure`, `Config`, `Entry`, `Register`, `IsHook` |
| `git`       | the developer's git facts | Read-only `git` commands on the local workstation. Called by `cli`, which passes the results on as values. | `Identity`, `Read`, `MainWorktree` |
| `sshconfig` | the user's ssh client configuration | Reads `~/.ssh/config` for the hosts a remote can be named by; runs nothing. Called by `cli`, for completions. | `Hosts`, `ParseHosts` |
| `shell`     | [Workstation](#workstation)                          | The only package that starts a process. Each wrapper rewrites the command and hands it inward, and dry-run is chosen once at the innermost one.                                                                  | `Executor`, `Command`, `Execution`; a constructor for each implementation |
| `pathmap`   | the map between local and remote paths               | Pure. Applies to a string or a JSON value, longest root first.                                                                                                                                                   | `Map`, `Place`, `Value`                                                      |
| `serder`    | values as bytes and back                             | Pure. Encoders, decoders and codecs of values, a slice of them by a separator, and JSON; the shell's stream modes read and write values through them. For a protocol built on JSON: writing without HTML escapes, numbers read with their digits, enums, unions named by a key member, members that may be null, and the members a struct tag requires. | `Encoder`, `Decoder`, `Codec`, `Bytes`, `Strings`, `Nullable`, `Validate` |
| `fsm`       | the state pattern                                    | Pure. A machine holds the current state, and a state decides itself whether to switch it and to which; an event that fails aborts the machine. | `Machine`, `Control`, `Fire`, `ErrAborted` |
| `envs`      | variables as pairs                                   | The one place that splits and joins `KEY=VALUE`, in order, each key once; reads a variable of the process environment as plain or secret. | `Vars`, `Var`, `Value` |
| `secret`    | a value that must not be printed                     | A token prints as a mask everywhere but where it is delivered.                                                                                                                                                   | `Token`                                                                      |

### Package dependencies

Diagram below shows direct package imports. An **Adapter** imports the **Core** and the **Core** imports no **Adapter**; inside the **Core**, a
package imports only its own layer or a lower one.  The **domain** layer holds the key components. The **application**
layer drives them for one command, and the **foundation** layer is what they are built on. `session` imports
`relay` only to implement `relay.Filter`. `proxy` imports nothing of Hermod's but `fsm`: what it routes to is the
`Agent` it is handed.


```mermaid
flowchart TD
    subgraph adapters["Adapters"]
        cli
        git
        acp
        air
        claude
        sshconfig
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
            shell
            envs
            secret
            pathmap
            serder
            fsm
        end
    end
    cli --> git
    cli --> acp
    cli --> session
    cli --> proxy
    cli --> air
    cli --> claude
    cli --> workspace
    cli --> worker
    cli --> serder
    cli --> shell
    cli --> envs
    cli --> sshconfig
    git --> shell
    git --> serder
    acp --> proxy
    acp --> pathmap
    acp --> serder
    air --> acp
    air --> proxy
    air --> envs
    session --> workspace
    session --> agent
    session -->|Filter| relay
    session --> pathmap
    session --> shell
    session --> envs
    session --> secret
    claude --> agent
    claude --> session
    claude --> proxy
    claude --> acp
    claude --> workspace
    claude --> shell
    claude --> pathmap
    claude --> serder
    claude --> secret
    workspace --> relay
    workspace --> worker
    workspace --> pathmap
    workspace --> shell
    workspace --> envs
    workspace --> secret
    relay --> shell
    worker --> shell
    worker --> envs
    agent --> shell
    agent --> envs
    agent --> secret
    shell --> envs
    envs --> secret
    relay --> serder
    shell --> serder
    worker --> serder
    proxy --> fsm
```

### Remote scripts

A worker starts through a shell script on the remote: one that keeps a failed process's pane, and one that gives
a line stream its FIFO and logs. Each script is a file embedded in the `worker` package and is sent to the
remote's `sh` on its standard input when it is run, so nothing of Hermod's is installed there. A script takes its
inputs as arguments and environment, and nothing is substituted into its text: it reads the same in the
repository as on the remote.

## Interfaces

A package gets an interface for one of four reasons, and only for them. Everything else is a concrete type,
tested through a fake `shell.Executor`.

- **Kinds:** one component has several implementations behind one set of operations.
- **Inversion:** the core needs something an adapter provides, and the core imports no adapter. The core
  declares the interface and the adapter implements it.
- **Looking up:** a component needs an answer from above it, and may not know who answers. It declares the
  question as an interface and is handed the answer.
- **Narrowing:** a callee is handed only the operations it may use of a value its caller holds.

| Interface          | Declared in | Implemented by                                    | Reason     | Handed in by |
|--------------------|-------------|---------------------------------------------------|------------|--------------|
| `shell.Executor`   | foundation  | `shell`: local, dry-run, ssh, login, tmux; `workspace`: a worker's host | kinds      | `cli`; `session`, a worker's host to an agent |
| `relay.Relay`      | domain      | `relay`: fs, io, net                              | kinds      | —            |
| `relay.Lease`      | domain      | `relay`, one for each kind of relay               | kinds      | —            |
| `relay.Filter`     | domain      | `session`, for the hooks it aims at the client    | looking up | `session`    |
| `agent.Agent`      | domain      | `claude`                                          | inversion  | `cli`: one built with the remote's executor and one with the local's |
| `proxy.Agent`      | application | `claude.Server`                                   | inversion  | `cli`        |
| `proxy.Connection` | application | `claude`: one client's connection to Claude       | inversion  | `claude.Server`, at the client's hello |
| `proxy.Message`    | application | `acp`, a type for each ACP message; `air`, one for each of Air's own | inversion  | —            |
| `fsm.Control[S]`   | foundation  | `fsm.Machine`, as `proxy` holds it for each chat; a state may only switch it | narrowing | `proxy` |
| `proxy.ChatState`  | application | `proxy`: unopened, opening, open, suspended, closed | kinds    | —            |

```mermaid
classDiagram
    namespace shell {
        class Command
        class Execution
        class Executor {
            <<interface>>
            +Exec(Command) Execution
        }
        class dryRun
        class local
        class ssh
        class login
        class tmux
    }
    namespace workspace {
        class host
    }
    namespace relay {
        class Relay {
            <<interface>>
            +Connect(ctx) Lease
        }
        class Lease {
            <<interface>>
            +Done() chan
            +Err() error
            +Suspend(ctx) error
            +Release(ctx) error
        }
        class Filter {
            <<interface>>
            +Pass(call) call
        }
        class fsRelay["fs"]
        class ioRelay["io"]
        class netRelay["net"]
    }
    namespace agent {
        class Agent {
            <<interface>>
            +List(ctx, directory) Conversations
            +Lookup(ctx, id) Conversation
            +Start(ctx, Executor, Launch) error
            +Hooks(Launch) []Hook, error
        }
    }
    namespace proxy {
        class proxyAgent["Agent"] {
            <<interface>>
            +Connect(ctx) Connection, error
        }
        class Connection {
            <<interface>>
            +Channel() Channel
            +Chat(ctx, Message) Channel, error
        }
        class Channel {
            +In chan Inbound
            +Out chan Outbound
            +Err() error
        }
        class Inbound {
            +Message
            +Context
            +Request Token
            +Answers Token
            +Reply Result
            +Err
        }
        class Outbound {
            +Message
            +Context
            +Request Token
            +Answers Token
            +Reply Result
            +Err
        }
        class Message {
            <<interface>>
            +Kind() Kind
            +Chat() ChatID
            +Dir() Path
            +Mapped(pathFunc) Message
            +Result() Result
        }
        class ChatState {
            <<interface>>
            +Open(sm, chat) error
            +Answered(sm, chat, Message) bool, error
            +Output(sm, chat, Inbound) error
            +Suspend(sm, chat) bool, error
            +Close(sm, chat) bool, error
        }
        class chatStates["unopened, opening, open, suspended, closed"]
    }
    namespace fsm {
        class Control~S~ {
            <<interface>>
            +SetState(S)
            +Abort()
        }
        class Machine
    }
    namespace session {
        class hookFilter["filter"]
    }
    namespace claude {
        class claudeAgent["Agent"]
        class claudeServer["Server"]
        class claudeConnection["connection"]
        class claudeChat["a chat of a project"]
        class claudeProject["a project: its adapter"]
    }
    namespace acp {
        class Conn
        class Registry
        class standard["Standard"]
        class acpRequest["a request that arrived"]
        class acpMessages["a type for each message"]
    }
    namespace air {
        class airRegister["Register"]
        class airMessages["a type for each of Air's messages"]
    }
    namespace pathmap {
        class Map
    }

    Executor ..> Command
    Executor ..> Execution
    Executor <|.. local
    Executor <|.. dryRun
    Executor <|.. ssh
    Executor <|.. login
    Executor <|.. tmux
    Executor <|.. host
    Relay <|.. fsRelay
    Relay <|.. ioRelay
    Relay <|.. netRelay
    Relay ..> Lease
    netRelay --> Filter
    Filter <|.. hookFilter
    Agent <|.. claudeAgent
    Agent ..> Executor
    proxyAgent <|.. claudeServer
    proxyAgent ..> Connection
    Connection <|.. claudeConnection
    Connection ..> Channel : its own, and one per chat
    claudeChat ..> Channel : is
    claudeProject --> claudeChat
    claudeProject --> Conn : the project's adapter
    claudeConnection --> Conn : the home adapter
    Conn ..> Channel : is
    Conn --> Registry
    standard --> Registry : fills
    airRegister --> Registry : adds to
    acpRequest ..> Inbound : arrives as
    Channel ..> Outbound
    Message <|.. acpMessages
    Message <|.. airMessages
    Channel ..> Inbound
    Inbound --> Message
    Outbound --> Message
    Control <|.. Machine
    ChatState <|.. chatStates
    ChatState ..> Control
```

### `shell.Executor` — a workstation

One method: execute one `Command` and return its `Execution`. A `Command` is built once and carries the
arguments, the directory, the variables and the streams. An `Execution` gives the running command's streams and
its result.

| Implementation | What it is                                                                |
|----------------|---------------------------------------------------------------------------|
| local          | Runs the command on this machine.                                         |
| dry-run        | Prints the command as a line that can be pasted, and runs nothing.        |
| ssh            | Wraps an inner `Executor`: the command runs on a host.                    |
| login          | Wraps an inner `Executor`: the command runs under the user's login shell. |
| tmux           | Wraps an inner `Executor`: the command runs in a tmux session.            |
| host           | `workspace`'s: the command runs as a worker ([Concrete types](#concrete-types)). |

The first two say **how** a command runs and the others **where**. A caller nests the ones it needs, and the
choice between local and dry-run is made once, at the innermost one, so nothing above it knows about dry-run.
Commands that only read a state always run on a local one.

tmux's command language is `shell`'s alone: the tmux wrapper makes a session with its options, quotes what it puts
on tmux's command line, and `shell` lists the sessions with their options. `worker` uses them and builds no tmux
command.

### `relay.Relay` and `relay.Lease` — one channel, and a claim on it

A `Relay` has one method. `Connect` takes a connect lease, makes the relay if it is Absent, takes it to
Connected, and starts whatever serves it in this process: the watch on its Mutagen session for an FS relay, the
copying for an IO relay, the listener for a Net relay. It returns the `Lease`.

| `Lease` method | What it does                                                                                                         |
|----------------|----------------------------------------------------------------------------------------------------------------------|
| `Done`         | A Go channel, closed when the relay stops serving on its own: an FS relay whose Mutagen session disappeared, an IO relay whose local side left or whose process ended, a Net relay whose connection dropped. |
| `Err`          | Why, once `Done` is closed.                                                                                           |
| `Suspend`      | Gives the lease up within the context it is handed. When it was the last, the relay is left Disconnected, or removed for a Net relay ([Leases](#leases)). |
| `Release`      | Gives the lease up within the context it is handed. When it was the last, the relay is removed; an FS relay is flushed first. |

There is no operation to disconnect or remove a relay directly: a relay changes state only when its last lease is
given up, as [Leases](#leases) describes.

| Implementation | Constructed from                                                   | Adds                                                                                   |
|----------------|--------------------------------------------------------------------|----------------------------------------------------------------------------------------|
| fs             | `Roots` (a local root and a root on a remote, named by its ssh alias), a name, labels, a writer for Mutagen's output | `Flush`; `List`, which reads the relays under a label with their ends and states from Mutagen's structured listing (`--template`) |
| io             | a remote stdio (a command that reaches it), local streams; a local input that is a file, the caller's terminal, is a terminal attach's own stdin, never copied, since ssh gives the remote a pty only when its stdin is the terminal itself | `Close`, for an owner that connects it no more: its one reader of the local input, which outlives each serving, stops waiting for a serving to take what it read, and ends once the input does. `workspace` closes the IO relay a `Join` made when it gives up the lease. |
| net            | a remote port, a local address, an optional `Filter`               | —                                                                                      |

Reading a relay's state can fail. That is an error, not a fourth state.

An FS relay watches its Mutagen session by running `mutagen sync monitor <name>`, without `--template`, for as
long as the lease is held: Mutagen ends that command with an error once the session it identified is no longer
listed, or when its daemon cannot be reached. Either end closes `Done`, and `Err` carries Mutagen's error. A Net relay's shutdown is bounded by the context `Suspend` or `Release` is handed, and has no
timeout of its own.

### `relay.Filter` — what a Net relay lets through

One method: given a call that arrived on the remote port, return the call to make locally, or refuse it.
`session` implements it for the hooks it aimed at the client, from the worker's token and the client's endpoint
([Hooks](#hooks)). A user's own Net relay has none.

### `agent.Agent` — an agent program's contract

An agent performs its operations through the `shell.Executor` it is built with, and starts a conversation through
the one it is handed for that start. It never learns which workstation an executor reaches: `claude` built with a
local executor answers for the local workstation, and with a remote one for the remote.

| Method     | What it does                                                                                                                           |
|------------|----------------------------------------------------------------------------------------------------------------------------------------|
| `List`     | The `Conversation`s of a directory and of the directories under it: each one's ID, directory, `State`, title and last update           |
| `Lookup`   | One `Conversation`: its directory and `State`; `ErrUnknown` when the program does not have it                                          |
| `Start`    | Starts or resumes the conversation of a `Launch` through the executor it is handed                                                    |
| `Hooks`    | The `Hook`s of a `Launch`'s settings, read without starting anything, or why they cannot be read                                       |

A `Launch` is what a start is given: the caller's arguments as the caller gave them, the directory the start runs
in, a function that says where a path of the caller's is where the start runs, a function that reads a file the
caller's arguments name, the caller's variables, from which the agent takes only those it declares, a function that rewrites one `Hook`, a URL with its headers, or leaves it
out, and a function that places a file, private to the start, where the start runs and returns its path there. The agent applies the
first function to every hook of its settings, and knows nothing of where the hooks go; it names each file it
places by the path the second returns, so its command is built with every path resolved
([A worker's directory](#a-workers-directory)).

### `proxy.Agent` and `proxy.Connection` — the agent as the proxy uses it

The proxy routes; what runs a chat, and where, is the agent's. It is handed an `Agent` and holds one `Connection`
for the client's connection:

| Interface    | Method    | What it does                                                                                             |
|--------------|-----------|----------------------------------------------------------------------------------------------------------|
| `Agent`      | `Connect` | Opens one client's connection to the agent, for as long as the context it is handed lasts                |
| `Connection` | `Channel` | The connection's own `Channel`: what names no chat goes on it, the client's hello and lists among it, and what the agent sends of no chat the proxy holds arrives on it |
|              | `Chat`    | The `Channel` of the chat a message is for: the one an `Open` starts or returns to, or the one another message names that the proxy holds no chat of. The message itself goes on that `Channel`. The chat lasts as long as the context it is handed, a context of the connection's |

`claude.Server` implements `Agent` ([Chat](#chat-hermod-air-acp)). Its adapter is `claude-agent-acp`, started by a short embedded script that takes no input: it sets
`CLAUDE_CODE_EXECUTABLE` to the environment's own when it sets one, else `command -v claude`, and `exec`s the
adapter, so no shell stays in front of it. The Claude is found where the adapter starts, so `claude` never
assumes that the executor it is built with and the one a start is handed reach the same workstation.

### `proxy.Channel` and `proxy.Message` — a chat client's connection

`proxy` routes a chat's messages without knowing how they are written or under which IDs. A `Channel` is one
side's connection as two Go channels:

| Field | What it carries                                                                                         |
|-------|---------------------------------------------------------------------------------------------------------|
| `In`  | What the side sends, `Inbound`, in the order it sent it, answers among the rest. It is closed when the side ends, and `Err` then says why. |
| `Out` | What is sent to the side, `Outbound`. It holds `OutBuffer` messages, so a sender rarely waits; the side takes from it until it is closed, dropping what it can no longer send once it has ended, so a send never waits on a side that has gone; a loop that sends to several sides holds what each has not taken, so it never waits on one either. |

`Inbound` and `Outbound` are a request, a notification or an answer:

| Field     | Means                                                                                                       |
|-----------|-------------------------------------------------------------------------------------------------------------|
| `Message` | The message, or an answer's result                                                                         |
| `Context` | A request's: it ends when the request is cancelled, or the side that sent it ends                          |
| `Request` | Set for a request: a `Token`, under which the answer comes back                                            |
| `Answers` | Set for an answer: the `Token` of the request it answers                                                   |
| `Reply`   | With `Answers`: a `Result` given in place of a message, such as the `EmptyResult` a suspend is answered with |
| `Err`     | With `Answers`: the error the request was answered with                                                    |

An answer is a message like any other, so it arrives in its place among what the side sent, and nothing restores
an order. A `Token` is unique in the process (`NewToken`): a request keeps its token on every hop that only passes
it on, and the hop that writes it to a wire maps it to that wire's own ID. The proxy passes a request on under a
token of its own and keeps which request it answers, so the answer returns to the side that asked under that
side's token.

A `Message` says what `proxy` needs to route it:

| Method   | What it gives                                                    |
|----------|------------------------------------------------------------------|
| `Kind`   | What the message means to the proxy, from the table below        |
| `Chat`   | The chat it belongs to, if any                                   |
| `Dir`    | The directory it names, if any                                   |
| `Mapped` | The same message with every path in it taken through a function  |
| `Result` | The `Result` an answer carries, when it is one of those          |

| Kind       | Meaning                                                                                            |
|------------|----------------------------------------------------------------------------------------------------|
| `Pass`     | Nothing to decide: a notification goes to the other side, and a request is passed on there and its answer brought back. A request from the agent is a question to the client. |
| `Connect`  | The client starts its connection. The proxy opens the `Agent`'s connection, and passes the hello on to it. |
| `List`     | The client asks for the chats of a directory. The proxy passes it on to the `Connection`'s `Channel`. |
| `Open`     | The client opens a chat in a directory, or returns to one.                                         |
| `Suspend`  | The client stops showing a chat, which keeps running. It goes to the chat's `Channel`, where the agent answers it without passing it to its program, and the proxy answers a suspend of a chat it holds none of itself. |
| `Close`    | The client ends a chat: its agent stops.                                                           |

A `Result` is a plain value of the core; the channel writes it in the protocol's terms. A cancellation is no
`Message`: it is the end of a request's `Context` ([Request IDs](#request-ids)).

`acp.Conn` implements `Channel` over a pair of streams, one message per line
([`acp.Conn` and `acp.Registry`](#acpconn-and-acpregistry--acps-messages-as-types)).

### `acp.Conn` and `acp.Registry` — ACP's messages as types

`acp.Conn` is a JSON-RPC 2.0 connection that knows no method, and the types of the messages it carries come from
the `Registry` it is built with. It uses the standard library only.

- **A connection is a `proxy.Channel`.** What the peer writes is delivered on `In` in the order it was read,
  answers among them, and what is put on `Out` is written in order. One loop owns the connection's counter and the
  requests waiting either way: a reader hands it each line, and a writer writes each line it hands over, so the
  loop never waits on a stream. It always takes from `Out` while the writer keeps up, and reads the next line only
  once `In` has taken what came before. `Done` closes once `Out` is closed and what was taken from it is written,
  so `cli` exits only after its last answer is on stdout.
- **Each hop owns its IDs.** A request put on `Out` is written under the next ID of this connection's own counter,
  and its answer is delivered under the request's token; an answer under an ID it is not waiting on is logged and
  dropped. A request that arrives is delivered under a token of its own, and the answer put on `Out` under that
  token is written under the request's ID. No ID reaches `proxy`.
- **Cancellation is a context.** A request whose `Context` ends before its answer has `$/cancel_request` written for
  its ID, and its answer, which the peer still gives, is delivered as any other. `cli` builds a `Conn` with its
  run context, and each arrived request's `Context` is derived from it, ended by a `$/cancel_request` that names
  that request. The connection's end ends every arrived request's `Context` and closes `In`, so whoever waits for
  an answer on it learns there is none.
- **A registry types every method.** The `Registry` holds a typed handler for each method: it decodes the params
  into the method's Go type in one decode and validates them, and, for a request, names the type a `Call` decodes
  its answer into. It also knows each method by its params' Go type, so a request, a notification or an answer put
  on `Out` goes out as any `proxy.Message` whose type is registered for a request or notification of that kind, validated as an arrived
  one is; any other is refused before it reaches the wire. `acp.Standard` registers ACP's methods; `air.Register` adds Air's own to the same
  registry ([Air's messages](#airs-messages)). A request whose method has no handler is answered `-32601`, method
  not found, and one whose params do not decode or validate `-32602`, invalid params; a notification either way is
  logged and dropped. Nothing reaches `In` undecoded. A request that cannot be written is answered on `In` with why.
- **One type per message, its rules in tags.** Each type gives its own `Kind`, `Chat` and `Dir`. A field says by
  its `acp` tag whether it holds a `path`, a `uri`, or is `required`; one walker maps the paths and one validator
  checks the required members, that each union holds one variant, and the few rules of a type's own that no tag
  says. A JSON-RPC ID is a typed `ID`, a number or a string. Every type declares ACP's `_meta`, kept as a decoded JSON value whose strings `pathmap.Value` takes through
  the function `Mapped` is handed, as
  is any other field ACP leaves free-form; so `initialize`'s `_meta.jetbrains.air` reaches each adapter and a path
  in Air's extensions crosses mapped.
- **A message is written as it is given.** What a message says is its sender's to decide: `claude.Server` greets an
  adapter with the client's `initialize` through `acp.WithClientCapabilities`, with the capabilities it decides to
  offer, none of the client's `fs` and `terminal` ([The client's connection](#the-clients-connection)).

### Concrete types

| Type                  | Operations                                                                                           | Notes                                                                                                                         |
|-----------------------|------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------|
| `workspace.Workspace` | `Open` (the workspace of a remote and a directory), `Map` (the path map of every workspace on a remote, read from the FS relays Mutagen lists under `hermod-remote`; a directory under none of their roots is mapped as a new workspace would join it, [rule 3](#which-workspace-a-directory-belongs-to), in either direction), `State`, `Look`, `FreePort`, `PathMap`, `AddFS`, `AddNet`, `Host`, `Attach`, `Detach`, `Close` | `Host` is a `shell.Executor` for one worker key, stdio `Form` and record: each command executed on it starts that worker in the command's directory, its variables and the record's files written to the [worker's directory](#a-workers-directory) and never on a command line, and its `Execution` ends once the worker runs. The record is read when the command executes, after the agent has rewritten its hooks. `Look` reads a worker's state with the files its directory records, in one call; `FreePort` picks a port free on the remote and recorded by no worker. `Attach` connects its relays, the IO relay to one worker's stdio on the caller's streams among them, and returns when the `Done` of any lease it holds closes, with that lease's `Err` wrapped with the relay's name. `Detach` gives up every lease this process holds, within the context it is handed ([Detach](#detach)). `Close` ends one worker, or removes it when it is Exited ([Close](#close)). `workspace` declares what `session` passes to and reads from these: the worker key, the stdio `Form`, a worker's record, a worker's state, the attach streams, and the errors an attach or a connect lease ends with. |
| `workspace.Members`   | —                                                                                                    | What a workspace holds, as one read returns it: its FS relays with their ends and states, read from Mutagen, and its workers with their states, read from tmux. `State` is computed from it. |
| `worker.Worker`       | `State`, `Start`, `Close`, `Remove`, `Stdio`; `List` by tag                                          | `Spec` says what to start: key, directory, command, variables, tags, the stdio `Form` (terminal or line stream) and the `Files` written into the worker's directory. `workspace` builds it from a command executed on its `Host` and the files placed for it. |
| `air.Config`          | `Load`, `Merge`, `Save`                                                                              | Merging keeps every entry and key it does not own.                                                                            |
| `pathmap.Map`         | `ToRemote`, `ToLocal`; `pathmap.Value`                                                               | Built from pairs of a local and a remote root, longest root first, on strings and on a decoded JSON value (`map[string]any`, `[]any`, a string): a caller decodes with `encoding/json`, maps, and encodes again. `Value` takes a decoded value's strings through any function on strings, for a caller that holds a function rather than a `Map`. |
| `proxy.ChatControl`   | `Open`, `Answered`, `Output`, `Suspend`, `Close`                                                     | One chat as the client sees it: its machine and its context, made in Unopened. `Answered` reports whether the answer opened the chat, and `Suspend` and `Close` whether the client waited on it ([Chat states](#chat-states)). |

## Flows

Each flow shows which package does each step, and states the rules each step follows.

### Session: `hermod attach`, and `claude` on a terminal

`session.Attach` runs the `AttachRequest` its options build, the way `shell` builds a `Command`. `cli` gives
`hermod attach` the options of a long-running process: a worker named after the directory, the project's FS relay
and the IO relay of the caller's terminal. Started as `claude`, it adds the options `claude.AttachOptions` builds
from Claude's command line, which also says whether the call runs once, so `cli` calls `session.Run` in place of
`session.Attach`; nothing below `cli` reads the command line again:

| Claude's command line | Options added | The session |
|-----------------------|---------------|-------------|
| a subcommand (`auth`, `mcp`, …), `--version`, `--help`, or `-p` with no session | none; it runs once | [`session.Run`](#run-once) |
| `--session-id <uuid>`, `--resume <uuid>` | the conversation, and the FS relay of Claude's transcripts | a conversation's worker |
| anything else | none | a worker, as `hermod attach` runs one |

Without a terminal the caller is a program, and Claude's command line is refused unless it runs once: a program
holds a conversation through `hermod air acp`. Every session that keeps a worker runs these steps.

1. **Open the workspace.** Find [the workspace the directory belongs to](#which-workspace-a-directory-belongs-to),
   or make it. Connect the FS relay that covers the directory, and flush it. The path map is now fixed for the run.
2. **Read the states.** The workspace reads the worker's state and, for a worker that runs one agent, the agent
   looks up its conversation's.
3. **Decide.**

   | Agent   | Worker            | Action |
   |---------|-------------------|--------|
   | Running | Running           | attach |
   | Running | Absent            | refuse: it runs outside Hermod, and a start would be a second copy |
   | Stopped | Running or Exited | remove the worker, then decide as Absent |
   | Stopped | Absent            | start, with the caller's arguments as given |

   A worker that does not run one agent has only the worker column: Absent starts it, Running attaches, and an
   Exited one is removed first. Whether a Stopped conversation can be resumed is not a state Hermod reads: the
   caller's arguments say whether to resume, and the agent program refuses when there is nothing to resume.
4. **Start**, when the table says so. The workspace first adds, connects and flushes the FS relay of each of the
   request's places, which `session` resolves from the path map now fixed: for a conversation, `claude` names the
   directories where the local and the remote Claude keep the directory's transcripts, asking each through its
   own executor, so they are on the remote before Claude reads them. The conversation's agent, built with the
   remote's executor, then starts it through the workspace's `Host` for the worker. Any other command is executed
   on the `Host` by the session. The worker starts in the directory's remote path.
5. **Attach the workspace.** The workspace adds the session's remaining relays, the IO relay to the worker among
   them, and connects them. The client is now connected to the worker.
6. **Detach the workspace.** Stdin EOF, a signal, a dropped connection, or a relay that stops serving on its own (its
   lease's `Done`, such as an FS relay whose Mutagen session disappeared) ends the attach, and the session
   [detaches](#detach) the workspace within the teardown context ([Shutdown](#shutdown)). The worker keeps running. A
   process that was ended this way then exits at once, so the program that started it never has to kill it.

| Started as | Worker runs | Agent | IO form | Net relays |
|------------|-------------|-------|---------|------------|
| `hermod attach` | the user's command | none | terminal | the user's `-R`, if any |
| `claude ARGS…` on a tty | Claude's command, mapped | Claude | terminal | the hooks, when the settings carry them |

```mermaid
sequenceDiagram
    participant cli
    participant session
    participant agent as agent (claude)
    participant workspace
    participant relay
    participant worker
    opt started as claude
        cli ->> agent: AttachOptions(args)
        agent -->> cli: the conversation and its places, or run once
    end
    cli ->> session: Attach(options)
    session ->> workspace: Open(remote, directory)
    workspace ->> relay: List the FS relays, then Connect and Flush the one that covers the directory
    workspace -->> session: Workspace, PathMap
    session ->> workspace: State of the worker (key)
    workspace ->> worker: State
    opt the worker runs an agent
        session ->> agent: Lookup(ID)
        Note over agent: asks the agent program through its executor
    end
    Note over session: decides from the two states
    opt start
        session ->> agent: resolve each place from the path map
        session ->> workspace: AddFS for each
        session ->> workspace: Host(key, form, the hook record)
        session ->> agent: Start(Host, Launch)
        agent ->> workspace: executes its command on the Host
        workspace ->> worker: Start
    end
    session ->> workspace: AddNet, then Attach(key, streams)
    workspace ->> relay: Connect each relay; the IO relay copies the worker's stdio
    Note over workspace: waits until a lease is Done
    session ->> workspace: Detach
    workspace ->> worker: List (does a worker remain?)
    alt a worker remains, or the list cannot be read
        workspace ->> relay: Suspend each lease
    else none
        workspace ->> relay: Release each lease
    end
    session -->> cli: the result
```

### Detach

`Workspace.Detach` gives up every lease the process holds on the workspace's relays, suspending or releasing them
as [Workspace](#workspace) says, within the context it is handed; it reads the workers from tmux. Every error met
on the way is returned together; the leases are given up all the same. The workspace keeps the leases this process
holds in one collection, by relay name: `has` says whether a relay is held, `add` keeps a new lease, and `drain`
hands every lease over for a detach and leaves none.

Relays left Disconnected stay so when their last worker then exits on its own, since only a lease given up settles
a relay ([Leases](#leases)). The next session that attaches the workspace and detaches it finds no worker, and
releases them.

### Run once

`session.Run` runs a command once, as `cli` does for a call `claude.AttachOptions` says ends by itself, and keeps
no worker. `session` opens the workspace without relays and has it run the command, as given, on the remote under the login
shell with the caller's stdio, then exits with its code. Opened without relays, the workspace is found as any
other, from the relays Mutagen lists, and nothing is made, connected or leased; a listing that fails does not fail
the run, which goes where a new workspace would put the directory. It runs in the directory's remote path when
that exists, else in the remote user's home.

```mermaid
sequenceDiagram
    participant cli
    participant session
    participant workspace
    participant shell
    cli ->> session: Attach(options, run once)
    session ->> workspace: Open(remote, directory, without relays)
    workspace -->> session: Workspace, PathMap
    session ->> workspace: Run(directory, args, streams)
    workspace ->> shell: run on the remote with the caller's streams
    shell -->> session: Result
    session -->> cli: ExitStatus
```

No worker and no relay take part.

### Chat: `hermod air acp`

A chat client holds one connection for every chat of every project. `proxy.Serve` serves it, and only routes:
what runs a chat, and where, is the agent's. `cli` builds it from the client's `Channel` (an `acp.Conn` over stdin
and stdout, with `acp`'s registry and Air's methods added to it) and a `claude.Server`, built with the Claude that
answers for the remote, and with what each project's attach starts from: the remote, this workstation, the
caller's environment, the teardown and the log, the developer's git identity and worktrees, and the adapters' error
logs.

#### Proxy, connection and chats

| Level      | Is                                                        | Decides                                                       |
|------------|-----------------------------------------------------------|---------------------------------------------------------------|
| proxy      | `Serve`: the one client connection                        | which side a message goes to, and what of a chat's output reaches the client |
| connection | `claude`'s: the adapter in the remote's home, and the projects | which adapter answers a list or runs a chat, and when a project is attached, given up, or its adapter ended |
| chat       | one conversation, in its project's adapter                | — : its adapter runs it                                        |

The proxy knows nothing of a project or a path, and the connection nothing of what the client shows. The
connection learns what the client does from what goes on a chat's `Channel`: an `Open` shows the chat, a
`Suspend` and a `Close` stop showing it, and the end of the chat's context ends it.

```mermaid
flowchart LR
    client["chat client"] <-->|Channel| proxy
    proxy <-->|Channel: hello, lists| conn["claude's connection"]
    proxy <-->|Channel| c1["chat"]
    proxy <-->|Channel| c2["chat"]
    proxy <-->|Channel| c3["chat"]
    conn <-->|acp.Conn| home["adapter in the remote's home"]
    c1 --- pa["project A: its adapter"]
    c2 --- pa
    c3 --- pb["project B: its adapter"]
```

`Serve` is one loop that waits, with `reflect.Select`, for whatever any side sends first: the client, the
connection, a chat, or a lookup that found a chat's `Channel`, and for any side taking what is queued for it. It
changes what it keeps by what arrived, and queues what it sends each side, in order, so a side slow to take holds
up no other:

- **The client's messages, by kind.** `Connect` opens the agent's connection, once, and goes on to its `Channel`, as
  `List` does. An `Open` or a `Close` goes to the `Channel` of the chat the proxy holds under the chat's ID, else
  the connection is asked for the chat's `Channel` outside the loop, since finding it may attach a project. A
  `Suspend` goes to the chat's `Channel`, and one of a chat the proxy holds none of is answered at once, as the
  client shows nothing of it. Every other message goes to its chat's `Channel`, and one of no chat the proxy holds
  is answered with an error. What the client sends of a chat while its `Channel` is looked up waits, and follows
  the message that found it.
- **A request** is passed on under a token of the proxy's own, which it keeps with the side that asked and that
  side's token; its answer, when it arrives on the side it went to, goes back under the asker's token.
- **A chat's messages** reach the client as the chat's state allows ([Chat states](#chat-states)), and what the
  connection sends of no chat goes to the client.
- **A side that ends** fails what was passed to it and waits for an answer; a chat's end forgets the chat, and the
  connection's or the client's ends the serving.

A new chat has no ID until the answer to its `Open` names it, and the proxy holds it under that ID from then on.
When the serving ends, the proxy ends the connection's context, hands each side what is queued for it, closes
every `Out` and waits for every side's `In` to close, so the agent has given up what it started.

#### Chat states

What the client sees of a chat, as the proxy holds it:

| State     | The client waits on it | The agent's output for the chat                                                                      |
|-----------|------------------------|------------------------------------------------------------------------------------------------------|
| Unopened  | no                     | dropped: the adapter replays it when the chat is opened                                              |
| Opening   | yes                    | sent to the client                                                                                   |
| Open      | yes                    | sent to the client                                                                                   |
| Suspended | no                     | a request, a question, is held unanswered for as long as the chat lasts, since nobody can answer it now and a request is not replayed; a notification is dropped, and the adapter replays it when the chat is opened again |
| Closed    | no                     | never handed any: the proxy no longer holds a closed chat, so what its `Chat` still sends goes to the client as a message of no chat |

```mermaid
stateDiagram-v2
    [*] --> Unopened: a Chat the connection found
    Unopened --> Opening: Open
    Unopened --> Unopened: Suspend
    Opening --> Open: Answered (the answer to its request)
    Opening --> Opening: Open
    Open --> Opening: Open
    Opening --> Suspended: Suspend
    Open --> Suspended: Suspend
    Suspended --> Suspended: Suspend
    Suspended --> Opening: Open
    Unopened --> Closed: Close
    Opening --> Closed: Close
    Open --> Closed: Close
    Suspended --> Closed: Close
    Closed --> [*]
```

- **Opening ends with the answer.** When the answer to the opening request arrives, the chat returns that
  answer to the client first and then passes each question it held to the client, bringing its answer back
  to the agent; it takes the chat ID the answer names, and is Open. `Answered` reports whether the answer opened
  the chat: one that comes after a suspend, for an earlier open, opens nothing.
- **An open of a chat the client waits on opens it again**, as a reload does: the chat is Opening for the later
  request, keeps the questions it held, and the answer to the earlier open still reaches the client but opens
  nothing.
- **A suspend reaches the agent's side of the chat**, which counts the chat as no longer shown, and the chat
  lasts until its project is given up.
- **Any other event is refused**: it is an error, which ends `Serve`; the chat's state is not changed.

A chat and its states are a state machine in the state pattern. A state is a type, and an event is a method of it.
With every event a state is handed its machine (an `fsm.Control[S]` with `SetState`, and `Abort`, which marks the
machine aborted and which no state calls) and the chat's context, and decides itself whether to switch and to
which state. A `ChatControl` ([Concrete types](#concrete-types)) holds the machine and the context, and is what the
proxy calls; nothing asks a state what it holds.

#### Claude's connection

`claude.Server`'s `Connect` starts the adapter in the remote's home, through the executor the Agent is built with:
it serves no project, so it is given none of the caller's variables. The client's hello reaches it on the
connection's `Channel` less the capabilities of the client's own workstation, `fs` and `terminal`, and its answer
is the handshake the client gets. The same adapter answers every list, the directory mapped to the remote by the
remote's path map (`workspace.Map`: an existing relay, else the root a new workspace would join, nothing leased)
and the chats' directories mapped back. When it ends, the connection ends with it. One loop owns what the
connection keeps: the client's hello and the handshake it got, the lists waiting for their answers, and the
projects by directory. The proxy, the home adapter, the projects and `Chat`'s lookups reach it on channels, it
holds what the proxy and the home adapter have not taken yet, and mapping a list's directory, which may ask the
remote, runs off it. One attach of a directory runs at a time: a lookup of a directory being attached waits for
that attach, and takes its project, or attaches anew when that attach failed.

A chat runs in its project's adapter: one per local directory, the exact directory an `Open` names, or, for a
chat that a message names and no project holds, the directory the agent's `Lookup` reports, mapped to the local
one. A project is attached through `session.Serve`, which hosts a `Server`: the workspace's one adapter worker, a line
stream in the workspace's root, started when none runs, the caller's streams joined to it ([Session](#session)). An
adapter the attach started is greeted with the client's hello, as the home one was, and must offer at least what
the client was told (`Handshake.Covers`): one that offers less fails the request that found it, and is ended. An
adapter that already ran was greeted by the connection that started it, and ACP allows `initialize` only as a
connection's first request. Another directory of a workspace a project already holds, such as a subdirectory,
makes a second project, whose attach asks for the same adapter's line stream and is refused
([How relays enter a workspace](#how-relays-enter-a-workspace)).

A project keeps count of the chats the client shows. Once it shows none, and no `Close` waits for its answer, the
project is given up: its attach detaches and the adapter runs on, its chats with it. When the last chat to leave was
closed, the project asks the agent's `List` for its directory, mapped to the remote, and with no conversation
running there ends its adapter too: it cancels its attach with `session.ErrServed`, and the attach closes the
worker as it detaches ([Close](#close)). The adapter's connection ending ends the project and every chat of it.

A load (`acp.Replays`) asks for a chat's history, and needs none of the workspace: `Chat` answers it with a chat of
the connection's own, which the home adapter replays, its paths mapped by the directory's path map as a list's
are. The connection's loop routes the home adapter's answers to it, and its notifications by the chat's ID. Once
the load is answered the chat has the home adapter close it, and is dormant once that close is answered: a chat
never runs in both adapters. A dormant chat answers a hide itself, has a load replayed again and a close (mark
done) answered by the home adapter, and attaches the project for anything else of a request: there it is resumed
first (`acp.ResumeOf` the load), unless what it is attached for opens it, and runs as any other chat. What it was
attached for, and what came while it was, waits for that resume's answer: the adapter knows the chat only once
resumed, and fails what comes before as of a chat it has not got. A hide hands
the chat back: it leaves the project, holding what comes until the project's chat has ended, and is dormant again.
Air loads a chat it imports, one started outside it, and drops the chat without a `session/close` when another
takes its view ([Air integration](air-integration.md#session-lifecycle)): a load that attached would keep the
workspace until Air went away. Each such chat is a loop of its own, which never blocks, as the connection's loop
hands it what the home adapter sent.

Every message to an adapter is `Mapped` to the remote's paths, and every one to the client to the local ones, by
the project's path map; the client's answer to an adapter's question is mapped back. Each project is one loop that
waits, with `reflect.Select`, on the adapter's connection, every chat's `Out` and context, and new chats. It sends
each message the adapter sends on the `Channel` of its chat, an answer on the `Channel` of the chat whose request it
answers, and what names no chat held on the connection's; it holds what is not taken yet in order and reads the
adapter only once it is, so it always takes what the proxy sends a chat, and holds it, in order, for the adapter's
connection: an adapter slow to read, which may itself wait to be read, never stops the loop. What the proxy sends
a chat that has ended is dropped, as the chat's `In` is closing. It
is the only sender on a chat's `In`, and closes it when the chat ends. A chat that joins a project given up
meanwhile joins a new attach. A `Suspend` never reaches the adapter, which would end the chat: it is answered with
an `EmptyResult` there.

An adapter ends its chats when its connection ends. A worker's stdin is a FIFO that stays open with no client
([Line streams](#line-streams)), so to an adapter its connection never ends: a chat that nobody shows runs on, and a
new `hermod air acp` attaches to the same adapter. What the adapter writes while its project is detached waits in
the line stream's logs, and is delivered when the next attach joins it.

#### Request IDs

Each connection numbers the requests it sends from a counter of its own, and matches their answers by those IDs
([`acp.Conn`](#acpconn-and-acpregistry--acps-messages-as-types)); an ID never crosses a hop. A client's request
passed to an adapter is a new request on the adapter's connection, under that connection's next ID, and an
adapter's question is a new request on the client's connection. Two adapters that number their requests alike, as each adapter
does from one counter across its chats ([Session lifecycle](air-integration.md#session-lifecycle)), therefore
never meet on the client's connection, and nothing renumbers. A connection to an adapter counts from a random start
below 2^52: the adapter's line stream outlives each connection to it, and an answer to an earlier connection's
request must match none of this one's. The client's connection counts from 1, as an adapter the client starts
does: Air shows no question under an ID as large as a random start.

A cancellation follows the request: the client's `$/cancel_request` ends the `Context` of the request it names,
which the proxy passed on with the request, and the adapter's connection writes `$/cancel_request` under its own
ID for it. An adapter's cancel of a question reaches the client the same way. The answer the cancelled side still
gives comes back as any other.

#### Events

| Event | What happens |
|-------|--------------|
| `Connect` from the client | The proxy opens the agent's connection and passes the hello on to its `Channel`; the client gets the home adapter's own answer. A second `Connect`, or one the agent refuses, is answered with an error. |
| `List` from the client | Passed on to the connection's `Channel`; the connection asks the home adapter for the directory mapped to the remote, and its answer comes back with the chats mapped back. |
| `$/cancel_request` from either side | Never reaches the proxy: it ends the `Context` of the request it names, and the connection the request was passed on to cancels it there ([Request IDs](#request-ids)). |
| `Open` | The proxy opens the chat it holds under the ID, or looks the chat's `Channel` up, which attaches the project when none is held; a chat that cannot be found answers the `Open` with an error. The message goes on the chat's `Channel`. A load is looked up as a chat of the connection's, which the home adapter replays and which attaches nothing until the agent must act on the chat. |
| The answer to an `Open` | The chat is Open, held under the ID the answer names. When it was suspended meanwhile, the answer still goes to the client and the chat stays Suspended. A new chat whose open failed has no ID and cannot be reached: the proxy ends it. |
| `Suspend` | The chat is Suspended, or stays Unopened when it was never opened. The message goes on the chat's `Channel`, and `claude` answers it without passing it to the adapter; a project whose chats the client shows none of is given up. |
| `Close` | The chat is Closed and the proxy no longer holds it. The message goes on its chat's `Channel`, looked up as for an `Open` when the proxy holds none, and the adapter ends the chat. When it is answered, the chat ends, and a project left showing no chat is given up, its adapter ended when no conversation of its directory runs. A close whose chat ends before answering it, such as one Air sends right after hiding the chat whose project then lets it go, is looked up again, once, and passed on to the chat found. |
| A request from an adapter, a question | Passed on to the client, its answer brought back to the adapter; held unanswered while its chat is Suspended. |
| A `Pass` | Goes to the other side: on its chat's `Channel`, or to the client. A request is passed on and its answer brought back. One from the client of no chat the proxy holds is answered with an error when it is a request, and dropped otherwise. |
| An adapter's message of no chat the connection holds | Goes to the client. |
| A project's adapter connection ends | The project and its chats end; what was passed to them and waits for an answer is answered with an error, and the proxy forgets them. |
| The connection ends | `Serve` ends with its error. |
| The client's connection ends, or `Serve`'s run context | The proxy ends the connection's context, which detaches every project within the teardown context ([Shutdown](#shutdown)), and returns once every side has ended. The adapters keep running. |
| Any error a chat's state returns | `Serve` returns that error, after ending the connection. |

#### Air's messages

Each message's type gives its `Kind`; the package that registers its handler is in the last column.

| Air's message                                   | Kind       | Registered by |
|-------------------------------------------------|------------|----------|
| `session/new`, `session/load`, `session/resume` | `Open`     | `acp`    |
| `session/close`, sent on every closed tab and at an IDE quit | `Suspend` | `acp` |
| `_session/archive`, "mark done"                 | `Close`    | `air`    |
| `_session/unarchive`, sent before reopening a chat marked done; `_session/rename` | `Pass` | `air` |
| `initialize`                                    | `Connect`  | `acp`    |
| `session/list`                                  | `List`     | `acp`    |
| `$/cancel_request`                              | none: the end of a request's `Context` | `acp`, its `Conn` |
| a request from the adapter, such as `session/request_permission` | `Pass`, a question | `acp` |
| every other message of ACP's                    | `Pass`     | `acp`    |
| a method with no handler                        | rejected: `-32601` to a request, logged and dropped otherwise | — |

#### The client's connection

The client's hello reaches the adapter in the remote's home without the client's `fs` and `terminal`
capabilities, so the agent acts on the remote only: the files it changes reach the IDE through the project's FS
relay, and its commands run on the remote. The client is answered with that adapter's own handshake, and every
project's adapter that `claude` starts must offer at least as much. The chats of a directory, and where a chat
belongs, are the agent program's to say ([Storage](#storage)): nothing stores anything of a chat.

```mermaid
sequenceDiagram
    participant Air
    participant proxy
    participant claude as claude's connection
    participant home as adapter in the remote's home
    participant session
    participant adapter as a project's adapter
    Air ->> proxy: initialize (Connect)
    proxy ->> claude: Connect, then the hello on its Channel
    claude ->> home: start over ssh; initialize, without fs and terminal
    home -->> Air: its handshake, through the proxy
    Air ->> proxy: session/list (List, a directory)
    proxy ->> claude: the list, on its Channel
    claude ->> home: session/list, the directory mapped to the remote
    home -->> Air: the chats, mapped back
    Air ->> proxy: session/new (Open, a directory)
    proxy ->> claude: Chat(the message): the chat's Channel
    claude ->> session: Serve a Server: the project's adapter worker
    opt the attach started it
        claude ->> adapter: initialize, the client's hello; it must cover the handshake
    end
    claude -->> proxy: the chat's Channel
    proxy ->> adapter: session/new on the chat's Channel, paths mapped to the remote
    adapter -->> Air: the answer and updates, paths mapped back, questions as calls on Air's connection
    Air ->> proxy: session/close (Suspend)
    proxy ->> claude: the suspend, on the chat's Channel
    claude -->> Air: answered, not passed to the adapter
    opt the client shows no chat of the project
        claude ->> session: end the attach: detach, the adapter runs on
    end
    Air ->> proxy: _session/archive (Close)
    opt the proxy holds no chat of it
        proxy ->> claude: Chat: Lookup, then attach the directory it reports
    end
    proxy ->> adapter: the archive: the adapter ends the chat
    adapter -->> Air: the answer
    opt the client shows no chat of the project
        claude ->> claude: List of the directory, mapped to the remote
        alt no conversation runs there
            claude ->> session: end the attach with ErrServed: the worker is closed
        else one runs
            claude ->> session: end the attach: detach
        end
    end
    Air ->> proxy: stdin EOF or SIGTERM
    proxy ->> claude: the connection's context ends: every project detaches within the teardown context
```

### Close

Closing a worker ends its process with SIGHUP, so an agent saves its transcript. The workspace connects its
relays first, so the decision cannot race another session, then closes the worker and [detaches](#detach): with
another worker left the relays stay, and with none they go. The worker's directory stays. An Exited worker is
removed instead, in the same steps. A worker that is already Absent has nothing to close, and its relays are left
as the last detach decided.

```mermaid
sequenceDiagram
    participant session
    participant workspace
    participant worker
    participant relay
    session ->> workspace: Close(worker)
    workspace ->> relay: Connect each relay (a lease while it decides)
    workspace ->> worker: Close
    workspace ->> worker: List (is another worker left?)
    alt another worker is left
        workspace ->> relay: Suspend each lease
    else none
        workspace ->> relay: Release each lease (the FS relays are flushed first)
    end
```

### Shutdown

`cli` makes the contexts every command runs and tears down under, and hands them into the core. Every context
below `cli` is derived from one it is handed: none is made from nothing, and none is detached from its parent's
end.

| Context  | Ends                                                                                               | Handed to |
|----------|----------------------------------------------------------------------------------------------------|-----------|
| run      | at the first SIGINT or SIGTERM                                                                     | everything a command does until its work ends: an attach, `Serve`'s loop |
| teardown | at its deadline, counted from the start of the teardown or the first signal, whichever is first, or at a second SIGINT or SIGTERM | what gives up what the run holds: `Workspace.Detach`, the detach of every project a chat connection holds, a lease's `Suspend` and `Release`, a Net relay's shutdown, and `air acp`'s wait for the last lines written to the client |

- **The deadline is configurable.** `--teardown-timeout`, or `HERMOD_TEARDOWN_TIMEOUT` when the flag is not given,
  10 s when neither is. `cli` names both. The stand-in takes the variable only, since all its arguments are
  Claude's.
- **Every teardown is bounded.** `cli` hands the core a function that starts the teardown context, whose deadline
  counts from that call or from the first signal, whichever is first. A teardown after stdin EOF or a dropped
  connection is bounded as one after a signal.
- **What the deadline cuts is abandoned.** The command returns the teardown context's error and the process exits.
  The kernel unlocks its leases, so an FS or IO relay it held is left Disconnected, and a Net relay ends with the
  process; the next session settles them ([Leases](#leases)).

### Registration: `hermod air configure`

```mermaid
sequenceDiagram
    participant cli
    participant air
    cli ->> air: Configure(request)
    air ->> air: Load acp.json, Merge the remote's Entry, Save
    air -->> cli: the entry, and what terminal mode needs
```

## Mechanisms

### Which workspace a directory belongs to

It is decided once, when a session starts:

1. the workspace whose project FS relay covers the directory;
2. else, for a linked git worktree, the workspace that covers its main working tree, where the worktree gets an FS
   relay of its own;
3. else a new workspace, whose project FS relay joins the directory to the corresponding remote path. A root that
   holds existing roots gets one too, with a warning: the inner workspaces stay, so their files are carried twice.

### How relays enter a workspace

A relay is its two ends, so the same two ends are never joined twice: a session or a worker that needs a relay
already there leases it. A relay belongs to the workspace that made it; a workspace that needs two ends another
one already joined leases that relay instead of making a second.

| Relay | Added for | Shared by the workspace's sessions |
|-------|-----------|------------------------------------|
| FS, the project | the workspace itself | yes |
| FS, another directory | a session whose directory lies outside the project relay, or a place a start needs, such as Claude's transcripts | yes, by every session that needs the same two ends |
| Net | an agent's hooks aimed at the client, or the user's `-R` | no: its local end is a listener inside one session's process |
| IO | each worker | no: one per worker |

- **The path map.** An FS relay is configured with its two ends, a (local root, remote root) pair. The pairs of a
  workspace's FS relays, longest root first, are the path map. A path is mapped by the root that is its longest
  prefix at a path-segment boundary, and a path under no root is left as it is. The map applies to a string and to
  every string in a decoded JSON value. Paths cross between the workstations in four places: a worker's arguments, ACP
  messages, hook bodies and the files themselves; the first three are mapped by the one map the fourth defines.
- **An FS relay never picks a winner.** Every FS relay is Mutagen's `two-way-safe`: edits made on either side
  reach the other, and a file changed on both sides is left as it is on each and reported as a conflict until the
  developer settles it. The developer has to see what the remote changed, and to bring local changes to the
  remote, and neither may be discarded.
- **Mutagen is the registry of FS relays.** Which local roots are on a remote, and where, are the ends of the FS
  relays Mutagen lists under the workspace's label. Paths stay in the ends because a label value cannot hold one.
- **One reader for a line stream.** A second session that asks for a line-stream IO relay while it is leased is
  refused.
- **No shared ssh master.** The ssh connections that carry relays refuse a shared master connection, which
  silently drops new `-R` forwards.

### Names and tags

Everything a session uses is found from its workspace or from the `hermod` prefix, with the tool that owns it.
`workspace` derives the names and the labels; `relay` and `worker` are given them.

| Thing | Name | Tags | Read with |
|---|---|---|---|
| Workspace | the name of its project FS relay | — | the two rows below |
| Worker (remote) | tmux session `hermod-<key>`, or `hermod-acp-<project>-<hash>` for an adapter, its workspace's name without the prefix; a plain `attach` keeps its name | options `@hermod-workspace`, `@hermod-origin` | `tmux ls -F '#{session_name} #{@hermod-workspace} #{@hermod-origin}'` |
| Worker's directory (remote) | `~/.hermod/s/<tmux session>/` | — | — |
| FS relay (local) | `hermod-<project>-<hash>`: `<project>` the base name of its local end reduced to the letters, digits and dashes Mutagen accepts (`relay.NameWord`), at most 24 of them, and `<hash>` 8 hex digits of a hash of the remote and both ends, such as `hermod-config-3fa91c2e` | labels `hermod-remote=<remote>`, `hermod-workspace=<workspace>` | `mutagen sync list --label-selector hermod-workspace=<workspace> --template '{{json .}}'` |
| Log (local) | `~/.cache/hermod/air/<key>.log` | — | — |

- **`@hermod-workspace`** is the workspace a worker belongs to. A workspace reads its workers by it, so no file on
  either workstation records it. `hermod-remote` lists every workspace on a remote, and the ends of the FS relays
  under it are the remote's path map (`workspace.Map`).
- **A relay's name is short, and its hash tells relays apart.** The remote and both ends are in the hash, so one
  project attached to two remotes has a relay to each, and two projects of one base name have one each; where a
  relay goes is in its labels and its ends, which Mutagen lists. Connecting a relay checks its remote end first.
  A relay is found by its ends, so one made under an earlier naming is leased under the name it has.
- **Origin** is the machine the session was started from: its hostname, or `HERMOD_ORIGIN` when set, reduced to
  letters, digits, dots and dashes. An empty `HERMOD_ORIGIN` leaves the tag out.
- **An FS relay is named after its two ends** and nothing else: not the worker, the agent, or what the files are.
  Any session that needs the same two ends finds the same relay and leases it.
- **The agent's own session name is not Hermod's to set.** Hermod passes no `--name`; a conversation Hermod runs
  is recognized by its tmux session.

### A worker's directory

The worker's directory on the remote, mode `0700`, holds what the running process needs and decides nothing:

| File | Holds |
|------|-------|
| `env` | the variables of the command the worker was started with: those the agent declares and the git identity |
| `hook-port`, `hook-token`, `hook-routes` | for a worker whose agent's hooks reach the client: the Net relay's remote port, the worker's token and the routes aimed at the client, for the hooks' [filter](#hooks) |
| `settings.json` | for a worker that runs Claude itself: the caller's hook settings as the agent rewrote them |
| the MCP configuration | for a worker that runs Claude itself: every `--mcp-config` value, inline or a file, as given with its paths mapped, so a server's credentials stay off the command line |
| the FIFO, the logs, the process ID | for a line-stream worker; a close waits on the process ID |

- **Only declared variables reach the remote.** `cli` reads the process environment once, and the agent takes from
  it only the variables it declares, so a local credential or setting never travels by default.
- **A command's inputs are its variables and its files.** A command executed on a workspace's `Host` carries its
  variables, which reach the worker through `env`. A file it names, such as Claude's settings, is placed through
  the `Launch`'s file function: it reaches the worker's directory as one of the `worker.Spec`'s `Files`, and the
  command names it by its path there, resolved before the command is built. An agent's command is plain argv and
  variables, with no shell in front. `worker` gives the process its directory as `HERMOD_WORKER_DIR`, a name it
  declares itself.
- **Secrets never sit on a command line.** `env` and the other files are written over ssh stdin, and secrets reach
  the remote only inside this directory or the worker's own stdin.
- **Setup leaves stdin for the worker.** Every setup command runs with stdin from `/dev/null`: a program such as
  Claude's SDK writes its first message the moment the process starts, and a setup command that inherits stdin
  would consume it.

### Line streams

A line-stream worker reads its stdin from a FIFO that its tmux session holds open, so the process never sees EOF,
and appends its stdout and stderr to logs. Attaching tails the logs and copies the client's input into the FIFO
one complete line at a time, so a connection dropped mid-line never hands the process part of a message. A tail
of a log holds the connection's stdin open, writing nothing, and ends as soon as it closes: a reader that left
while the process writes nothing leaves no tail behind.

### Hooks

An agent's hooks reach the local client through a Net relay and its filter. The agent rewrites each hook of its
settings, a URL and its headers, with a function `session` gives it in the `Launch`. `air` says which hook is
Air's (`air.IsHook`), and `cli` hands that to `session`: the first such hook is the client's endpoint, and every
hook to it is aimed at a port on the remote and carries a token generated for the worker; a hook to another
loopback endpoint is left out and logged by scheme, host and path; any other hook is kept. The filter accepts only
the worker's token and only the routes the function aimed, maps the paths in the bodies, and substitutes the
client's current token. The worker's token
is needed because a loopback port on a shared remote is reachable by every user there, and it keeps a running
agent's settings valid across restarts of the client, whose own token changes with every run. The port is picked
free on the remote; when it is taken before `ssh -R` binds it, the session runs without its Net relay and logs it,
and the next one tries the same port again.

`session` reads the client's current endpoint from the caller's settings through the agent's `Hooks`, which starts
nothing. It picks the port through `workspace`'s `FreePort`, and records the port, the worker's token and the aimed
routes in the worker's directory through the `Host` the worker starts on. A session that attaches to a running
worker reads them back through `workspace`'s `Look` and builds the same filter; a worker whose directory records
none runs without the hooks' Net relay, and the session logs it.

### Data between the client and the agent

```
LOCAL                                                              REMOTE

 chat
 requests   Air ──ACP──► air acp: route, map paths ──► IO relay ═══►  adapter stdin ──► claude, one per chat
 responses  Air ◄──ACP── air acp: map paths, own IDs ◄─ IO relay ◄═══  adapter stdout
 errors     log ◄───────────────────────────────────── IO relay ◄═══  adapter stderr

 terminal
 screen     tty ◄──────────────────────────────────── IO relay ◄═══►  claude in tmux
 history    ~/.claude ◄─────────────────────────────── FS relay ◄═══►  transcripts

 both
 hooks      Air URL ◄─ filter (token, routes, paths) ◄─ Net relay ◄═══  POST to the remote port
 files      project ◄───────────────────────────────── FS relay ◄═══►  project
```

## The command-line seam

`cli` is the only package that reads the process: its arguments, its environment, its streams and the name it was
started under. It resolves each value once, an argument winning over its variable, builds one request, picks the
agent implementation the command names, and calls one use case. Started as `claude`, the binary builds the same
request `hermod attach -- claude ARGS…` builds. No package below `cli` imports the command-line framework or looks
at the environment.

Started as `claude`, stdout belongs to Claude's caller: all of Hermod's own output, the dry-run plan included,
goes to stderr and to the [log](#names-and-tags), created with mode `0600`.

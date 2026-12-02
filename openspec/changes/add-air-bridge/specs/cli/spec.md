## MODIFIED Requirements

### Requirement: Single-command invocation
The CLI SHALL accept an invocation of the form `hermod attach [<remote>] [flags] [-- <command>...]`, where
`<remote>` names an `~/.ssh/config` host alias. When no remote argument is given, the CLI SHALL take the remote
from `HERMOD_REMOTE`. When neither is given, the CLI SHALL print usage and exit with a non-zero status without
starting any sync or remote process. The bare `hermod <remote>` form SHALL NOT be accepted.

#### Scenario: Remote alias provided
- **WHEN** the user runs `hermod attach prod-box`
- **THEN** Hermod resolves the effective configuration for the `prod-box` host alias and attaches to it

#### Scenario: Remote from the environment
- **WHEN** the user runs `hermod attach` with `HERMOD_REMOTE=prod-box` set
- **THEN** Hermod resolves the effective configuration for the `prod-box` host alias

#### Scenario: Argument wins over the environment
- **WHEN** the user runs `hermod attach dev-box` with `HERMOD_REMOTE=prod-box` set
- **THEN** Hermod resolves the effective configuration for the `dev-box` host alias

#### Scenario: Missing remote
- **WHEN** the user runs `hermod attach` with no positional argument and `HERMOD_REMOTE` unset
- **THEN** the CLI prints usage and exits non-zero
- **AND** no Mutagen session, SSH connection, or tmux session is started

#### Scenario: Bare form refused
- **WHEN** the user runs `hermod prod-box`
- **THEN** the CLI exits non-zero without starting any sync or remote process

### Requirement: Fully resolve the run from one invocation
Every Hermod command SHALL determine every effective setting for its run — among them the remote, the tmux session
name, the working directory, the remote command, the origin name, the relayed ports and dry-run mode — from the
invocation's arguments, its environment and their defaults before any sync or remote process begins, an argument
always winning over the environment. Each Hermod process SHALL resolve its own invocation and SHALL NOT set the
environment of another Hermod process to steer it. Once a run starts, Hermod SHALL NOT prompt interactively for
missing values; the invocation alone determines the run.

#### Scenario: Settings resolved before anything runs
- **WHEN** the user issues a valid invocation
- **THEN** all effective settings are resolved from the arguments, the environment and their defaults
- **AND** no sync or remote process starts until resolution is complete

#### Scenario: Origin from the environment
- **WHEN** the user runs `hermod attach prod-box` with `HERMOD_ORIGIN=laptop` set
- **THEN** the run names its origin `laptop` instead of the local hostname

### Requirement: Session name flag and default
The CLI SHALL accept a `-s <name>` flag naming the tmux session that `hermod attach` runs a command in when the
command is not an agent's conversation. When `-s` is omitted, the CLI SHALL default the name to a slug of the
working directory's remote path (its home-relative path with separators replaced by dashes, or a full path slug
when outside home), so distinct projects sharing a base name do not collide on one tmux session. The name SHALL NOT
name any file relay: a file relay is named after its two ends and its remote.

#### Scenario: Explicit session name
- **WHEN** the user runs `hermod attach prod-box -s my-session`
- **THEN** the command runs in the tmux session `my-session`

#### Scenario: Default session name from directory path
- **WHEN** the user runs `hermod attach prod-box` from `~/dev/repos/myproj`
- **THEN** the command runs in the tmux session `dev-repos-myproj`

#### Scenario: Two sessions share one project's files
- **WHEN** the user runs `hermod attach prod-box -s one` and `hermod attach prod-box -s two` in the same project
- **THEN** both tmux sessions work on the files of the one file relay that covers the project

### Requirement: Working-directory flag and default
The CLI SHALL accept a `-C <dir>` flag selecting the local directory the run works in. When `-C` is omitted, the CLI
SHALL use the current working directory. The command SHALL run in the directory's remote path, and the directory's
files SHALL be relayed to the remote as the `file-sync` capability specifies.

#### Scenario: Explicit working directory
- **WHEN** the user runs `hermod attach prod-box -C ~/work/api`
- **THEN** the run works in `~/work/api` rather than the current directory
- **AND** the command runs in the remote path that `~/work/api` is relayed to

#### Scenario: Default working directory
- **WHEN** the user runs `hermod attach prod-box` with no `-C`
- **THEN** the run works in the current working directory

### Requirement: Passthrough of the remote command
Everything after a `--` separator SHALL be the command and arguments to run on the remote. When no `--` args are
supplied, the remote SHALL run the user's login shell; no environment variable SHALL supply the command. The command SHALL be passed through verbatim and run as a long-running process in a
worker, a `claude` command included; only the `claude` stand-in reads Claude's command line, as the
`agent-session` capability specifies.

#### Scenario: Passthrough args forwarded verbatim
- **WHEN** the user runs `hermod attach prod-box -- htop -d 5`
- **THEN** the remote runs `htop -d 5` exactly as given

#### Scenario: No command at all
- **WHEN** the user runs `hermod attach prod-box` with no `--`
- **THEN** the remote runs the user's login shell

#### Scenario: A claude command is passed through
- **WHEN** the user runs `hermod attach prod-box -- claude --resume <uuid>`
- **THEN** the remote runs `claude --resume <uuid>` in a worker named after the directory, as any other command

### Requirement: Dry-run flag
The CLI SHALL accept a `-n` (dry-run) flag. When set, Hermod SHALL print each command it would run, as a line that
can be pasted, and SHALL run none of them.

#### Scenario: Dry-run requested
- **WHEN** the user runs `hermod attach prod-box -n`
- **THEN** Hermod prints the commands it would run
- **AND** no Mutagen session, SSH connection, or tmux session is started or changed

## ADDED Requirements

### Requirement: Relay a remote port to a local port
`hermod attach` SHALL accept a `-R <remote-port>:<local-port>` flag, any number of times. For each one, while the run
is attached, a connection to `<remote-port>` on the remote SHALL reach `<local-port>` on the local workstation's
loopback, passed through unfiltered. A `-R` naming a local host or address SHALL fail before anything starts. The
relayed port SHALL belong to the run that asked for it and SHALL NOT be shared with another run in the same project.
A port another process listens on on the remote, over IPv4, IPv6 or both, SHALL NOT be relayed, and the run SHALL
say so.

#### Scenario: A local listener reached from the remote
- **WHEN** the user runs `hermod attach prod-box -R 9000:8080` and a process on the remote connects to port 9000
- **THEN** the connection reaches `localhost:8080` on the local workstation

#### Scenario: Several ports
- **WHEN** the user runs `hermod attach prod-box -R 9000:8080 -R 9001:8081`
- **THEN** both ports are relayed for the run

#### Scenario: A port taken over one address family
- **WHEN** a process on the remote listens on port 9000 over IPv4 alone, and the user runs
  `hermod attach prod-box -R 9000:8080`
- **THEN** port 9000 is not relayed, for IPv6's callers either, and the run says so

#### Scenario: Port gone with the run
- **WHEN** the run that asked for `-R 9000:8080` detaches
- **THEN** a connection to port 9000 on the remote no longer reaches `localhost:8080`

#### Scenario: A relay to another host
- **WHEN** the user runs `hermod attach prod-box -R 9000:db.internal:5432`
- **THEN** Hermod fails, naming the `REMOTE_PORT:LOCAL_PORT` form, before any relay, sync or worker starts

### Requirement: Warnings reach the session, and strict mode stops on them
`hermod attach` SHALL by default join the worker without a relay it was asked for and cannot set up (a `-R` relay, or
the relay of a Claude session's hooks), print a warning that names the relay and the reason to stderr, and show
the same warnings on the worker's screen once it is joined, until a key is pressed, since the worker's screen hides
stderr until the user detaches. With `--strict`, `hermod attach` SHALL instead stop before joining the worker, exit
non-zero with the warnings as the reason, and give up the relays it set up as a failed attach does. A strict attach
that stops SHALL close a worker it started itself, so no worker it made is left running unjoined, and SHALL leave
running a worker it found running. The stand-in SHALL NOT stop on a warning, since every argument it is given is
Claude's.

#### Scenario: A taken port shown in the session
- **WHEN** the user runs `hermod attach prod-box -R 8080:3000` and port 8080 is taken on the remote
- **THEN** Hermod prints `no relay from remote port 8080 to local port 3000: …` to stderr
- **AND** joins the worker, whose screen shows the same warning until a key is pressed

#### Scenario: A taken port stops a strict attach
- **WHEN** the session's worker already runs, and the user runs `hermod attach prod-box --strict -R 8080:3000` while
  port 8080 is taken on the remote
- **THEN** Hermod exits non-zero with `no relay from remote port 8080 to local port 3000: …` as the reason
- **AND** it does not join the worker, which keeps running, and the project's file relay is left suspended as after a detach

#### Scenario: A strict attach closes the worker it started
- **WHEN** no worker runs under the session's name, and the user runs
  `hermod attach prod-box --strict -R 8080:3000` while port 8080 is taken on the remote
- **THEN** Hermod exits non-zero with the warning as the reason
- **AND** the worker it started for the attach no longer runs

#### Scenario: A strict attach with nothing to warn of
- **WHEN** the user runs `hermod attach prod-box --strict -R 8080:3000` and port 8080 is free on the remote
- **THEN** Hermod joins the worker as without `--strict`

### Requirement: Graceful shutdown
Every Hermod command SHALL stop its work at the first SIGINT, SIGTERM or SIGHUP and then give up what it holds (the relay
leases, the attached workspaces) within a teardown deadline: `--teardown-timeout`, else `HERMOD_TEARDOWN_TIMEOUT`,
else 10 seconds, counted from the first signal or from the start of the teardown, whichever is first. At the deadline, or at a second SIGINT or SIGTERM, the command
SHALL exit at once with an error, abandoning what is left; a SIGHUP after the first signal SHALL NOT end the teardown.
A command started with SIGHUP ignored SHALL keep ignoring it. The stand-in SHALL take the deadline from
`HERMOD_TEARDOWN_TIMEOUT` alone. A signal that ends an attach SHALL leave the caller's terminal as it was before the
attach, as a detach from the keyboard does: in the mode it had, with no mouse tracking or alternate screen left on.

#### Scenario: Terminal restored after a signal
- **WHEN** `hermod attach -- sleep 600` runs on a terminal, its worker's tmux has `mouse on`, and the run receives
  SIGINT
- **THEN** the run detaches and exits, and the terminal echoes and ends lines as before the attach, and scrolling
  sends no mouse sequences to the shell

#### Scenario: Teardown within the deadline
- **WHEN** an attached run receives SIGTERM and its relays settle in time
- **THEN** it detaches the workspace and exits

#### Scenario: Teardown cut by the deadline
- **WHEN** an attached run receives SIGTERM and detaching takes longer than the teardown deadline
- **THEN** it exits with an error at the deadline, and its file relays are left Disconnected

#### Scenario: Teardown without a signal
- **WHEN** `hermod air acp`'s stdin closes with no signal and detaching hangs
- **THEN** it exits with an error at the teardown deadline, counted from the start of the teardown

#### Scenario: Terminal closed
- **WHEN** the terminal running `hermod attach prod-box` is closed while its worker runs
- **THEN** the run detaches as at SIGTERM, though the terminal and its stderr are gone: the leases are suspended and
  the workspace's file relays paused, and repeated hangups do not cut the detach short

#### Scenario: Second signal
- **WHEN** a run that is tearing down receives a second SIGINT
- **THEN** it exits at once with an error

#### Scenario: Deadline from the environment
- **WHEN** the user runs `hermod attach prod-box` with `HERMOD_TEARDOWN_TIMEOUT=30s` and no `--teardown-timeout`
- **THEN** the run's teardown deadline is 30 seconds

### Requirement: Every Hermod process logs to a size-rotated file
Every Hermod process, `hermod attach`, the stand-in, `hermod air acp` and `hermod air configure`, SHALL log to a
file besides wherever it reports, each line timestamped and naming the process's PID and command. Each project SHALL
have a log of its own, named after its workspace and shared by every process of the project; what concerns no
single project SHALL go to a general log beside them. A log SHALL be rotated once it passes a maximum size, keeping a
number of rotated files. The directory, the maximum size, the number kept and the level SHALL default to
`~/.cache/hermod/log` (under `$XDG_CACHE_HOME` when set), 10 MiB, 3 and `info`, each overridden by
`HERMOD_LOG_DIR`, `HERMOD_LOG_MAX_SIZE`, `HERMOD_LOG_KEEP` and `HERMOD_LOG_LEVEL`; a value that cannot be read SHALL
fail the command before it runs. At the `debug` level, `hermod air acp` SHALL log every ACP message it reads and
writes, tagged with its project and chat, with every environment variable's and header's value masked. A log that
cannot be opened SHALL cost only that log, and no command SHALL print where the logs are.

#### Scenario: A project's lines in its own log
- **WHEN** `hermod attach prod-box` runs in a project
- **THEN** what its session logs is written to that project's log, each line naming its PID and `attach`
- **AND** its start and its end are written to the general log

#### Scenario: Several processes share a project's log
- **WHEN** two Hermod processes of one project log while the log passes its maximum size
- **THEN** the log is rotated once, and every line of either process is whole in the log or a rotated file

#### Scenario: ACP messages at the debug level
- **WHEN** `hermod air acp` runs with `HERMOD_LOG_LEVEL=debug` and Air opens a chat whose MCP server carries an
  environment variable
- **THEN** the messages of the open are logged with the chat they belong to
- **AND** the variable's value is logged masked

#### Scenario: A log that cannot be opened
- **WHEN** the log directory cannot be written
- **THEN** the command says so on stderr and runs as it would with its logs

#### Scenario: A variable that cannot be read
- **WHEN** a command runs with `HERMOD_LOG_LEVEL=loud`
- **THEN** it exits non-zero naming the variable, without starting any sync or remote process

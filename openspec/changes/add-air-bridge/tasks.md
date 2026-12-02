What the change delivers, grouped by the capabilities of its specs. How it is built is in
[ARCHITECTURE](../../../docs/ARCHITECTURE.md) and the git history.

## 1. File relays and workers

- [x] 1.1 File relays identified by the remote and their two ends, `two-way-safe`, with Mutagen as the registry of synced roots
- [x] 1.2 Both roots created before a new relay; a status probe that fails is never read as a missing relay
- [x] 1.3 Workers as tmux sessions tagged with their workspace and origin, kept while they run and removed when they fail and are attached again
- [x] 1.4 Relays shared by a workspace's sessions, paused while a worker remains and removed when none does

## 2. Sessions and the stand-in

- [x] 2.1 `hermod attach` with `-R`, the environment fallbacks and bounded teardown
- [x] 2.2 The `claude` stand-in: calls that run once, terminal conversations decided from the conversation's and the worker's states, transcripts carried both ways
- [x] 2.3 Hooks carried to Air through a relayed port with a token of the worker's own
- [x] 2.4 One path map for arguments, hook bodies and ACP messages
- [x] 2.5 `hermod status`: a directory's workspace, its relays with their holders and its workers, read only, with `--json`

## 3. Air

- [x] 3.1 `hermod air configure`: one `acp.json` entry per remote, and the terminal-mode setup printed
- [x] 3.2 `hermod air acp`: each project's chats in one adapter on the remote, routed over Air's one connection
- [x] 3.3 Hide, mark done, load and reopen as Air sends them, a second open of a shown chat as a reload; a project's adapter ended with its last running conversation
- [x] 3.4 The notification back-channel removed

## 4. Documentation

- [x] 4.1 README.md, docs/ARCHITECTURE.md and docs/air-integration.md follow the command line and the code
- [x] 4.2 `openspec validate add-air-bridge --strict` passes

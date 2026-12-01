package claude

import (
	"context"
	"errors"
	"path"
	"strings"

	"github.com/zerlok/hermod/internal/core/application/session"
	"github.com/zerlok/hermod/internal/core/foundation/pathmap"
)

// ErrNoTerminal is a call that holds a conversation, made by a caller that is
// not on a terminal: a program holds a conversation over ACP instead.
var ErrNoTerminal = errors.New("claude: a conversation runs on a terminal only")

// AttachOptions are the options of the session a `claude` command line asks
// for, argv being Claude's program and its arguments, on top of those of an
// attach of a long-running process, and whether it is a call that runs once,
// with session.Run, rather than one session.Attach attaches. a answers for
// the remote and local for this workstation; terminal is whether the caller
// is on one.
//
//   - A subcommand, `--version` or `--help`, or `-p` with no conversation
//     ends by itself: it runs once, with no worker and no relay. Claude reads
//     a subcommand only as its first argument, so a later word is a prompt or
//     an option's value.
//   - `--session-id <uuid>` or `--resume <uuid>` is a conversation, whatever
//     its input format: one driven over stream-json is still one
//     conversation. Its worker is keyed by it, and the directory where Claude
//     keeps the project's transcripts is relayed with the project. With
//     `--fork-session`, Claude writes the resumed conversation under a new
//     UUID, so only `--session-id` names it; a fork without one is keyed by
//     no UUID known in advance.
//   - Anything else, including `--resume` with no UUID (Claude's own picker),
//     runs as any long-running command does.
//
// Every call but one that ends by itself needs a terminal: without one it is
// ErrNoTerminal.
func (a Agent) AttachOptions(argv []string, local Agent, terminal bool) (opts []session.AttachOption, once bool, err error) {
	opts = []session.AttachOption{session.WithArgs(argv...)}
	var call args
	if len(argv) > 0 && path.Base(argv[0]) == Program {
		call = scan(argv[1:])
	}
	id := call.key()
	switch {
	case call.subcommand || call.info || (call.print && id == ""):
		return opts, true, nil
	case !terminal:
		return nil, false, ErrNoTerminal
	case id != "":
		return append(opts, session.WithConversation(a, id), session.WithPlaces(a.transcripts(local))), false, nil
	}
	return opts, false, nil
}

// transcripts is the FS relay between the directories where this
// workstation's Claude and the remote's keep the transcripts of the session's
// directory, so the remote's Claude finds the conversation's.
func (a Agent) transcripts(local Agent) session.Place {
	return func(ctx context.Context, dir string, paths pathmap.Map) (pathmap.Place, error) {
		l, err := local.StateDir(ctx, dir)
		if err != nil {
			return pathmap.Place{}, err
		}
		r, err := a.StateDir(ctx, paths.ToRemote(dir))
		if err != nil {
			return pathmap.Place{}, err
		}
		return pathmap.Place{Local: l, Remote: r}, nil
	}
}

// isConversation reports whether argv, Claude's arguments without its program,
// runs a conversation Claude stores under a UUID.
func isConversation(argv []string) bool { return scan(argv).key() != "" }

// subcommands are Claude's subcommands. Each runs to completion without
// a conversation, so none is a conversation whatever else its arguments say.
var subcommands = map[string]bool{
	"agents": true, "attach": true, "auth": true, "auto-mode": true, "config": true,
	"doctor": true, "gateway": true, "import": true, "install": true, "logs": true,
	"mcp": true, "migrate-installer": true, "plugin": true, "plugins": true,
	"purge": true, "respawn": true, "rm": true, "setup-token": true, "stop": true,
	"kill": true, "ultrareview": true, "update": true, "upgrade": true,
}

// args is what an attach needs from Claude's arguments.
type args struct {
	subcommand bool
	info       bool // --version or --help: Claude prints and exits
	print      bool
	sessionID  string // from --session-id
	resume     string // from --resume <uuid>
	fork       bool   // --fork-session: the resumed conversation gets a new UUID
}

// key is the UUID the conversation Claude writes is stored under:
// --session-id when given, else the resumed one's own, unless a fork gives it
// a new one.
func (a args) key() string {
	switch {
	case a.sessionID != "":
		return a.sessionID
	case a.fork:
		return ""
	default:
		return a.resume
	}
}

// scan reads Claude's arguments, stopping at `--`, after which every word is a
// prompt. An option's value is read in both the `--opt value` and `--opt=value`
// forms.
func scan(words []string) args {
	var a args
	if len(words) > 0 {
		a.subcommand = subcommands[words[0]]
	}
	for i := 0; i < len(words); i++ {
		name, value, inline := splitOption(words[i])
		// next is the option's value: the inline one, else the next word.
		next := func() string {
			if inline {
				return value
			}
			if i+1 < len(words) {
				i++
				return words[i]
			}
			return ""
		}
		switch name {
		case "--":
			return a
		case "-v", "--version", "-h", "--help":
			a.info = true
		case "-p", "--print":
			a.print = true
		case "--session-id":
			if v := next(); isSessionID(v) {
				a.sessionID = v
			}
		case "--fork-session":
			a.fork = true
		case "-r", "--resume":
			// --resume takes an optional value: a UUID resumes that
			// conversation, and anything else is Claude's picker or a search
			// term, which is left to Claude, so a following word that is no
			// UUID stays unread.
			if inline {
				if isSessionID(value) {
					a.resume = value
				}
			} else if i+1 < len(words) && isSessionID(words[i+1]) {
				i++
				a.resume = words[i]
			}
		}
	}
	return a
}

// splitOption reads a word as an option in the `--opt=value` form: a word that
// starts with '-' and holds an '=' is the option before the first '=' and its
// value after. Any other word is whole, as a prompt, a path or a JSON value
// holding an '=' is not an option.
func splitOption(word string) (name, value string, inline bool) {
	if !strings.HasPrefix(word, "-") {
		return word, "", false
	}
	return strings.Cut(word, "=")
}

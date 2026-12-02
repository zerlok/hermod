package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strconv"
	"strings"

	"github.com/zerlok/hermod/internal/core/domain/relay"
	"github.com/zerlok/hermod/internal/core/domain/worker"
	"github.com/zerlok/hermod/internal/core/foundation/pathmap"
)

// Every name Hermod gives starts with prefix, so its relays, workers and lock
// files are told apart from ones made by hand or under earlier names.
const prefix = "hermod-"

// The Mutagen labels an FS relay carries: the remote lists every workspace on
// it, and the workspace lists its own relays.
const (
	labelRemote    = "hermod-remote"
	labelWorkspace = "hermod-workspace"
)

// The tags a worker carries: the workspace it belongs to, by which the
// workspace reads its workers, and the machine it was started from.
const (
	tagWorkspace = "hermod-workspace"
	tagOrigin    = "hermod-origin"
)

// relayHashLen is how many hex digits of the hash of a relay's remote and
// ends its name carries: the name shows only the local root's base, so the
// hash tells apart the relays a name alone would not.
const relayHashLen = 8

// maxRelayBase bounds the part of a relay's name taken from its local root's
// base name, in bytes, so a name stays short enough to read.
const maxRelayBase = 24

// remoteLabel is the label the remote's relays are listed by.
func remoteLabel(host string) relay.Label { return relay.NewLabel(labelRemote, host) }

// workspaceLabel is the label a workspace's relays are listed by.
func workspaceLabel(workspace string) relay.Label { return relay.NewLabel(labelWorkspace, workspace) }

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// relayName is the name of the FS relay between place's two ends on host,
// `hermod-<base>-<hash>`: <base> is the local root's base name, as the
// developer knows the project, and <hash> is of the remote and both ends. It
// depends on those alone, so every session that needs the same two ends finds
// the same relay, and one project relayed to two remotes, or two projects of
// one base name, has a relay of its own each. Where the relay goes is in its
// labels and its ends, which Mutagen lists. A relay's name is also its
// workspace's label value, and stays well within the longest one.
func relayName(host string, place pathmap.Place) string {
	local, remote := path.Clean(place.Local), path.Clean(place.Remote)
	tag := hash(host + "\x00" + remote + "\x00" + local)[:relayHashLen]
	base := strings.Trim(relay.NameWord(path.Base(local)), "-")
	if len(base) > maxRelayBase {
		base = strings.TrimRight(base[:maxRelayBase], "-")
	}
	if base == "" {
		return prefix + tag
	}
	return prefix + base + "-" + tag
}

// ioName is the name of the IO relay to key's stdio on host. A line stream's
// single reader is enforced by its lock, so every process names it alike.
func ioName(host string, key worker.Key) string {
	return prefix + relay.NameWord(host) + "-io-" + key.String()
}

// netName is the name of the Net relay from port on host.
func netName(host string, port int) string {
	return netPrefix(host) + strconv.Itoa(port)
}

// netPrefix starts the name of every Net relay on host.
func netPrefix(host string) string { return prefix + relay.NameWord(host) + "-net-" }

// netPort is the remote port of the Net relay named name on host; ok is false
// for a name netName gives no Net relay of host.
func netPort(host, name string) (port int, ok bool) {
	rest, ok := strings.CutPrefix(name, netPrefix(host))
	if !ok {
		return 0, false
	}
	port, err := strconv.Atoi(rest)
	if err != nil || port < 1 || strconv.Itoa(port) != rest {
		return 0, false
	}
	return port, true
}

// fsLabels are the labels of a relay that workspace makes on host.
func fsLabels(host, workspace string) []relay.Label {
	return []relay.Label{remoteLabel(host), workspaceLabel(workspace)}
}

// ConversationKey is the key of the worker that runs the agent's conversation
// id, `hermod-<id>`.
func ConversationKey(id string) (Key, error) { return worker.NewKey(prefix + id) }

// ConversationOf is the conversation ID the worker under key runs, as
// ConversationKey named it; ok is false for a key that names no conversation.
// A conversation's ID is a UUID, which tells its key apart from a plain
// attach's worker named after a directory that starts like one.
func ConversationOf(key Key) (id string, ok bool) {
	id, ok = strings.CutPrefix(key.String(), prefix)
	if !ok || !isUUID(id) {
		return "", false
	}
	return id, true
}

// isUUID reports whether s is a UUID in its text form, 8-4-4-4-12 hex digits.
func isUUID(s string) bool {
	groups := strings.Split(s, "-")
	if len(groups) != 5 {
		return false
	}
	for i, n := range []int{8, 4, 4, 4, 12} {
		g := groups[i]
		if len(g) != n || strings.ContainsFunc(g, func(r rune) bool {
			return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F')
		}) {
			return false
		}
	}
	return true
}

// adapterKey is the key of the worker that runs the agent program's adapter
// for workspace, `hermod-acp-<workspace>` with the workspace's own prefix left
// out: one per workspace.
func adapterKey(workspace string) (worker.Key, error) {
	return worker.NewKey(prefix + "acp-" + strings.TrimPrefix(workspace, prefix))
}

// origin is the machine a session was started from as a tag value: letters,
// digits, dots and dashes, "" when nothing of it is left.
func origin(name string) string {
	return strings.Trim(strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.':
			return r
		default:
			return '-'
		}
	}, name), "-.")
}

// workerTags are the tags of a worker workspace starts; an origin that reduces
// to nothing leaves its tag out.
func workerTags(workspace, from string) ([]worker.Tag, error) {
	ws, err := worker.NewTag(tagWorkspace, workspace)
	if err != nil {
		return nil, err
	}
	tags := []worker.Tag{ws}
	if o := origin(from); o != "" {
		t, err := worker.NewTag(tagOrigin, o)
		if err != nil {
			return nil, err
		}
		tags = append(tags, t)
	}
	return tags, nil
}

// remoteRoot is where a new workspace joins the local directory dir on the
// remote: a directory below the local home lies at the same path below the
// remote one, the home itself under its base name, and any other directly
// under the remote home as its whole path in one segment. Syncing a whole home
// onto the remote home both ways would carry every dotfile across, and a root
// outside the home may not be writable there.
func remoteRoot(localHome, remoteHome, dir string) string {
	if rel, ok := pathmap.Under(dir, localHome); ok {
		if rel == "." {
			rel = path.Base(dir)
		}
		return path.Join(remoteHome, rel)
	}
	return path.Join(remoteHome, strings.ReplaceAll(strings.Trim(dir, "/"), "/", "-"))
}

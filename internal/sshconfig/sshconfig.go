// Package sshconfig reads the user's ssh client configuration: what a remote
// can be named by. It runs nothing.
package sshconfig

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Hosts are the concrete host aliases of home's ~/.ssh/config, sorted.
func Hosts(home string) ([]string, error) {
	f, err := os.Open(filepath.Join(home, ".ssh", "config"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ParseHosts(f), nil
}

// ParseHosts is the concrete Host aliases of an ssh_config, sorted, without
// the pattern entries (those containing '*' or '?') that cannot be connected
// to directly.
func ParseHosts(r io.Reader) []string {
	seen := map[string]struct{}{}
	var hosts []string
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 || !strings.EqualFold(fields[0], "Host") {
			continue
		}
		for _, alias := range fields[1:] {
			if strings.ContainsAny(alias, "*?") {
				continue
			}
			if _, dup := seen[alias]; dup {
				continue
			}
			seen[alias] = struct{}{}
			hosts = append(hosts, alias)
		}
	}
	sort.Strings(hosts)
	return hosts
}

package sshconfig

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseHosts(t *testing.T) {
	cases := []struct {
		name   string
		config string
		want   []string
	}{
		{"concrete aliases, sorted", "Host prod-box\nHost dev a\n", []string{"a", "dev", "prod-box"}},
		{"patterns left out", "Host *\nHost web-?\nHost prod\n", []string{"prod"}},
		{"case-insensitive keyword, duplicates once", "host prod\nHOST prod\n", []string{"prod"}},
		{"none", "Match all\n", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseHosts(strings.NewReader(tc.config)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("hosts %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHosts(t *testing.T) {
	cases := []struct {
		name    string
		config  *string // nil for no config file
		want    []string
		wantErr bool
	}{
		{"a config", new("Host prod\n"), []string{"prod"}, false},
		{"no config", nil, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if tc.config != nil {
				if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(home, ".ssh", "config"), []byte(*tc.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := Hosts(home)
			if (err != nil) != tc.wantErr || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Hosts = %q, %v, want %q and an error: %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

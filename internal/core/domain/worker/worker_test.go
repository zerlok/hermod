package worker

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/zerlok/hermod/internal/core/foundation/envs"
)

func mustKey(t *testing.T, name string) Key {
	t.Helper()
	k, err := NewKey(name)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestNewKey(t *testing.T) {
	cases := []struct {
		name    string
		wantErr bool
	}{
		{"hermod-0b5e", false},
		{"hermod-acp-ws_1", false},
		{"me@box+1", false},
		{"", true},
		{"-s", true},
		{"a.b", true},
		{"a:b", true},
		{"a/b", true},
		{"a b", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewKey(tc.name); (err != nil) != tc.wantErr {
				t.Errorf("NewKey(%q) error = %v, want error %v", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestNewTag(t *testing.T) {
	cases := []struct {
		name, value string
		wantErr     bool
	}{
		{"hermod-workspace", "hermod-box-api-1f2e", false},
		{"hermod-origin", "laptop.local", false},
		{"", "x", true},
		{"Hermod_x", "v", false},
		{"a b", "x", true},
		{"a}#{b", "x", true},
		{"hermod-origin", "", true},
		{"hermod-origin", "a b", false},
		{"hermod-origin", "a;", false},
		{"hermod-origin", "a\tb", true},
		{"hermod-origin", "a\nb", true},
	}
	for _, tc := range cases {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			if _, err := NewTag(tc.name, tc.value); (err != nil) != tc.wantErr {
				t.Errorf("NewTag(%q, %q) error = %v, want error %v", tc.name, tc.value, err, tc.wantErr)
			}
		})
	}
}

func TestSpecCheck(t *testing.T) {
	cases := []struct {
		name string
		spec func(t *testing.T) Spec
	}{
		{"no key", func(t *testing.T) Spec { return Spec{} }},
		{"unknown form", func(t *testing.T) Spec { return Spec{Key: mustKey(t, "k"), Form: Form(7)} }},
		{"a reserved file", func(t *testing.T) Spec { return Spec{Key: mustKey(t, "k"), Files: []File{{Name: "env"}}} }},
		{"a file outside the directory", func(t *testing.T) Spec { return Spec{Key: mustKey(t, "k"), Files: []File{{Name: "../x"}}} }},
		{"a log's read position", func(t *testing.T) Spec { return Spec{Key: mustKey(t, "k"), Files: []File{{Name: "out.log.pos"}}} }},
		{"a hidden file", func(t *testing.T) Spec { return Spec{Key: mustKey(t, "k"), Files: []File{{Name: ".x"}}} }},
		{"a file twice", func(t *testing.T) Spec {
			return Spec{Key: mustKey(t, "k"), Files: []File{{Name: "a.json"}, {Name: "a.json"}}}
		}},
		{"a variable no shell can set", func(t *testing.T) Spec {
			return Spec{Key: mustKey(t, "k"), Process: Process{Vars: envs.New(envs.VarPlain("A.B", "1"))}}
		}},
		{"a zero tag", func(t *testing.T) Spec { return Spec{Key: mustKey(t, "k"), Tags: []Tag{{}}} }},
		{"the variable the worker sets itself", func(t *testing.T) Spec {
			return Spec{Key: mustKey(t, "k"), Process: Process{Vars: envs.New(envs.VarPlain(EnvDir, "/elsewhere"))}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.spec(t).Check(); err == nil {
				t.Error("Check succeeded")
			}
		})
	}
}

func TestFilePrintsMasked(t *testing.T) {
	cases := []struct {
		format string
		file   File
		secret string
	}{
		{"%v", File{Name: "token", Content: []byte("tok-1")}, "tok-1"},
		{"%+v", File{Name: "token", Content: []byte("tok-2")}, "tok-2"},
		{"%#v", File{Name: "token", Content: []byte("tok-3")}, "tok-3"},
		{"%s", File{Name: "token", Content: []byte("tok-4")}, "tok-4"},
		{"%q", File{Name: "token", Content: []byte("tok-5")}, "tok-5"},
	}
	for _, tc := range cases {
		t.Run(tc.format, func(t *testing.T) {
			if got := fmt.Sprintf(tc.format, tc.file); strings.Contains(got, tc.secret) || !strings.Contains(got, tc.file.Name) {
				t.Errorf("Sprintf(%s) = %q", tc.format, got)
			}
		})
	}
}

func TestLookFile(t *testing.T) {
	look := Look{Files: []File{{Name: "port", Content: []byte("1")}}}
	cases := []struct {
		name   string
		file   string
		want   File
		wantOK bool
	}{
		{"a file the look found", "port", File{Name: "port", Content: []byte("1")}, true},
		{"a file the directory lacks", "token", File{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := look.File(tc.file)
			if ok != tc.wantOK || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("File = %v %v, want %v %v", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

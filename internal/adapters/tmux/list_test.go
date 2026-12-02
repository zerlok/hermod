package tmux

import (
	"context"
	"reflect"
	"testing"

	"github.com/zerlok/hermod/internal/core/domain/worker"
)

// TestListReadsTags checks that a listing reads the tags it is asked for in
// the same command, and leaves out a tag a session lacks.
func TestListReadsTags(t *testing.T) {
	cases := []struct {
		name      string
		sessions  map[string]fakeSession
		read      []string
		want      map[string]map[string]string
		wantCalls [][]string
	}{
		{
			name: "an origin, carried or not",
			sessions: map[string]fakeSession{
				"hermod-a": {state: worker.Running, tags: map[string]string{"@hermod-workspace": "ws", "@hermod-origin": "laptop"}},
				"hermod-b": {state: worker.Exited, tags: map[string]string{"@hermod-workspace": "ws"}},
			},
			read:      []string{"hermod-origin"},
			want:      map[string]map[string]string{"hermod-a": {"hermod-origin": "laptop"}, "hermod-b": {}},
			wantCalls: [][]string{listOf("@hermod-workspace", "@hermod-origin")},
		},
		{
			name: "nothing asked",
			sessions: map[string]fakeSession{
				"hermod-a": {state: worker.Running, tags: map[string]string{"@hermod-workspace": "ws", "@hermod-origin": "laptop"}},
			},
			want:      map[string]map[string]string{"hermod-a": {}},
			wantCalls: [][]string{listOf("@hermod-workspace")},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &fakeRemote{sessions: tc.sessions}
			found, err := testRemote(r, r).List(context.Background(), mustTag(t, "hermod-workspace", "ws"), tc.read...)
			if err != nil {
				t.Fatalf("List() error: %v", err)
			}
			got := map[string]map[string]string{}
			for _, l := range found {
				got[l.Worker.Key().String()] = l.Tags
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("tags %v, want %v", got, tc.want)
			}
			var calls [][]string
			for _, c := range r.calls {
				calls = append(calls, c.args)
			}
			if !reflect.DeepEqual(calls, tc.wantCalls) {
				t.Errorf("calls = %q, want %q", calls, tc.wantCalls)
			}
		})
	}
}

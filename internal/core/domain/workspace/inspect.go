package workspace

import (
	"context"
	"slices"
	"sort"

	"github.com/zerlok/hermod/internal/core/domain/relay"
	"github.com/zerlok/hermod/internal/core/domain/worker"
	"github.com/zerlok/hermod/internal/core/foundation/pathmap"
)

// Inspection is everything of a workspace one read finds: its relays with
// what each reports and the local processes that lease it, and its workers
// with their states and origins. It is read from the stores of each, as
// State is, and never kept.
type Inspection struct {
	Name    string
	Root    pathmap.Place // the project FS relay's ends, as they are or as a first attach would join them
	State   State
	FS      []FSRelay
	Nets    []NetRelay
	Workers []InspectedWorker
}

// FSRelay is one FS relay of the workspace.
type FSRelay struct {
	relay.Listed
	Project bool     // the workspace's own project relay, not another directory's
	Holders []Holder // the processes that lease it
}

// NetRelay is a Net relay leased by a process that leases the workspace's
// relays too: its listener lives in that process, which is all that ties it
// to a workspace.
type NetRelay struct {
	Port    int      // the port on the remote
	Holders []Holder // the processes that lease it
}

// InspectedWorker is one worker of the workspace.
type InspectedWorker struct {
	Key     Key
	State   WorkerState
	Origin  string   // the machine it was started from; "" when it carries none
	Holders []Holder // the processes joined to its stdio
}

// Inspect reads the workspace's members, their health and their leases. It
// only reads, and leases nothing.
func (w *Workspace) Inspect(ctx context.Context) (Inspection, error) {
	listed, err := w.relays(ctx)
	if err != nil {
		return Inspection{}, err
	}
	tag, err := worker.NewTag(tagWorkspace, w.name)
	if err != nil {
		return Inspection{}, err
	}
	workers, err := w.remote.Workers.List(ctx, tag, tagOrigin)
	if err != nil {
		return Inspection{}, err
	}
	held, err := relay.Holders(w.local.Locks)
	if err != nil {
		return Inspection{}, err
	}
	in := Inspection{
		Name:  w.name,
		Root:  w.root,
		State: Members{Relays: listed, Workers: workers}.State(),
	}
	ours := map[int]bool{} // the processes that lease the workspace's FS or IO relays
	mark := func(hs []Holder) {
		for _, h := range hs {
			ours[h.PID] = true
		}
	}
	for _, l := range listed {
		hs := held[l.Name]
		mark(hs)
		in.FS = append(in.FS, FSRelay{Listed: l, Project: l.Name == w.name, Holders: hs})
	}
	for _, l := range workers {
		hs := held[ioName(w.remote.Host, l.Worker.Key())]
		mark(hs)
		in.Workers = append(in.Workers, InspectedWorker{
			Key: l.Worker.Key(), State: l.State, Origin: l.Tags[tagOrigin], Holders: hs,
		})
	}
	for name, hs := range held {
		port, ok := netPort(w.remote.Host, name)
		if ok && slices.ContainsFunc(hs, func(h Holder) bool { return ours[h.PID] }) {
			in.Nets = append(in.Nets, NetRelay{Port: port, Holders: hs})
		}
	}
	sort.Slice(in.Nets, func(i, j int) bool { return in.Nets[i].Port < in.Nets[j].Port })
	return in, nil
}

// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"cmp"
	"slices"
)

// A fold is the notification of several updates merged into one.
// Set.enqueue makes one once maxQueue notifications, or maxQueueChanges
// changes and operations, wait, so that the queue stays bounded while
// delivery is slow or stuck. It keeps one change of state and one override
// operation per var, the latest (see foldedVar), however many updates it
// folds, and delivers them in update order (see unfold). Each add takes
// constant time per change and operation. Set.queueMu guards a fold until
// drain takes it; drain then owns it.
type fold struct {
	updates int         // updates folded
	vars    []foldedVar // in the order of their first change or operation
	index   map[int]int // the index in vars of each var, by its index in Set.entries
	order   uint64      // changes and operations added
}

// A foldedVar is what a fold keeps of a var: the merge of its changes (see
// merge), and the latest operation on its override with the origin and
// the Set.OnOverride functions of its update. changed and opOrder order
// them among those of the other vars; 0 means none.
type foldedVar struct {
	change  stateChange
	changed uint64
	op      pendingOp
	origin  string
	hooks   []*overrideHook
	opOrder uint64
}

// newFold returns an empty fold.
func newFold() *fold { return &fold{index: make(map[int]int)} }

// add folds n, the notification of one update, into f.
func (f *fold) add(n notification) {
	f.updates++
	for _, c := range n.changes {
		v := f.at(c.e)
		f.order++
		v.merge(c)
		v.changed = f.order
	}
	if n.ops != nil {
		for _, p := range n.ops.ops {
			v := f.at(p.e)
			f.order++
			v.op, v.origin, v.hooks, v.opOrder = p, n.ops.origin, n.ops.hooks, f.order
		}
	}
}

// at returns what f keeps of e, added if f has nothing of e yet.
func (f *fold) at(e entry) *foldedVar {
	i := e.common().index
	j, ok := f.index[i]
	if !ok {
		j = len(f.vars)
		f.index[i] = j
		f.vars = append(f.vars, foldedVar{})
	}
	return &f.vars[j]
}

// merge folds c, a later change of the var of v, into the change v keeps.
// The result goes from the state before the first change (prev) to the
// state of the latest (st). It is a valueChange if any of them was, as the
// version of the value is then new, so the observers are called and
// MetricsHooks.Changed reports it (see Set.notify). Otherwise it has the
// latest kind that is a change, such as a pending restart cleared after it
// was required. Its hidden values keep the latest of each source.
func (v *foldedVar) merge(c stateChange) {
	if v.changed == 0 {
		v.change = c
		return
	}
	old := v.change
	v.change.st = c.st
	switch {
	case old.kind == valueChange || c.kind == valueChange:
		v.change.kind = valueChange
	case c.kind != noChange:
		v.change.kind = c.kind
	}
	if len(c.hidden) > 0 {
		hidden := slices.Clone(old.hidden)
		for _, h := range c.hidden {
			if i := slices.IndexFunc(hidden, func(x hiddenValue) bool { return x.src == h.src }); i >= 0 {
				hidden[i] = h
			} else {
				hidden = append(hidden, h)
			}
		}
		v.change.hidden = hidden
	}
}

// unfold returns what f delivers:
//   - the change of each var, in the order of their latest changes;
//   - the calls of Set.OnOverride, one per origin, in the order of the
//     latest operation of each origin. A call holds, in operation order,
//     the latest operation of each var whose latest operation has that
//     origin, with the functions registered at the latest update of the
//     origin.
//
// So a function of Set.OnOverride registered while updates were folded
// may get the operations of updates applied before it was registered.
func (f *fold) unfold() ([]stateChange, []*overrideCall) {
	byChange := make([]*foldedVar, 0, len(f.vars))
	var byOp []*foldedVar
	for i := range f.vars {
		v := &f.vars[i]
		if v.changed != 0 {
			byChange = append(byChange, v)
		}
		if v.opOrder != 0 {
			byOp = append(byOp, v)
		}
	}
	slices.SortFunc(byChange, func(a, b *foldedVar) int { return cmp.Compare(a.changed, b.changed) })
	changes := make([]stateChange, len(byChange))
	for i, v := range byChange {
		changes[i] = v.change
	}
	if len(byOp) == 0 {
		return changes, nil
	}
	slices.SortFunc(byOp, func(a, b *foldedVar) int { return cmp.Compare(a.opOrder, b.opOrder) })
	type group struct {
		call *overrideCall
		last uint64 // the order of its latest operation
	}
	var groups []*group
	byOrigin := make(map[string]*group)
	for _, v := range byOp {
		g := byOrigin[v.origin]
		if g == nil {
			g = &group{call: &overrideCall{origin: v.origin}}
			byOrigin[v.origin] = g
			groups = append(groups, g)
		}
		g.call.ops = append(g.call.ops, v.op)
		g.call.hooks, g.last = v.hooks, v.opOrder
	}
	slices.SortFunc(groups, func(a, b *group) int { return cmp.Compare(a.last, b.last) })
	calls := make([]*overrideCall, len(groups))
	for i, g := range groups {
		calls[i] = g.call
	}
	return changes, calls
}

package model

import (
	"strconv"
	"testing"
)

func stackedPR(key string, number, pos int, head, headSHA, base, baseSHA string, m Mergeable) PullRequest {
	return PullRequest{
		PRURL: "https://github.com/o/r/pull/" + strconv.Itoa(number), TicketKey: key, Number: number,
		HeadRef: head, HeadSHA: headSHA, BaseRef: base, BaseSHA: baseSHA, Mergeable: m,
		Stack: &PRStack{Number: 7, Position: pos, Size: 3, BaseRef: "main"},
	}
}

func TestStackGroups(t *testing.T) {
	standalone := PullRequest{PRURL: "https://github.com/o/r/pull/1", Number: 1, Mergeable: MergeableMergeable}
	a := stackedPR("X-1", 10, 1, "agent/x-1", "a1", "main", "m0", MergeableMergeable)
	b := stackedPR("X-2", 11, 2, "agent/x-2", "b1", "agent/x-1", "a1", MergeableMergeable)
	c := stackedPR("X-3", 12, 3, "agent/x-3", "c1", "agent/x-2", "b1", MergeableMergeable)

	// Unordered input, clean stack: one group bottom first, no flags, base
	// sha from the bottom layer.
	groups := StackGroups([]PullRequest{c, standalone, a, b})
	if len(groups) != 1 {
		t.Fatalf("groups = %+v", groups)
	}
	g := groups[0]
	if g.Number != 7 || g.Size != 3 || g.BaseRef != "main" || g.BaseSHA != "m0" || len(g.Members) != 3 ||
		g.Members[0].Number != 10 || g.Members[2].Number != 12 || g.NeedsStackRebase || g.StackConflict || g.Why != "" {
		t.Fatalf("clean group = %+v", g)
	}

	// A push to the bottom without a stack rebase: layer 2 needs one.
	a2 := a
	a2.HeadSHA = "a2"
	g = StackGroups([]PullRequest{a2, b, c})[0]
	if !g.NeedsStackRebase || g.Members[0].NeedsStackRebase || !g.Members[1].NeedsStackRebase || g.Members[2].NeedsStackRebase {
		t.Fatalf("needs rebase = %+v", g)
	}

	// A conflicting middle layer blocks itself and the layer above.
	b2 := b
	b2.Mergeable = MergeableConflicting
	g = StackGroups([]PullRequest{a, b2, c})[0]
	if !g.StackConflict || g.Members[0].StackConflict || !g.Members[1].StackConflict || !g.Members[2].StackConflict {
		t.Fatalf("stack conflict = %+v", g)
	}
	s := StackSummaryFor([]StackGroup{g}, c)
	if s == nil || !s.StackConflict || s.Position != 3 || s.BaseSHA != "m0" {
		t.Fatalf("summary for top = %+v", s)
	}
	if StackSummaryFor([]StackGroup{g}, standalone) != nil {
		t.Fatal("standalone PR got a stack summary")
	}

	// A gap (merged bottom) says nothing about the layer above it.
	g = StackGroups([]PullRequest{c})[0]
	if g.NeedsStackRebase || len(g.Members) != 1 {
		t.Fatalf("gap group = %+v", g)
	}

	if got := StackGroups(nil); got == nil || len(got) != 0 {
		t.Fatalf("empty = %#v", got)
	}
}

func TestPRStackValid(t *testing.T) {
	for _, s := range []*PRStack{nil, {}, {Number: 1}, {Number: 1, Position: 3, Size: 2}, {Number: 1, Position: 1, Size: -1}} {
		if s.Valid() || s.Clean() != nil {
			t.Errorf("%+v valid", s)
		}
	}
	if s := (&PRStack{Number: 1, Position: 2, Size: 0, BaseRef: " main "}).Clean(); s == nil || s.BaseRef != "main" {
		t.Fatalf("clean = %+v", s)
	}
	var none *PRStack
	if !none.Equal(nil) || none.Equal(&PRStack{Number: 1, Position: 1}) {
		t.Fatal("Equal with nil")
	}
	pr := PullRequest{Stack: &PRStack{Number: 4, Position: 1, Size: 2}}
	if !pr.IsStacked() || pr.Summary().Stack == nil || pr.Summary().Stack.Number != 4 {
		t.Fatalf("summary stack = %+v", pr.Summary().Stack)
	}
	if (PullRequest{}).Summary().Stack != nil {
		t.Fatal("standalone summary has a stack")
	}
}

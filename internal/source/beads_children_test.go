package source

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// childRunner replays `bd show` for the parent, hands out sequential IDs for
// `bd create`, and records every call.
type childRunner struct {
	calls    [][]string
	parent   string // JSON for `show <parentID> --json`
	failOn   string // subcommand (optionally "dep") that fails
	nextID   int
	failFrom int // fail every create from this 1-based index; 0 = never
	creates  int
}

func (r *childRunner) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, args)
	switch args[0] {
	case "show":
		return []byte(r.parent), nil
	case "create":
		r.creates++
		if r.failFrom > 0 && r.creates >= r.failFrom {
			return nil, fmt.Errorf("create refused")
		}
		r.nextID++
		return []byte(fmt.Sprintf(`{"id":"sunstone-epic.%d"}`, r.nextID)), nil
	}
	if r.failOn == args[0] {
		return nil, fmt.Errorf("%s refused", args[0])
	}
	return []byte("{}"), nil
}

func (r *childRunner) with(sub string) [][]string {
	var out [][]string
	for _, c := range r.calls {
		if c[0] == sub {
			out = append(out, c)
		}
	}
	return out
}

const parentOpenClaimed = `[{"id":"sunstone-epic","status":"in_progress","assignee":"kelos:sunstone-beads","labels":["sunstoneos","kelos-ready"]}]`

func childSource(t *testing.T, r *childRunner) *BeadsSource {
	t.Helper()
	t.Setenv(beadsPasswordEnv, "x")
	return &BeadsSource{
		Prefix:         "sunstone",
		ServerHost:     "dolt.example",
		Claim:          &BeadsClaim{Actor: "kelos:sunstone-beads"},
		CreateChildren: &BeadsCreateChildren{Labels: []string{"kelos-ready"}},
		Run:            r.run,
	}
}

func proposal(n int) string {
	var kids []map[string]string
	for i := 1; i <= n; i++ {
		kids = append(kids, map[string]string{"title": fmt.Sprintf("Stage %d", i), "description": fmt.Sprintf("Do stage %d", i)})
	}
	b, _ := json.Marshal(map[string]any{"children": kids})
	return "Plan done.\n" + childrenBegin + "\n" + string(b) + "\n" + childrenEnd + "\n"
}

func cand(resp string) ChildCandidate {
	return ChildCandidate{Key: "task-1", ParentID: "sunstone-epic", Response: resp}
}

func TestChildrenCreatesAChainOnePerStage(t *testing.T) {
	r := &childRunner{parent: parentOpenClaimed}
	out := childSource(t, r).CreateChildBeads(context.Background(), []ChildCandidate{cand(proposal(3))})
	if len(out) != 1 || out[0].Err != nil || out[0].Action != ChildActionCreated || !out[0].Terminal {
		t.Fatalf("outcome = %+v", out)
	}
	creates := r.with("create")
	if len(creates) != 3 {
		t.Fatalf("creates = %d, want 3", len(creates))
	}
	for _, c := range creates {
		joined := strings.Join(c, " ")
		for _, want := range []string{"--parent=sunstone-epic", "kelos-ready", "kelos-child", "--actor kelos:sunstone-beads"} {
			if !strings.Contains(joined, want) {
				t.Errorf("create %q lacks %q", joined, want)
			}
		}
	}
	deps := r.with("dep")
	if len(deps) != 2 {
		t.Fatalf("dep calls = %d, want 2 (stage 2 on 1, stage 3 on 2): %v", len(deps), deps)
	}
	if strings.Join(deps[0], " ") != "dep add sunstone-epic.2 sunstone-epic.1 --actor kelos:sunstone-beads" ||
		strings.Join(deps[1], " ") != "dep add sunstone-epic.3 sunstone-epic.2 --actor kelos:sunstone-beads" {
		t.Errorf("dep calls = %v", deps)
	}
}

func TestChildrenMarksTheParentBeforeCreatingAnything(t *testing.T) {
	r := &childRunner{parent: parentOpenClaimed}
	childSource(t, r).CreateChildBeads(context.Background(), []ChildCandidate{cand(proposal(1))})
	var firstCreate, splitLabel = -1, -1
	for i, c := range r.calls {
		j := strings.Join(c, " ")
		if c[0] == "create" && firstCreate < 0 {
			firstCreate = i
		}
		if c[0] == "label" && strings.Contains(j, childSplitLabel) && splitLabel < 0 {
			splitLabel = i
		}
	}
	if splitLabel < 0 || firstCreate < 0 || splitLabel > firstCreate {
		t.Fatalf("split marker at %d must precede first create at %d: %v", splitLabel, firstCreate, r.calls)
	}
}

func TestChildrenCapIsEnforced(t *testing.T) {
	r := &childRunner{parent: parentOpenClaimed}
	out := childSource(t, r).CreateChildBeads(context.Background(), []ChildCandidate{cand(proposal(9))})
	if out[0].Action != ChildActionSkipped || !out[0].Terminal || len(r.with("create")) != 0 {
		t.Fatalf("outcome = %+v, creates = %d", out[0], len(r.with("create")))
	}
}

func TestChildrenCapIsConfigurable(t *testing.T) {
	r := &childRunner{parent: parentOpenClaimed}
	s := childSource(t, r)
	s.CreateChildren.MaxChildren = 2
	if out := s.CreateChildBeads(context.Background(), []ChildCandidate{cand(proposal(3))}); out[0].Action != ChildActionSkipped {
		t.Fatalf("outcome = %+v", out[0])
	}
	if out := s.CreateChildBeads(context.Background(), []ChildCandidate{cand(proposal(2))}); out[0].Action != ChildActionCreated {
		t.Fatalf("outcome = %+v", out[0])
	}
}

func TestChildrenRejectsBadProposals(t *testing.T) {
	cases := map[string]string{
		"no block":        "I did the plan but forgot the block",
		"two blocks":      proposal(1) + proposal(1),
		"not json":        childrenBegin + "\nnope\n" + childrenEnd,
		"no children":     childrenBegin + "\n{\"children\":[]}\n" + childrenEnd,
		"empty title":     childrenBegin + "\n{\"children\":[{\"title\":\" \",\"description\":\"d\"}]}\n" + childrenEnd,
		"unknown field":   childrenBegin + "\n{\"children\":[{\"title\":\"t\",\"description\":\"d\",\"labels\":[\"human-only\"]}]}\n" + childrenEnd,
		"title too long":  childrenBegin + "\n{\"children\":[{\"title\":\"" + strings.Repeat("a", 201) + "\",\"description\":\"d\"}]}\n" + childrenEnd,
		"flag-like title": childrenBegin + "\n{\"children\":[{\"title\":\"--actor evil\",\"description\":\"d\"}]}\n" + childrenEnd,
	}
	for name, resp := range cases {
		t.Run(name, func(t *testing.T) {
			r := &childRunner{parent: parentOpenClaimed}
			out := childSource(t, r).CreateChildBeads(context.Background(), []ChildCandidate{cand(resp)})
			if out[0].Action != ChildActionSkipped || !out[0].Terminal || len(r.with("create")) != 0 {
				t.Fatalf("outcome = %+v, creates = %d", out[0], len(r.with("create")))
			}
		})
	}
}

func TestChildrenRefusesIneligibleParents(t *testing.T) {
	cases := map[string]string{
		"already split":  `[{"id":"sunstone-epic","status":"in_progress","assignee":"kelos:sunstone-beads","labels":["kelos-split"]}]`,
		"is a child":     `[{"id":"sunstone-epic","status":"in_progress","assignee":"kelos:sunstone-beads","labels":["kelos-child"]}]`,
		"other assignee": `[{"id":"sunstone-epic","status":"in_progress","assignee":"someone","labels":[]}]`,
		"closed":         `[{"id":"sunstone-epic","status":"closed","assignee":"kelos:sunstone-beads","labels":[]}]`,
	}
	for name, parent := range cases {
		t.Run(name, func(t *testing.T) {
			r := &childRunner{parent: parent}
			out := childSource(t, r).CreateChildBeads(context.Background(), []ChildCandidate{cand(proposal(2))})
			if out[0].Action != ChildActionSkipped || !out[0].Terminal || len(r.with("create")) != 0 || len(r.with("label")) != 0 {
				t.Fatalf("outcome = %+v, calls = %v", out[0], r.calls)
			}
		})
	}
}

func TestChildrenParentOutsidePrefixIsRefused(t *testing.T) {
	r := &childRunner{parent: parentOpenClaimed}
	c := cand(proposal(1))
	c.ParentID = "other-epic"
	out := childSource(t, r).CreateChildBeads(context.Background(), []ChildCandidate{c})
	if out[0].Action != ChildActionSkipped || len(r.calls) != 0 {
		t.Fatalf("outcome = %+v, calls = %v", out[0], r.calls)
	}
}

func TestChildrenPartialFailureFlagsTheParentForAHumanAndIsTerminal(t *testing.T) {
	r := &childRunner{parent: parentOpenClaimed, failFrom: 2}
	out := childSource(t, r).CreateChildBeads(context.Background(), []ChildCandidate{cand(proposal(3))})
	if out[0].Action != ChildActionError || !out[0].Terminal {
		t.Fatalf("outcome = %+v", out[0])
	}
	var flagged bool
	for _, c := range r.with("label") {
		if strings.Contains(strings.Join(c, " "), childNeedsHumanLabel) {
			flagged = true
		}
	}
	if !flagged {
		t.Fatalf("parent was not labelled %s: %v", childNeedsHumanLabel, r.calls)
	}
	if len(r.with("create")) != 2 {
		t.Fatalf("creates = %d, want 2 (stop at the first failure)", len(r.with("create")))
	}
}

func TestChildrenRequiresClaimActorAndPassword(t *testing.T) {
	r := &childRunner{parent: parentOpenClaimed}
	s := childSource(t, r)
	s.Claim = nil
	if out := s.CreateChildBeads(context.Background(), []ChildCandidate{cand(proposal(1))}); out[0].Err == nil || len(r.calls) != 0 {
		t.Fatalf("outcome = %+v, calls = %v", out[0], r.calls)
	}
	s = childSource(t, r)
	t.Setenv(beadsPasswordEnv, "")
	if out := s.CreateChildBeads(context.Background(), []ChildCandidate{cand(proposal(1))}); out[0].Err == nil || len(r.calls) != 0 {
		t.Fatalf("outcome = %+v, calls = %v", out[0], r.calls)
	}
}

func TestChildrenRefusesAnIDOutsideThePrefixFromCreate(t *testing.T) {
	r := &childRunner{parent: parentOpenClaimed}
	s := childSource(t, r)
	s.Run = func(ctx context.Context, d string, args ...string) ([]byte, error) {
		if args[0] == "create" {
			r.calls = append(r.calls, args)
			return []byte(`{"id":"other-1"}`), nil
		}
		return r.run(ctx, d, args...)
	}
	out := s.CreateChildBeads(context.Background(), []ChildCandidate{cand(proposal(2))})
	if out[0].Action != ChildActionError || len(r.with("dep")) != 0 {
		t.Fatalf("outcome = %+v, calls = %v", out[0], r.calls)
	}
}

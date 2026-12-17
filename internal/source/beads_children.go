package source

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	// childrenBegin and childrenEnd delimit the proposal in a plan Task's final
	// message. Each must sit on a line of its own.
	childrenBegin = "KELOS-CHILDREN-BEGIN"
	childrenEnd   = "KELOS-CHILDREN-END"

	// childSplitLabel marks a parent whose children were (or are being) created.
	// It is written BEFORE the first child, so a repeat run can never create a
	// second set.
	childSplitLabel = "kelos-split"
	// childChildLabel marks every created child. A child may not split again
	// (depth 1).
	childChildLabel = "kelos-child"
	// childNeedsHumanLabel is put on a parent whose split failed half way.
	childNeedsHumanLabel = "needs-human"

	defaultMaxChildren = 8
	maxChildTitle      = 200
	maxChildDesc       = 8000

	// ChildActionCreated is reported when the whole chain was created.
	ChildActionCreated = "created"
	// ChildActionSkipped is reported when nothing was written.
	ChildActionSkipped = "skipped"
	// ChildActionError is reported when a write failed.
	ChildActionError = "error"
)

// BeadsCreateChildren configures creating child beads from a plan Task's
// proposal.
type BeadsCreateChildren struct {
	// MaxChildren caps the chain length. Zero means the default (8).
	MaxChildren int
	// Labels are put on every child, so a child can be picked up by the same
	// spawner (for example "kelos-ready").
	Labels []string
}

// ChildCandidate is a finished Task that may carry a proposal.
type ChildCandidate struct {
	// Key identifies the candidate to the caller (the Task name).
	Key string
	// ParentID is the bead the Task was spawned for.
	ParentID string
	// Response is the Task's final message, decoded.
	Response string
}

// ChildOutcome reports what happened to one candidate.
type ChildOutcome struct {
	Key      string
	ParentID string
	Action   string
	// Reason is fixed text written by this package; it never contains agent text.
	Reason string
	// Terminal means the answer cannot change, so the caller stops offering it.
	Terminal bool
	Err      error
}

// ChildCreator is implemented by sources that can create child beads.
type ChildCreator interface {
	CreateChildBeads(ctx context.Context, candidates []ChildCandidate) []ChildOutcome
}

type childProposal struct {
	Title       string `json:"title"`
	Description string `json:"description"`
}

func (s *BeadsSource) maxChildren() int {
	if s.CreateChildren != nil && s.CreateChildren.MaxChildren > 0 {
		return s.CreateChildren.MaxChildren
	}
	return defaultMaxChildren
}

// parseChildProposal returns the children in the single marked block of text.
// The block must hold {"children":[{"title","description"},...]} and nothing
// else: unknown fields are refused, so an agent cannot pick labels, parents or
// types for the beads it asks for. The reason is fixed text.
func parseChildProposal(text string, max int) ([]childProposal, string) {
	var blocks []string
	var cur []string
	in := false
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r", ""), "\n") {
		switch t := strings.TrimSpace(line); {
		case t == childrenBegin:
			if in {
				return nil, "the proposal has a nested begin marker"
			}
			in, cur = true, nil
		case t == childrenEnd:
			if !in {
				return nil, "the proposal has an end marker with no begin"
			}
			blocks = append(blocks, strings.Join(cur, "\n"))
			in = false
		case in:
			cur = append(cur, line)
		}
	}
	if in {
		return nil, "the proposal block is not closed"
	}
	if len(blocks) != 1 {
		return nil, fmt.Sprintf("expected exactly one proposal block, found %d", len(blocks))
	}
	var doc struct {
		Children []childProposal `json:"children"`
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(blocks[0])))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, "the proposal block is not the expected JSON"
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, "the proposal block has content after the JSON"
	}
	if len(doc.Children) == 0 {
		return nil, "the proposal has no children"
	}
	if len(doc.Children) > max {
		return nil, fmt.Sprintf("the proposal has more than the %d children allowed", max)
	}
	for _, c := range doc.Children {
		title := strings.TrimSpace(c.Title)
		switch {
		case title == "":
			return nil, "a child has an empty title"
		case len(title) > maxChildTitle:
			return nil, "a child title is too long"
		case strings.HasPrefix(title, "-"):
			return nil, "a child title starts with a dash"
		case len(c.Description) > maxChildDesc:
			return nil, "a child description is too long"
		}
	}
	return doc.Children, ""
}

// CreateChildBeads creates the proposed chain for each candidate: one child bead
// per stage under the parent, stage N+1 depending on stage N, every child
// carrying the configured labels plus kelos-child.
func (s *BeadsSource) CreateChildBeads(ctx context.Context, candidates []ChildCandidate) []ChildOutcome {
	out := make([]ChildOutcome, 0, len(candidates))
	for _, c := range candidates {
		o := s.createChildrenFor(ctx, c)
		o.Key, o.ParentID = c.Key, c.ParentID
		out = append(out, o)
	}
	return out
}

func childSkipped(reason string) ChildOutcome {
	return ChildOutcome{Action: ChildActionSkipped, Reason: reason, Terminal: true}
}

func childFailed(reason string, err error) ChildOutcome {
	return ChildOutcome{Action: ChildActionError, Reason: reason, Terminal: true, Err: err}
}

func (s *BeadsSource) createChildrenFor(ctx context.Context, c ChildCandidate) ChildOutcome {
	if s.CreateChildren == nil {
		return ChildOutcome{Action: ChildActionError, Reason: "creating child beads is not configured", Err: fmt.Errorf("when.beads.createChildren is not set")}
	}
	if s.Claim == nil || s.Claim.Actor == "" {
		return ChildOutcome{Action: ChildActionError, Reason: "creating child beads needs a claim actor", Err: fmt.Errorf("when.beads.createChildren requires when.beads.claim.actor")}
	}
	if os.Getenv(beadsPasswordEnv) == "" {
		return ChildOutcome{Action: ChildActionError, Reason: "the write password is missing", Err: fmt.Errorf("%s is not set", beadsPasswordEnv)}
	}
	if err := s.validateBeadID(c.ParentID); err != nil {
		return childSkipped("the parent is not a well-formed bead ID under the configured prefix")
	}
	kids, why := parseChildProposal(c.Response, s.maxChildren())
	if why != "" {
		return childSkipped(why)
	}

	d, err := s.beadDetail(ctx, c.ParentID)
	if err != nil {
		return ChildOutcome{Action: ChildActionError, Reason: "could not read the parent bead", Err: err}
	}
	switch {
	case d.Status == "closed":
		return childSkipped("the parent bead is already closed")
	case d.Assignee != s.Claim.Actor:
		return childSkipped("the parent bead is not claimed by the configured actor")
	case hasLabel(d.Labels, childSplitLabel):
		return childSkipped("the parent was already split")
	case hasLabel(d.Labels, childChildLabel):
		return childSkipped("a child bead may not be split again")
	}

	actor := []string{"--actor", s.Claim.Actor}
	// Mark first: from here a repeat run is refused, whatever happens next.
	if _, err := s.run(ctx, append([]string{"label", "add", c.ParentID, childSplitLabel}, actor...)...); err != nil {
		return ChildOutcome{Action: ChildActionError, Reason: "could not mark the parent as split", Err: fmt.Errorf("labelling bead %s: %w", c.ParentID, err)}
	}

	labels := append(append([]string{}, s.CreateChildren.Labels...), childChildLabel)
	var prev string
	for i, k := range kids {
		args := []string{
			"create", "--title=" + strings.TrimSpace(k.Title), "--description=" + k.Description,
			"--type=task", "--priority=2", "--parent=" + c.ParentID,
			"--labels=" + strings.Join(labels, ","), "--json",
		}
		raw, err := s.run(ctx, append(args, actor...)...)
		id, perr := parseCreatedID(raw)
		if err == nil && perr == nil {
			perr = s.validateBeadID(id)
		}
		if err != nil || perr != nil {
			if err == nil {
				err = perr
			}
			return s.splitFailed(ctx, c.ParentID, fmt.Sprintf("creating stage %d of %d failed", i+1, len(kids)), err)
		}
		if prev != "" {
			if _, err := s.run(ctx, append([]string{"dep", "add", id, prev}, actor...)...); err != nil {
				return s.splitFailed(ctx, c.ParentID, fmt.Sprintf("linking stage %d to stage %d failed", i+1, i), err)
			}
		}
		prev = id
	}
	return ChildOutcome{Action: ChildActionCreated, Terminal: true, Reason: fmt.Sprintf("created %d child beads as a chain", len(kids))}
}

// splitFailed flags a half-made split for a person. The parent already carries
// kelos-split, so nothing creates a second chain.
func (s *BeadsSource) splitFailed(ctx context.Context, parent, reason string, cause error) ChildOutcome {
	if _, err := s.run(ctx, "label", "add", parent, childNeedsHumanLabel, "--actor", s.Claim.Actor); err != nil {
		cause = fmt.Errorf("%w (and flagging the parent failed: %v)", cause, err)
	}
	return childFailed(reason+"; the parent is flagged for a person", cause)
}

func parseCreatedID(raw []byte) (string, error) {
	var one struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &one); err == nil && one.ID != "" {
		return one.ID, nil
	}
	var many []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &many); err == nil && len(many) == 1 && many[0].ID != "" {
		return many[0].ID, nil
	}
	return "", fmt.Errorf("could not read the new bead's ID from the create output")
}

type beadDetailInfo struct {
	Status   string
	Assignee string
	Labels   []string
}

// beadDetail reads a bead's status, assignee and labels.
func (s *BeadsSource) beadDetail(ctx context.Context, id string) (beadDetailInfo, error) {
	out, err := s.run(ctx, "show", id, "--json")
	if err != nil {
		return beadDetailInfo{}, fmt.Errorf("reading bead %s: %w", id, err)
	}
	var issues []struct {
		ID       string   `json:"id"`
		Status   string   `json:"status"`
		Assignee string   `json:"assignee"`
		Labels   []string `json:"labels"`
	}
	if err := json.Unmarshal(out, &issues); err != nil {
		return beadDetailInfo{}, fmt.Errorf("decoding bead %s: %w", id, err)
	}
	if len(issues) != 1 || issues[0].ID != id {
		return beadDetailInfo{}, fmt.Errorf("unexpected output reading bead %s", id)
	}
	return beadDetailInfo{Status: issues[0].Status, Assignee: issues[0].Assignee, Labels: issues[0].Labels}, nil
}

func hasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if l == want {
			return true
		}
	}
	return false
}

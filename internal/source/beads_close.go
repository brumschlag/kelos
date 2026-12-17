package source

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	// defaultCloseMaxPerCycle bounds how many candidates one cycle examines
	// when BeadsCloseOnMerge.MaxPerCycle is unset.
	defaultCloseMaxPerCycle = 20

	closesBeadKeyword = "Closes-bead:"

	// CloseActionClosed is reported when a bead was closed by this call.
	CloseActionClosed = "closed"
	// CloseActionSkipped is reported when nothing was written for a candidate.
	CloseActionSkipped = "skipped"
	// CloseActionError is reported when a step failed and may be retried.
	CloseActionError = "error"
)

var (
	// mergeSHAPattern is checked before the SHA is written into a close reason.
	mergeSHAPattern = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

	// prURLPattern matches the pull request URLs the agent output records.
	prURLPattern = regexp.MustCompile(`^/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/pull/([0-9]+)$`)
)

// BeadsCloseOnMerge configures closing beads whose pull request has merged.
type BeadsCloseOnMerge struct {
	// Repo is the "owner/name" repository whose pull requests may close beads.
	// A pull request URL in any other repository is ignored.
	Repo string

	// MaxPerCycle caps how many candidates one cycle examines. Zero means the
	// default.
	MaxPerCycle int
}

// PullRequest is the subset of a GitHub pull request the close step reads.
type PullRequest struct {
	Number   int
	State    string // "open" or "closed"
	Merged   bool
	MergeSHA string
	Body     string
}

// PullRequestGetter looks up a pull request. Tests replace it.
type PullRequestGetter interface {
	GetPullRequest(ctx context.Context, repo string, number int) (PullRequest, error)
}

// CloseCandidate is a Task that may have finished its bead's work.
type CloseCandidate struct {
	// Key identifies the candidate to the caller (the Task name).
	Key string
	// BeadID is the bead the Task was spawned for.
	BeadID string
	// PRURLs are the pull request URLs the Task recorded.
	PRURLs []string
}

// CloseOutcome reports what happened to one candidate.
type CloseOutcome struct {
	Key    string
	BeadID string
	Action string
	// Reason is written by this package from fixed text; it never contains pull
	// request text.
	Reason string
	// Terminal means re-examining the candidate later cannot change the answer,
	// so the caller may stop offering it.
	Terminal bool
	Err      error
}

// MergeCloser is implemented by sources that can close upstream items whose
// pull request has merged.
type MergeCloser interface {
	CloseMerged(ctx context.Context, candidates []CloseCandidate) []CloseOutcome
}

// parseClosesBead returns the value of the Closes-bead line and how many such
// lines the body has. Matching is case-sensitive and line-based; a line that
// starts with the keyword always counts, even when its value is malformed, so
// that a body cannot hide a second line behind odd formatting. Refs-bead lines
// are not matched. A line whose value is not a single token yields an id that
// can never pass the shape check.
func parseClosesBead(body string) (string, int) {
	var id string
	n := 0
	for _, line := range strings.Split(strings.ReplaceAll(body, "\r", ""), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, closesBeadKeyword) {
			continue
		}
		n++
		fields := strings.Fields(strings.TrimPrefix(line, closesBeadKeyword))
		if len(fields) == 1 {
			id = fields[0]
		} else {
			id = "invalid value"
		}
	}
	return id, n
}

// validateBeadID checks an ID is well formed and inside the configured prefix.
func (s *BeadsSource) validateBeadID(id string) error {
	if !beadIDPattern.MatchString(id) || !strings.HasPrefix(id, s.Prefix+"-") {
		return fmt.Errorf("%q is not a well-formed bead ID under prefix %q", id, s.Prefix)
	}
	return nil
}

func (s *BeadsSource) closeMaxPerCycle() int {
	if s.CloseOnMerge.MaxPerCycle > 0 {
		return s.CloseOnMerge.MaxPerCycle
	}
	return defaultCloseMaxPerCycle
}

// CloseMerged closes each candidate bead whose pull request has merged with
// exactly one matching "Closes-bead: <id>" line, provided the bead is claimed
// by the configured claim actor. Every other case writes nothing and says why.
//
// It does nothing unless CloseOnMerge is set. At most MaxPerCycle candidates
// are examined per call, one failed candidate never blocks the rest, and a
// close whose push failed is pushed again at the start of the next call.
func (s *BeadsSource) CloseMerged(ctx context.Context, candidates []CloseCandidate) []CloseOutcome {
	if s.CloseOnMerge == nil {
		return nil
	}

	if err := s.closePreflight(); err != nil {
		out := make([]CloseOutcome, 0, len(candidates))
		for _, c := range candidates {
			out = append(out, CloseOutcome{Key: c.Key, BeadID: c.BeadID, Action: CloseActionError, Reason: "close-on-merge is misconfigured", Err: err})
		}
		return out
	}

	if s.pushPending {
		if _, err := s.run(ctx, "dolt", "push"); err == nil {
			s.pushPending = false
		}
	}

	if limit := s.closeMaxPerCycle(); len(candidates) > limit {
		candidates = candidates[:limit]
	}
	out := make([]CloseOutcome, 0, len(candidates))
	for _, c := range candidates {
		o := s.closeOne(ctx, c)
		o.Key, o.BeadID = c.Key, c.BeadID
		out = append(out, o)
	}
	return out
}

func (s *BeadsSource) closePreflight() error {
	switch {
	case s.Claim == nil || s.Claim.Actor == "":
		return fmt.Errorf("closeOnMerge requires claim.actor: only beads claimed by that actor may be closed")
	case s.PullRequests == nil:
		return fmt.Errorf("closeOnMerge has no pull request client")
	case s.CloseOnMerge.Repo == "":
		return fmt.Errorf("closeOnMerge requires a repo")
	case s.Prefix == "":
		return fmt.Errorf("beads source requires a prefix to scope closing")
	case s.WorkDir == "":
		return fmt.Errorf("beads source requires a writable workDir")
	case os.Getenv(beadsPasswordEnv) == "":
		return fmt.Errorf("%s is not set: the Secret named by when.beads.secretRef must provide it", beadsPasswordEnv)
	}
	if _, err := os.Stat(filepath.Join(s.WorkDir, ".beads")); err != nil {
		return fmt.Errorf("beads clone is not ready: %w", err)
	}
	return nil
}

func skipped(terminal bool, format string, args ...any) CloseOutcome {
	return CloseOutcome{Action: CloseActionSkipped, Terminal: terminal, Reason: fmt.Sprintf(format, args...)}
}

func failed(reason string, err error) CloseOutcome {
	return CloseOutcome{Action: CloseActionError, Reason: reason, Err: err}
}

func (s *BeadsSource) closeOne(ctx context.Context, c CloseCandidate) CloseOutcome {
	if err := s.validateBeadID(c.BeadID); err != nil {
		return skipped(true, "refusing: %v", err)
	}

	// Pull requests outside the configured repository are never trusted: the
	// recorded URLs come from the agent's own output.
	var numbers []int
	for _, raw := range c.PRURLs {
		if n, ok := s.prNumber(raw); ok {
			numbers = append(numbers, n)
		}
	}
	if len(numbers) == 0 {
		return skipped(true, "no pull request in %s was recorded for this Task", s.CloseOnMerge.Repo)
	}

	var pending []string
	lastSkip := skipped(true, "no pull request authorized the close")
	for _, n := range numbers {
		pr, err := s.PullRequests.GetPullRequest(ctx, s.CloseOnMerge.Repo, n)
		if err != nil {
			return failed(fmt.Sprintf("could not read pull request #%d", n), err)
		}
		switch {
		case !pr.Merged && pr.State == "open":
			pending = append(pending, fmt.Sprintf("#%d", n))
			continue
		case !pr.Merged:
			lastSkip = skipped(true, "pull request #%d was closed without being merged", n)
			continue
		}

		out, done := s.closeForMergedPR(ctx, c, pr)
		if done {
			return out
		}
		lastSkip = out
	}
	if len(pending) > 0 {
		return skipped(false, "pull request %s is still open", strings.Join(pending, ", "))
	}
	return lastSkip
}

// closeForMergedPR returns done=true when it closed the bead or hit a
// retryable error. A not-done skip means this pull request does not authorize
// the close and the next one may.
func (s *BeadsSource) closeForMergedPR(ctx context.Context, c CloseCandidate, pr PullRequest) (CloseOutcome, bool) {
	id, count := parseClosesBead(pr.Body)
	if count != 1 {
		return skipped(true, "pull request #%d must carry exactly one Closes-bead line, found %d", pr.Number, count), false
	}
	if err := s.validateBeadID(id); err != nil {
		return skipped(true, "pull request #%d Closes-bead line is not a well-formed bead ID under prefix %q", pr.Number, s.Prefix), false
	}
	if id != c.BeadID {
		return skipped(true, "pull request #%d Closes-bead line does not match this Task's bead", pr.Number), false
	}
	if !mergeSHAPattern.MatchString(pr.MergeSHA) {
		return failed(fmt.Sprintf("pull request #%d has no usable merge commit", pr.Number), fmt.Errorf("merge sha %q is not a commit hash", pr.MergeSHA)), true
	}

	state, assignee, err := s.beadState(ctx, c.BeadID)
	if err != nil {
		return failed("could not read the bead", err), true
	}
	if state == "closed" {
		return skipped(true, "bead is already closed"), true
	}
	if assignee != s.Claim.Actor {
		return skipped(true, "bead is not claimed by the configured actor (different actor or unassigned)"), true
	}

	reason := fmt.Sprintf("Closed by Kelos: pull request #%d merged at %s.", pr.Number, pr.MergeSHA)
	if _, err := s.run(ctx, "close", c.BeadID, "--reason", reason, "--actor", s.Claim.Actor); err != nil {
		return failed("closing the bead failed", fmt.Errorf("closing bead %s: %w", c.BeadID, err)), true
	}
	if s.serverMode() {
		// Closed on the hub's SQL server directly; nothing local to push.
		return CloseOutcome{Action: CloseActionClosed, Terminal: true, Reason: reason}, true
	}
	if _, err := s.run(ctx, "dolt", "push"); err != nil {
		// The bead is closed locally only. Remember to push before the next
		// cycle, since a later "already closed" read cannot tell it was unpushed.
		s.pushPending = true
		return failed("the close was not pushed to the hub", fmt.Errorf("pushing close of bead %s: %w", c.BeadID, err)), true
	}
	return CloseOutcome{Action: CloseActionClosed, Terminal: true, Reason: reason}, true
}

// beadState reads a bead's status and assignee.
func (s *BeadsSource) beadState(ctx context.Context, id string) (status, assignee string, err error) {
	out, err := s.run(ctx, "show", id, "--json")
	if err != nil {
		return "", "", fmt.Errorf("reading bead %s: %w", id, err)
	}
	var issues []struct {
		ID       string `json:"id"`
		Status   string `json:"status"`
		Assignee string `json:"assignee"`
	}
	if err := json.Unmarshal(out, &issues); err != nil {
		return "", "", fmt.Errorf("decoding bead %s: %w", id, err)
	}
	if len(issues) != 1 || issues[0].ID != id {
		return "", "", fmt.Errorf("unexpected output reading bead %s", id)
	}
	return issues[0].Status, issues[0].Assignee, nil
}

// prNumber extracts the pull request number from a URL in the configured repo.
func (s *BeadsSource) prNumber(raw string) (int, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return 0, false
	}
	m := prURLPattern.FindStringSubmatch(u.Path)
	if m == nil || !strings.EqualFold(m[1]+"/"+m[2], s.CloseOnMerge.Repo) {
		return 0, false
	}
	n, err := strconv.Atoi(m[3])
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// GitHubPullRequests reads pull requests from the GitHub REST API.
type GitHubPullRequests struct {
	// BaseURL is the API root; empty means https://api.github.com.
	BaseURL string
	// Token returns the API token for each request.
	Token  func(ctx context.Context) (string, error)
	Client *http.Client
}

// GetPullRequest fetches one pull request of repo ("owner/name").
func (g *GitHubPullRequests) GetPullRequest(ctx context.Context, repo string, number int) (PullRequest, error) {
	base := strings.TrimRight(g.BaseURL, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/pulls/%d", base, repo, number), nil)
	if err != nil {
		return PullRequest{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if g.Token != nil {
		token, err := g.Token(ctx)
		if err != nil {
			return PullRequest{}, fmt.Errorf("resolving GitHub token: %w", err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	client := g.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return PullRequest{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return PullRequest{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return PullRequest{}, fmt.Errorf("GET pull request %s#%d: HTTP %d", repo, number, resp.StatusCode)
	}
	var raw struct {
		Number   int    `json:"number"`
		State    string `json:"state"`
		Merged   bool   `json:"merged"`
		MergeSHA string `json:"merge_commit_sha"`
		Body     string `json:"body"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return PullRequest{}, fmt.Errorf("decoding pull request %s#%d: %w", repo, number, err)
	}
	return PullRequest{Number: raw.Number, State: raw.State, Merged: raw.Merged, MergeSHA: raw.MergeSHA, Body: raw.Body}, nil
}

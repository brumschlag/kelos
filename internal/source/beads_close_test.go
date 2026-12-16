package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testMergeSHA = "0123456789abcdef0123456789abcdef01234567"

type fakePRs struct {
	prs   map[int]PullRequest
	err   map[int]error
	calls []string
}

func (f *fakePRs) GetPullRequest(_ context.Context, repo string, number int) (PullRequest, error) {
	f.calls = append(f.calls, fmt.Sprintf("%s#%d", repo, number))
	if err, ok := f.err[number]; ok {
		return PullRequest{}, err
	}
	pr, ok := f.prs[number]
	if !ok {
		return PullRequest{}, errors.New("not found")
	}
	return pr, nil
}

func mergedPR(body string) PullRequest {
	return PullRequest{Number: 7, State: "closed", Merged: true, MergeSHA: testMergeSHA, Body: body}
}

func showJSON(id, status, assignee string) string {
	return fmt.Sprintf(`[{"id":%q,"status":%q,"assignee":%q}]`, id, status, assignee)
}

func newCloseSource(t *testing.T, cli *fakeCLI, prs *fakePRs, bead string) *BeadsSource {
	t.Helper()
	src := newBeadsSource(t, cli, true)
	src.Claim = &BeadsClaim{Actor: "kelos:example"}
	src.CloseOnMerge = &BeadsCloseOnMerge{Repo: "example-org/example-repo"}
	src.PullRequests = prs
	if cli.output == nil {
		cli.output = map[string]string{}
	}
	if _, ok := cli.output["show"]; !ok {
		cli.output["show"] = showJSON(bead, "in_progress", "kelos:example")
	}
	return src
}

func candidate(bead string) CloseCandidate {
	return CloseCandidate{Key: "task-" + bead, BeadID: bead, PRURLs: []string{"https://github.com/example-org/example-repo/pull/7"}}
}

func TestBeadsCloseMergedWithClosesBeadCloses(t *testing.T) {
	cli := &fakeCLI{}
	prs := &fakePRs{prs: map[int]PullRequest{7: mergedPR("Fixes it.\n\nCloses-bead: pain-aaa\n")}}
	src := newCloseSource(t, cli, prs, "pain-aaa")

	out := src.CloseMerged(context.Background(), []CloseCandidate{candidate("pain-aaa")})

	if len(out) != 1 || out[0].Action != CloseActionClosed || out[0].Err != nil || !out[0].Terminal {
		t.Fatalf("outcome = %+v, want terminal closed", out)
	}
	c := cli.call("close")
	want := "close pain-aaa --reason Closed by Kelos: pull request #7 merged at " + testMergeSHA + ". --actor kelos:example"
	if c == nil || strings.Join(c, " ") != want {
		t.Errorf("close call = %v, want %q", c, want)
	}
	if cli.call("dolt") == nil {
		t.Error("expected the close to be pushed")
	}
	if prs.calls[0] != "example-org/example-repo#7" {
		t.Errorf("PR lookup = %v", prs.calls)
	}
}

func TestBeadsCloseSkips(t *testing.T) {
	cases := []struct {
		name     string
		pr       PullRequest
		bead     string
		show     string
		terminal bool
		contains string
	}{
		{"open PR", PullRequest{Number: 7, State: "open", Body: "Closes-bead: pain-aaa"}, "pain-aaa", "", false, "open"},
		{"closed without merge", PullRequest{Number: 7, State: "closed", Body: "Closes-bead: pain-aaa"}, "pain-aaa", "", true, "without being merged"},
		{"Refs-bead only", mergedPR("Refs-bead: pain-aaa"), "pain-aaa", "", true, "exactly one Closes-bead"},
		{"two Closes-bead lines", mergedPR("Closes-bead: pain-aaa\nCloses-bead: pain-bbb"), "pain-aaa", "", true, "exactly one Closes-bead"},
		{"same id twice", mergedPR("Closes-bead: pain-aaa\nCloses-bead: pain-aaa"), "pain-aaa", "", true, "exactly one Closes-bead"},
		{"malformed id in PR", mergedPR("Closes-bead: pain-A;b"), "pain-aaa", "", true, "well-formed"},
		{"PR names a different bead", mergedPR("Closes-bead: pain-bbb"), "pain-aaa", "", true, "does not match"},
		{"wrong prefix", mergedPR("Closes-bead: other-aaa"), "other-aaa", "", true, "prefix"},
		{"malformed task bead id", mergedPR("Closes-bead: -rf"), "-rf", "", true, "well-formed"},
		{"claimed by a different actor", mergedPR("Closes-bead: pain-aaa"), "pain-aaa", showJSON("pain-aaa", "in_progress", "someone-else"), true, "different actor"},
		{"unassigned", mergedPR("Closes-bead: pain-aaa"), "pain-aaa", showJSON("pain-aaa", "open", ""), true, "different actor"},
		{"already closed", mergedPR("Closes-bead: pain-aaa"), "pain-aaa", showJSON("pain-aaa", "closed", "kelos:example"), true, "already closed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli := &fakeCLI{}
			if tc.show != "" {
				cli.output = map[string]string{"show": tc.show}
			}
			prs := &fakePRs{prs: map[int]PullRequest{7: tc.pr}}
			src := newCloseSource(t, cli, prs, tc.bead)

			out := src.CloseMerged(context.Background(), []CloseCandidate{candidate(tc.bead)})

			if len(out) != 1 {
				t.Fatalf("outcomes = %+v", out)
			}
			if out[0].Action == CloseActionClosed || out[0].Err != nil {
				t.Fatalf("must not close or fail: %+v", out[0])
			}
			if out[0].Terminal != tc.terminal {
				t.Errorf("Terminal = %v, want %v", out[0].Terminal, tc.terminal)
			}
			if !strings.Contains(out[0].Reason, tc.contains) {
				t.Errorf("Reason = %q, want it to contain %q", out[0].Reason, tc.contains)
			}
			if cli.call("close") != nil || cli.call("dolt") != nil {
				t.Errorf("no write may reach the hub, calls = %v", cli.calls)
			}
		})
	}
}

func TestBeadsCloseIgnoresPRsOutsideConfiguredRepo(t *testing.T) {
	cli := &fakeCLI{}
	prs := &fakePRs{prs: map[int]PullRequest{7: mergedPR("Closes-bead: pain-aaa")}}
	src := newCloseSource(t, cli, prs, "pain-aaa")
	cand := candidate("pain-aaa")
	cand.PRURLs = []string{"https://github.com/someone-else/other-repo/pull/7", "https://example.com/not-a-pr"}

	out := src.CloseMerged(context.Background(), []CloseCandidate{cand})

	if out[0].Action == CloseActionClosed || len(prs.calls) != 0 || cli.call("close") != nil {
		t.Fatalf("a PR outside the configured repo must not be trusted: %+v calls=%v", out[0], prs.calls)
	}
	if !out[0].Terminal {
		t.Error("no PR in the configured repo is a terminal skip")
	}
}

func TestBeadsCloseDisabledByDefault(t *testing.T) {
	cli := &fakeCLI{}
	prs := &fakePRs{prs: map[int]PullRequest{7: mergedPR("Closes-bead: pain-aaa")}}
	src := newCloseSource(t, cli, prs, "pain-aaa")
	src.CloseOnMerge = nil

	out := src.CloseMerged(context.Background(), []CloseCandidate{candidate("pain-aaa")})

	if len(out) != 0 || len(cli.calls) != 0 || len(prs.calls) != 0 {
		t.Fatalf("expected nothing to happen, got %v %v %v", out, cli.calls, prs.calls)
	}
}

func TestBeadsCloseRefusesWithoutClaimActor(t *testing.T) {
	cli := &fakeCLI{}
	prs := &fakePRs{prs: map[int]PullRequest{7: mergedPR("Closes-bead: pain-aaa")}}
	src := newCloseSource(t, cli, prs, "pain-aaa")
	src.Claim = nil

	out := src.CloseMerged(context.Background(), []CloseCandidate{candidate("pain-aaa")})

	if len(out) != 1 || out[0].Err == nil || len(cli.calls) != 0 {
		t.Fatalf("expected a refusal without touching the hub, got %+v %v", out, cli.calls)
	}
}

func TestBeadsClosePushFailureDoesNotBlockOthersAndIsRetried(t *testing.T) {
	cli := &fakeCLI{err: map[string]error{"dolt": errors.New("non-fast-forward")}}
	prs := &fakePRs{prs: map[int]PullRequest{7: mergedPR("Closes-bead: pain-aaa")}}
	src := newCloseSource(t, cli, prs, "pain-aaa")
	cli.output["show"] = `[{"id":"pain-aaa","status":"in_progress","assignee":"kelos:example"}]`

	first := candidate("pain-aaa")
	second := candidate("pain-bbb")
	second.Key = "task-pain-bbb"
	second.PRURLs = []string{"https://github.com/example-org/example-repo/pull/8"}
	prs.prs[8] = PullRequest{Number: 8, State: "closed", Merged: true, MergeSHA: testMergeSHA, Body: "Closes-bead: pain-bbb"}

	out := src.CloseMerged(context.Background(), []CloseCandidate{first, second})

	if len(out) != 2 {
		t.Fatalf("every candidate needs an outcome, got %+v", out)
	}
	if out[0].Err == nil || !strings.Contains(out[0].Err.Error(), "non-fast-forward") || out[0].Terminal {
		t.Errorf("first outcome = %+v, want a retryable push error", out[0])
	}
	if out[1].Key != "task-pain-bbb" {
		t.Errorf("the second candidate was not processed: %+v", out[1])
	}

	// A later cycle must flush the unpushed close before anything else.
	cli.calls = nil
	cli.err = nil
	src.CloseMerged(context.Background(), nil)
	if cli.call("dolt") == nil {
		t.Error("expected the pending push to be retried on the next call")
	}
}

func TestBeadsCloseOneFailedBeadDoesNotBlockOthers(t *testing.T) {
	cli := &fakeCLI{}
	prs := &fakePRs{
		prs: map[int]PullRequest{8: mergedPR("Closes-bead: pain-bbb")},
		err: map[int]error{7: errors.New("github unavailable")},
	}
	src := newCloseSource(t, cli, prs, "pain-bbb")
	b := candidate("pain-bbb")
	b.PRURLs = []string{"https://github.com/example-org/example-repo/pull/8"}

	out := src.CloseMerged(context.Background(), []CloseCandidate{candidate("pain-aaa"), b})

	if out[0].Err == nil || out[0].Terminal {
		t.Errorf("first = %+v, want a retryable error", out[0])
	}
	if out[1].Action != CloseActionClosed {
		t.Errorf("second = %+v, want closed", out[1])
	}
}

func TestBeadsCloseIsBoundedPerCycle(t *testing.T) {
	cli := &fakeCLI{}
	prs := &fakePRs{prs: map[int]PullRequest{7: {Number: 7, State: "open"}}}
	src := newCloseSource(t, cli, prs, "pain-aaa")
	src.CloseOnMerge.MaxPerCycle = 2

	var cands []CloseCandidate
	for _, id := range []string{"pain-a1", "pain-a2", "pain-a3", "pain-a4"} {
		cands = append(cands, candidate(id))
	}
	out := src.CloseMerged(context.Background(), cands)

	if len(out) != 2 || len(prs.calls) != 2 {
		t.Fatalf("expected 2 candidates examined, got %d outcomes and %d PR lookups", len(out), len(prs.calls))
	}
}

func TestParseClosesBead(t *testing.T) {
	cases := []struct {
		body string
		id   string
		n    int
	}{
		{"", "", 0},
		{"Closes-bead: pain-aaa", "pain-aaa", 1},
		{"text\r\nCloses-bead: pain-aaa\r\nmore", "pain-aaa", 1},
		{"  Closes-bead:   pain-aaa  ", "pain-aaa", 1},
		{"Refs-bead: pain-aaa", "", 0},
		{"closes-bead: pain-aaa", "", 0},
		{"Closes-bead: pain-aaa\nCloses-bead: pain-bbb", "", 2},
		{"Closes-bead: pain-aaa extra", "extra-token", 1},
	}
	for _, tc := range cases {
		id, n := parseClosesBead(tc.body)
		if n != tc.n {
			t.Errorf("parseClosesBead(%q) count = %d, want %d", tc.body, n, tc.n)
		}
		if tc.n == 1 && tc.id != "extra-token" && id != tc.id {
			t.Errorf("parseClosesBead(%q) id = %q, want %q", tc.body, id, tc.id)
		}
	}
}

func TestGitHubPullRequestsGet(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		fmt.Fprint(w, `{"number":7,"state":"closed","merged":true,"merge_commit_sha":"`+testMergeSHA+`","body":"Closes-bead: pain-aaa"}`)
	}))
	defer srv.Close()

	g := &GitHubPullRequests{BaseURL: srv.URL, Token: func(context.Context) (string, error) { return "tok", nil }}
	pr, err := g.GetPullRequest(context.Background(), "example-org/example-repo", 7)
	if err != nil {
		t.Fatalf("GetPullRequest() error = %v", err)
	}
	if gotPath != "/repos/example-org/example-repo/pulls/7" || gotAuth != "Bearer tok" {
		t.Errorf("path=%q auth=%q", gotPath, gotAuth)
	}
	if !pr.Merged || pr.State != "closed" || pr.MergeSHA != testMergeSHA || pr.Number != 7 {
		t.Errorf("pr = %+v", pr)
	}
}

func TestGitHubPullRequestsSurfacesHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer srv.Close()
	g := &GitHubPullRequests{BaseURL: srv.URL, Token: func(context.Context) (string, error) { return "tok", nil }}
	if _, err := g.GetPullRequest(context.Background(), "example-org/example-repo", 7); err == nil {
		t.Fatal("expected an error for a 403")
	}
}

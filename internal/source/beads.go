package source

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	// beadsCLI is the beads command the spawner image provides on PATH.
	beadsCLI = "bd"

	// beadsPasswordEnv is the environment variable the beads CLI reads the
	// Dolt remote password from. The spawner Deployment projects it from the
	// Secret named by when.beads.secretRef.
	beadsPasswordEnv = "BEADS_DOLT_PASSWORD"

	// beadsServerUserEnv is the variable the beads CLI reads the SQL user from
	// in server mode. It is not BEADS_DOLT_USER, which the CLI ignores.
	beadsServerUserEnv = "BEADS_DOLT_SERVER_USER"

	// defaultBeadsServerPort is the Dolt SQL server (MySQL protocol) port.
	defaultBeadsServerPort = 3306
)

// beadIDPattern is the shape of a bead ID: dash-separated lowercase
// alphanumeric segments, optionally followed by numeric child suffixes
// (".1.2"). It is checked before an ID reaches the CLI because `bd update` with
// no usable ID acts on "the last touched issue".
var beadIDPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)+(\.[0-9]+)*$`)

// BeadsClaim configures claiming a bead as the spawner creates its Task.
type BeadsClaim struct {
	// Actor is recorded as the bead's assignee and in the audit trail.
	Actor string
}

// BeadsSource discovers ready work from a beads tracker by driving the beads
// CLI against a local clone of the Dolt remote.
//
// Readiness is whatever `bd ready` reports: open issues with no active
// blockers, excluding in-progress, blocked, deferred, hooked, and ephemeral
// ones. That set is deliberately not re-derived here — the CLI owns those
// semantics, and reimplementing them would let the two drift apart silently.
type BeadsSource struct {
	// Remote is the Dolt remote URL of the beads hub.
	Remote string

	// Database is the Dolt database name served by the remote.
	Database string

	// ServerHost, when set, switches the source to server mode: the CLI queries
	// the hub's Dolt SQL server directly (host, port and user come from the
	// BEADS_DOLT_SERVER_* environment the controller projects) instead of
	// working on a local clone. Remote is then unused, nothing is cloned or
	// pulled, and claiming and closing are refused because they write.
	ServerHost string

	// ServerPort is the SQL server port in server mode. Zero means 3306. The
	// CLI reads the port from the environment; it is kept here for symmetry
	// with the spec and for diagnostics.
	ServerPort int32

	// Prefix scopes discovery to one project's bead IDs within a shared hub.
	// It is applied here rather than by the CLI: `bd ready` has no prefix
	// filter, so a clone initialized with one still reports every project's
	// ready beads.
	Prefix string

	// Labels restricts discovery to issues carrying ALL of these labels.
	Labels []string

	// ExcludeLabels skips issues carrying ANY of these labels.
	ExcludeLabels []string

	// Limit caps how many ready issues one cycle returns. Zero leaves the
	// CLI's own default in place.
	Limit int32

	// Claim, when set, makes the source claim each bead (and push the claim to
	// the hub) before the spawner creates its Task. Nil disables claiming.
	Claim *BeadsClaim

	// CloseOnMerge, when set, enables CloseMerged. Nil disables it.
	CloseOnMerge *BeadsCloseOnMerge

	// CreateChildren, when set, enables CreateChildBeads. Nil disables it.
	CreateChildren *BeadsCreateChildren

	// PullRequests looks up pull requests for CloseMerged.
	PullRequests PullRequestGetter

	// WorkDir holds the clone. It must be writable: the CLI keeps the Dolt
	// database under WorkDir/.beads and auto-starts a local server there.
	WorkDir string

	// Run executes the beads CLI. Tests replace it; when nil the real CLI runs.
	Run func(ctx context.Context, dir string, args ...string) ([]byte, error)

	// pushPending records a close that was committed locally but not pushed.
	pushPending bool
}

// beadsIssue is the subset of `bd ready --json` output the spawner consumes.
type beadsIssue struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Notes       string   `json:"notes"`
	IssueType   string   `json:"issue_type"`
	Labels      []string `json:"labels"`
}

// serverMode reports whether the source reads over the SQL server.
func (s *BeadsSource) serverMode() bool { return s.ServerHost != "" }

func (s *BeadsSource) run(ctx context.Context, args ...string) ([]byte, error) {
	var (
		out []byte
		err error
	)
	if s.Run != nil {
		out, err = s.Run(ctx, s.WorkDir, args...)
	} else {
		out, err = runBeadsCLI(ctx, s.WorkDir, args...)
	}
	if err != nil {
		// Every error leaving the CLI seam is scrubbed, including those from
		// a replaced runner, so a credential can never reach a log line.
		return out, redactedError{err}
	}
	return out, err
}

// redactedError reports its wrapped error's text with credentials removed,
// while still unwrapping to the original for errors.Is/As.
type redactedError struct{ err error }

func (e redactedError) Error() string { return redactBeadsSecrets(e.err.Error()) }
func (e redactedError) Unwrap() error { return e.err }

// redactBeadsSecrets replaces every occurrence of the Dolt password and user
// values from the environment with a placeholder, wherever they appear (a
// SQL client may embed them in a DSN-like string). The values are never
// logged themselves. The password goes first so a user that is a substring of
// it cannot leave a fragment behind.
func redactBeadsSecrets(text string) string {
	for _, name := range []string{beadsPasswordEnv, beadsServerUserEnv, "BEADS_DOLT_USER"} {
		if v := os.Getenv(name); v != "" {
			text = strings.ReplaceAll(text, v, "<redacted>")
		}
	}
	return text
}

// runBeadsCLI invokes the beads CLI in dir, surfacing stderr in the error so a
// CLI failure is diagnosable from the spawner log.
func runBeadsCLI(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, beadsCLI, args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(redactBeadsSecrets(stderr.String())); msg != "" {
			return nil, fmt.Errorf("%s %s: %w: %s", beadsCLI, strings.Join(args, " "), err, msg)
		}
		return nil, fmt.Errorf("%s %s: %w", beadsCLI, strings.Join(args, " "), err)
	}
	return out, nil
}

// Discover refreshes the local clone and returns the ready beads as WorkItems.
func (s *BeadsSource) Discover(ctx context.Context) ([]WorkItem, error) {
	// Fail loudly rather than let the CLI attempt an unauthenticated clone: a
	// missing password is a configuration error, not a transient one.
	if os.Getenv(beadsPasswordEnv) == "" {
		return nil, fmt.Errorf("%s is not set: the Secret named by when.beads.secretRef must provide it", beadsPasswordEnv)
	}
	// Server mode has no default user worth having (the CLI would fall back to
	// root), so a missing one is a configuration error too.
	if s.serverMode() && os.Getenv(beadsServerUserEnv) == "" {
		return nil, fmt.Errorf("%s is not set: in server mode the Secret named by when.beads.secretRef must provide BEADS_DOLT_USER", beadsServerUserEnv)
	}
	if s.WorkDir == "" {
		return nil, fmt.Errorf("beads source requires a writable workDir")
	}
	// An empty prefix would widen discovery to every project sharing the hub
	// rather than narrow it to one, so it is a configuration error here even
	// though the CLI would accept it.
	if s.Prefix == "" {
		return nil, fmt.Errorf("beads source requires a prefix to scope discovery")
	}

	if err := s.sync(ctx); err != nil {
		return nil, err
	}

	// --readonly blocks writes and --sandbox disables Dolt auto-push, so
	// discovery cannot mutate the shared hub.
	args := []string{"ready", "--json", "--readonly", "--sandbox"}
	for _, label := range s.Labels {
		args = append(args, "--label", label)
	}
	for _, label := range s.ExcludeLabels {
		args = append(args, "--exclude-label", label)
	}
	if s.Limit > 0 {
		args = append(args, "--limit", strconv.Itoa(int(s.Limit)))
	}

	out, err := s.run(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("listing ready beads: %w", err)
	}

	var issues []beadsIssue
	if err := json.Unmarshal(out, &issues); err != nil {
		return nil, fmt.Errorf("decoding beads ready output: %w", err)
	}

	// The CLI already orders by priority. The order it returns is preserved
	// here; sorting by label priority would override the tracker's ranking.
	//
	// TriggerTime is deliberately left unset. The only candidate signal is the
	// bead's updated_at, and using it would retrigger a finished Task every
	// time an agent wrote back to the bead it had just completed.
	//
	// One Dolt database commonly serves several projects, and `bd ready` cannot
	// filter by ID prefix, so the prefix scoping is applied to its output. The
	// label filters are not a substitute: they are optional, and a spawner that
	// omitted them would otherwise discover every project's ready beads.
	//
	// Bead IDs are "<prefix>-<suffix>", and the separator is part of the match so
	// prefix "pain" does not also accept a "painful-" project.
	wantPrefix := s.Prefix + "-"
	items := make([]WorkItem, 0, len(issues))
	for _, issue := range issues {
		if !strings.HasPrefix(issue.ID, wantPrefix) {
			continue
		}
		items = append(items, WorkItem{
			ID:    issue.ID,
			Title: issue.Title,
			Body:  issue.Description,
			// Notes carry triage output such as remediation-plan pointers,
			// the closest beads analogue to issue comments.
			Comments: issue.Notes,
			Labels:   issue.Labels,
			Kind:     issue.IssueType,
		})
	}

	return items, nil
}

// ClaimItem atomically claims the bead for the configured actor and pushes the
// claim to the hub, so it leaves `bd ready` and is not rediscovered once its
// Task is garbage-collected. It does nothing when claiming is not configured.
//
// `--claim` is idempotent when this actor already holds the bead and fails when
// another actor does, in which case no Task should be created. The push is part
// of the claim: a claim that never reaches the hub would not stop other readers
// of the hub from picking the bead up.
func (s *BeadsSource) ClaimItem(ctx context.Context, item WorkItem) error {
	if s.Claim == nil {
		return nil
	}
	if s.Claim.Actor == "" {
		return fmt.Errorf("beads claim requires an actor")
	}
	if os.Getenv(beadsPasswordEnv) == "" {
		return fmt.Errorf("%s is not set: the Secret named by when.beads.secretRef must provide it", beadsPasswordEnv)
	}
	if err := s.validateBeadID(item.ID); err != nil {
		return fmt.Errorf("refusing to claim: %w", err)
	}

	if _, err := s.run(ctx, "update", item.ID, "--claim", "--actor", s.Claim.Actor); err != nil {
		return fmt.Errorf("claiming bead %s: %w", item.ID, err)
	}
	if s.serverMode() {
		// The CLI wrote straight to the hub's SQL server and committed there,
		// so there is no local clone to push. The Secret's user needs write
		// access (INSERT/UPDATE) on the database for this to succeed.
		return nil
	}
	if _, err := s.run(ctx, "dolt", "push"); err != nil {
		return fmt.Errorf("pushing claim of bead %s: %w", item.ID, err)
	}
	return nil
}

// sync clones the remote on first use and pulls on every later cycle.
func (s *BeadsSource) sync(ctx context.Context) error {
	if s.serverMode() {
		// Nothing is cloned in server mode, so there is nothing to pull. The
		// only local state is metadata.json; rewriting it is cheap and keeps
		// a wiped workDir self-healing.
		return s.setUpServer()
	}
	_, err := os.Stat(filepath.Join(s.WorkDir, ".beads"))
	switch {
	case err == nil:
		if _, err := s.run(ctx, "dolt", "pull"); err != nil {
			return fmt.Errorf("pulling beads remote: %w", err)
		}
		return nil
	case !os.IsNotExist(err):
		return fmt.Errorf("inspecting beads workDir %s: %w", s.WorkDir, err)
	}

	if err := os.MkdirAll(s.WorkDir, 0o750); err != nil {
		return fmt.Errorf("creating beads workDir %s: %w", s.WorkDir, err)
	}

	// First-time setup is treated as one unit. A failed clone still leaves a
	// partial .beads behind, which the next cycle would mistake for a finished
	// clone and try to pull from — failing with "no remote" forever, so an
	// unreachable hub at startup would wedge the source permanently instead of
	// retrying. Discarding the partial state keeps the retry honest.
	if err := s.setUp(ctx); err != nil {
		if rmErr := os.RemoveAll(filepath.Join(s.WorkDir, ".beads")); rmErr != nil {
			return fmt.Errorf("%w (discarding the partial clone also failed: %v)", err, rmErr)
		}
		return err
	}

	return nil
}

// setUp clones the remote and turns off the CLI's usage metrics. Its caller
// discards the working directory if any step fails.
func (s *BeadsSource) setUp(ctx context.Context) error {
	if _, err := s.run(ctx, "init", "--non-interactive",
		"--database", s.Database, "--prefix", s.Prefix, "--remote", s.Remote); err != nil {
		return fmt.Errorf("initializing beads clone from %s: %w", s.Remote, err)
	}

	// Opt out of the CLI's anonymous usage metrics. A spawner polls
	// unattended, so leaving them on would emit telemetry on every cycle.
	if _, err := s.run(ctx, "metrics", "off"); err != nil {
		return fmt.Errorf("disabling beads metrics: %w", err)
	}

	return nil
}

// beadsServerMetadata is the project marker the CLI looks for. In server mode
// it is the only local file needed: host, port and user come from the
// environment, and no credential is ever written to disk.
type beadsServerMetadata struct {
	Database     string `json:"database"`
	Backend      string `json:"backend"`
	DoltMode     string `json:"dolt_mode"`
	DoltDatabase string `json:"dolt_database"`
}

// setUpServer writes WorkDir/.beads/metadata.json for server mode. It runs no
// CLI command: `bd init` would run migrations and commit to the shared hub,
// which a read-only user cannot (and must not) do.
func (s *BeadsSource) setUpServer() error {
	if s.Database == "" {
		return fmt.Errorf("beads server mode requires a database")
	}
	data, err := json.Marshal(beadsServerMetadata{
		Database:     "beads.db",
		Backend:      "dolt",
		DoltMode:     "server",
		DoltDatabase: s.Database,
	})
	if err != nil {
		return fmt.Errorf("encoding beads metadata: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Join(s.WorkDir, ".beads")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("creating beads directory %s: %w", dir, err)
	}
	path := filepath.Join(dir, "metadata.json")
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		return nil
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

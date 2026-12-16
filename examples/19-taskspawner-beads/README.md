# Spawn Tasks from ready beads

Discovers ready work from a [beads](https://github.com/steveyegge/beads) tracker
and spawns one agent Task per bead.

Readiness is decided by the beads CLI, not by Kelos: open beads with no active
blockers, excluding ones that are in progress, blocked, deferred, hooked, or
ephemeral. Because beads models a dependency graph, a bead only becomes visible
to this spawner once whatever it was waiting on is closed — which is stricter
than a label filter can express.

## Files

| File | Purpose |
|------|---------|
| `taskspawner.yaml` | The TaskSpawner with a `when.beads` source |
| `beads-credentials-secret.yaml` | Dolt remote password (and optional user) |
| `credentials-secret.yaml` | Anthropic API key for the agent |
| `workspace.yaml` | Repository the agent works in |
| `github-token-secret.yaml` | Token for pushing branches and opening PRs |

## Prerequisites

None beyond a Kelos install. A beads source needs the beads CLI and `git`, which
the default distroless spawner image cannot run, so the controller automatically
runs beads-sourced spawners on the `kelos-spawner-beads` image. Every other
spawner stays on the smaller default image. Override with
`--spawner-beads-image` (Helm: `spawner.beadsImage`).

## Apply

```bash
kubectl apply -f examples/19-taskspawner-beads/
```

Then check what it found:

```bash
kelos get taskspawners
kelos describe taskspawner beads-ready-work
kubectl get tasks -l kelos.dev/taskspawner=beads-ready-work
```

## Things to get right

**Scope discovery before you enable it.** A shared hub can hold hundreds of
ready beads, and every one becomes a real agent session with real cost. Start
with `labels` / `excludeLabels` narrow, `limit` low, and `maxConcurrency` small,
then widen.

**Claiming writes to the hub.** With `claim.actor` set (as in this example), the
spawner claims each bead just before creating its Task: assignee becomes the
actor, status becomes `in_progress`, and the claim is pushed. That keeps a bead
from being rediscovered after its Task is garbage-collected, so the Dolt
credentials must allow writes. Without `claim`, discovery is read-only: a bead
stays ready after its Task finishes, only Task-name deduplication stops a
respawn, and you should drop `ttlSecondsAfterFinished`.

**Closing on merge is opt-in.** With `closeOnMerge` set (as in this example), a
bead is closed when its Task's pull request is merged, the description has
exactly one `Closes-bead: <id>` line naming that bead, and the bead is still
claimed by `claim.actor`. `Refs-bead:` never closes. Pull requests in any
repository other than `closeOnMerge.repo` are ignored. The token in
`closeOnMerge.secretRef` (a `GITHUB_TOKEN` key, reusing `github-token-secret.yaml`
here) only needs to read pull requests. Each decision is logged and the final
ones are recorded on the Task in the `kelos.dev/bead-close` annotation.

**Nothing releases a failed claim for you.** If a claimed bead's Task fails or
is deleted, the bead stays `in_progress` under the actor name. List such beads
with `bd list --status in_progress --assignee <actor>` and release them by hand
or with your own periodic job. Without `closeOnMerge`, nothing closes a bead
when its PR merges either.

**A completed Task is not retriggered.** Editing a bead after its Task finished
does not spawn a new one. Delete the Task to rerun it.

**Deduplication rides on the bead ID.** The default Task name is
`<spawner>-<bead ID>`, so the same bead maps to the same Task across cycles.
If you override `nameTemplate`, keep `{{.ID}}` in it or you will spawn
duplicates.

## Template variables

| Variable | Value |
|----------|-------|
| `{{.ID}}` | Bead ID (e.g. `pain-16c090ee`) |
| `{{.Title}}` | Bead title |
| `{{.Body}}` | Bead description |
| `{{.Comments}}` | Bead notes |
| `{{.Labels}}` | Bead labels |
| `{{.Kind}}` | Bead issue type (e.g. `task`, `bug`) |

`{{.Number}}` is `0` and `{{.URL}}` is empty — beads have neither.

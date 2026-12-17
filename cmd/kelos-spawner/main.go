package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	kelos "github.com/kelos-dev/kelos/api/v1alpha2"
	"github.com/kelos-dev/kelos/internal/contextfetch"
	"github.com/kelos-dev/kelos/internal/githubapp"
	"github.com/kelos-dev/kelos/internal/logging"
	"github.com/kelos-dev/kelos/internal/reporting"
	"github.com/kelos-dev/kelos/internal/source"
	"github.com/kelos-dev/kelos/internal/taskbuilder"
)

// defaultBeadsWorkDir is where a beads-sourced spawner keeps its clone when
// BEADS_WORKDIR is unset. In-cluster the controller always sets that variable
// to the path it mounted, so this default only applies when the spawner is run
// by hand.
const defaultBeadsWorkDir = "/beads"

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(kelos.AddToScheme(scheme))
}

func main() {
	var name string
	var namespace string
	var githubOwner string
	var githubRepo string
	var ghProxyURL string
	var githubAPIBaseURL string
	var githubToken string
	var githubAppID string
	var githubAppInstallationID string
	var githubAppPrivateKey string
	var jiraBaseURL string
	var jiraProject string
	var jiraJQL string
	var oneShot bool

	flag.StringVar(&name, "taskspawner-name", "", "Name of the TaskSpawner to manage")
	flag.StringVar(&namespace, "taskspawner-namespace", "", "Namespace of the TaskSpawner")
	flag.StringVar(&githubOwner, "github-owner", "", "GitHub repository owner")
	flag.StringVar(&githubRepo, "github-repo", "", "GitHub repository name")
	flag.StringVar(&ghProxyURL, "gh-proxy-url", "", "Workspace ghproxy base URL for GitHub read requests")
	flag.StringVar(&githubAPIBaseURL, "github-api-base-url", "", "GitHub API base URL for enterprise servers (e.g. https://github.example.com/api/v3)")
	flag.StringVar(&githubToken, "github-token", "", "GitHub personal access token (env: GITHUB_TOKEN)")
	flag.StringVar(&githubAppID, "github-app-id", "", "GitHub App ID for installation token generation (env: GITHUB_APP_ID)")
	flag.StringVar(&githubAppInstallationID, "github-app-installation-id", "", "GitHub App installation ID (env: GITHUB_APP_INSTALLATION_ID)")
	flag.StringVar(&githubAppPrivateKey, "github-app-private-key", "", "GitHub App private key in PEM format (env: GITHUB_APP_PRIVATE_KEY)")
	flag.StringVar(&jiraBaseURL, "jira-base-url", "", "Jira instance base URL (e.g. https://mycompany.atlassian.net)")
	flag.StringVar(&jiraProject, "jira-project", "", "Jira project key")
	flag.StringVar(&jiraJQL, "jira-jql", "", "Optional JQL filter for Jira issues")
	flag.BoolVar(&oneShot, "one-shot", false, "Run a single discovery cycle and exit (used by CronJob)")

	opts, applyVerbosity := logging.SetupZapOptions(flag.CommandLine)
	flag.Parse()

	if err := applyVerbosity(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	logger := zap.New(zap.UseFlagOptions(opts))
	ctrl.SetLogger(logger)
	log := ctrl.Log.WithName("spawner")

	// Fall back to environment variables for credentials not passed via flags.
	if githubToken == "" {
		githubToken = os.Getenv("GITHUB_TOKEN")
	}
	if githubAppID == "" {
		githubAppID = os.Getenv("GITHUB_APP_ID")
	}
	if githubAppInstallationID == "" {
		githubAppInstallationID = os.Getenv("GITHUB_APP_INSTALLATION_ID")
	}
	if githubAppPrivateKey == "" {
		githubAppPrivateKey = os.Getenv("GITHUB_APP_PRIVATE_KEY")
	}

	if name == "" || namespace == "" {
		log.Error(fmt.Errorf("--taskspawner-name and --taskspawner-namespace are required"), "invalid flags")
		os.Exit(1)
	}

	cfg, err := ctrl.GetConfig()
	if err != nil {
		log.Error(err, "unable to get kubeconfig")
		os.Exit(1)
	}

	cl, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		log.Error(err, "unable to create client")
		os.Exit(1)
	}

	ctx := ctrl.SetupSignalHandler()
	key := types.NamespacedName{Name: name, Namespace: namespace}

	log.Info("Starting spawner", "taskspawner", key, "oneShot", oneShot)

	httpClient := &http.Client{Transport: source.NewMetricsTransport(http.DefaultTransport)}

	tokenResolver := newGitHubTokenResolver(githubToken, githubAppID, githubAppInstallationID, githubAppPrivateKey, githubAPIBaseURL)
	reportingGitHubAppID := ""
	if githubToken == "" && githubAppID != "" && githubAppInstallationID != "" && githubAppPrivateKey != "" {
		reportingGitHubAppID = githubAppID
	}

	cfgArgs := spawnerRuntimeConfig{
		GitHubOwner:      githubOwner,
		GitHubRepo:       githubRepo,
		GitHubAPIBaseURL: githubAPIBaseURL,
		GitHubAppID:      reportingGitHubAppID,
		GHProxyURL:       ghProxyURL,
		TokenResolver:    tokenResolver,
		JiraBaseURL:      jiraBaseURL,
		JiraProject:      jiraProject,
		JiraJQL:          jiraJQL,
		HTTPClient:       httpClient,
	}

	if oneShot {
		if _, err := runOnce(ctx, cl, key, cfgArgs); err != nil {
			log.Error(err, "Cycle failed")
			os.Exit(1)
		}
		return
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		HealthProbeBindAddress: "0",
		Metrics:                metricsserver.Options{BindAddress: ":8080"},
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{
				namespace: {},
			},
		},
	})
	if err != nil {
		log.Error(err, "Unable to create manager")
		os.Exit(1)
	}

	if err := (&spawnerReconciler{
		Client: cl,
		Key:    key,
		Config: cfgArgs,
	}).SetupWithManager(mgr); err != nil {
		log.Error(err, "Unable to create controller")
		os.Exit(1)
	}

	if err := mgr.Start(ctx); err != nil {
		log.Error(err, "Manager exited with error")
		os.Exit(1)
	}
}

// runReportingCycle lists all Tasks owned by the given TaskSpawner and runs
// reporting for each one that has GitHub reporting enabled. Running this
// in the same goroutine as the discovery loop avoids races between Task
// creation/deletion and annotation patching.
func runReportingCycle(ctx context.Context, cl client.Client, key types.NamespacedName, reporter *reporting.TaskReporter) error {
	var taskList kelos.TaskList
	if err := cl.List(ctx, &taskList,
		client.InNamespace(key.Namespace),
		client.MatchingLabels{"kelos.dev/taskspawner": key.Name},
	); err != nil {
		return fmt.Errorf("listing tasks for reporting: %w", err)
	}

	for i := range taskList.Items {
		if err := reporter.ReportTaskStatus(ctx, &taskList.Items[i]); err != nil {
			ctrl.Log.WithName("spawner").Error(err, "Reporting task status", "task", taskList.Items[i].Name)
			// Continue with remaining tasks rather than aborting the cycle
		}
	}
	return nil
}

func taskNameForWorkItem(taskSpawnerName, workItemID string) string {
	return strings.ToLower(taskSpawnerName + "-" + workItemID)
}

func runCycle(ctx context.Context, cl client.Client, key types.NamespacedName, githubOwner, githubRepo, githubAPIBaseURL string, tokenResolver func(context.Context) (string, error), jiraBaseURL, jiraProject, jiraJQL string, httpClient *http.Client) error {
	return runCycleWithProxy(ctx, cl, key, githubOwner, githubRepo, "", githubAPIBaseURL, tokenResolver, jiraBaseURL, jiraProject, jiraJQL, httpClient)
}

func runCycleWithProxy(ctx context.Context, cl client.Client, key types.NamespacedName, githubOwner, githubRepo, ghProxyURL, githubAPIBaseURL string, tokenResolver func(context.Context) (string, error), jiraBaseURL, jiraProject, jiraJQL string, httpClient *http.Client) error {
	start := time.Now()
	err := runCycleCore(ctx, cl, key, githubOwner, githubRepo, ghProxyURL, githubAPIBaseURL, tokenResolver, jiraBaseURL, jiraProject, jiraJQL, httpClient)
	discoveryDurationSeconds.Observe(time.Since(start).Seconds())
	if err != nil {
		discoveryErrorsTotal.Inc()
	}
	return err
}

func runCycleCore(ctx context.Context, cl client.Client, key types.NamespacedName, githubOwner, githubRepo, ghProxyURL, githubAPIBaseURL string, tokenResolver func(context.Context) (string, error), jiraBaseURL, jiraProject, jiraJQL string, httpClient *http.Client) error {
	var ts kelos.TaskSpawner
	if err := cl.Get(ctx, key, &ts); err != nil {
		return fmt.Errorf("fetching TaskSpawner: %w", err)
	}

	src, err := buildSourceWithProxy(ctx, &ts, githubOwner, githubRepo, ghProxyURL, githubAPIBaseURL, tokenResolver, jiraBaseURL, jiraProject, jiraJQL, httpClient)
	if err != nil {
		return fmt.Errorf("building source: %w", err)
	}

	return runCycleWithSourceCore(ctx, cl, key, src)
}

func runCycleWithSource(ctx context.Context, cl client.Client, key types.NamespacedName, src source.Source) error {
	start := time.Now()
	err := runCycleWithSourceCore(ctx, cl, key, src)
	discoveryDurationSeconds.Observe(time.Since(start).Seconds())
	if err != nil {
		discoveryErrorsTotal.Inc()
	}
	return err
}

func runCycleWithSourceCore(ctx context.Context, cl client.Client, key types.NamespacedName, src source.Source) error {
	log := ctrl.Log.WithName("spawner")

	var ts kelos.TaskSpawner
	if err := cl.Get(ctx, key, &ts); err != nil {
		return fmt.Errorf("fetching TaskSpawner: %w", err)
	}

	// Check if suspended
	if ts.Spec.Suspend != nil && *ts.Spec.Suspend {
		log.Info("TaskSpawner is suspended, skipping cycle")
		if ts.Status.Phase != kelos.TaskSpawnerPhaseSuspended {
			// Re-fetch to get the latest resource version before status update
			if err := cl.Get(ctx, key, &ts); err != nil {
				return fmt.Errorf("re-fetching TaskSpawner for suspend status: %w", err)
			}
			// Re-validate after re-fetch: user may have un-suspended between checks
			if ts.Spec.Suspend == nil || !*ts.Spec.Suspend {
				return nil
			}
			if ts.Status.Phase == kelos.TaskSpawnerPhaseSuspended {
				return nil
			}
			ts.Status.Phase = kelos.TaskSpawnerPhaseSuspended
			ts.Status.Message = "Suspended by user"
			meta.SetStatusCondition(&ts.Status.Conditions, metav1.Condition{
				Type:               "Suspended",
				Status:             metav1.ConditionTrue,
				Reason:             "UserSuspended",
				Message:            "TaskSpawner is suspended by user",
				ObservedGeneration: ts.Generation,
			})
			if err := cl.Status().Update(ctx, &ts); err != nil {
				return fmt.Errorf("updating status for suspend: %w", err)
			}
		}
		return nil
	}

	items, err := src.Discover(ctx)
	if err != nil {
		return fmt.Errorf("discovering items: %w", err)
	}

	itemsDiscoveredTotal.Add(float64(len(items)))
	log.Info("discovered items", "count", len(items))

	// Build set of already-created Tasks by listing them from the API.
	// This is resilient to spawner restarts (status may lag behind actual Tasks).
	var existingTaskList kelos.TaskList
	if err := cl.List(ctx, &existingTaskList,
		client.InNamespace(ts.Namespace),
		client.MatchingLabels{"kelos.dev/taskspawner": ts.Name},
	); err != nil {
		return fmt.Errorf("listing existing Tasks: %w", err)
	}

	existingTaskMap := make(map[string]*kelos.Task)
	activeTasks := 0
	for i := range existingTaskList.Items {
		t := &existingTaskList.Items[i]
		// The label selector can match Tasks left by a since-recreated
		// TaskSpawner of the same name (stale controller owner UID). Only Tasks
		// this spawner actually owns count for deduplication and concurrency; a
		// same-name Task owned by someone else must fall through to the create
		// path and surface as a collision rather than silently suppress work.
		if !taskbuilder.TaskBelongsToSpawner(t, ts.Name, ts.UID) {
			continue
		}
		existingTaskMap[t.Name] = t
		if t.Status.Phase != kelos.TaskPhaseSucceeded && t.Status.Phase != kelos.TaskPhaseFailed {
			activeTasks++
		}
	}

	var newItems []source.WorkItem
	for _, item := range items {
		// Resolve the Task name the same way BuildTask will, so a configured
		// nameTemplate is honored when matching against existing Tasks for
		// deduplication. The name template renders from the work item's base
		// variables (context sources are not available at this stage).
		taskName, err := taskbuilder.ResolveTaskName(taskNameForWorkItem(ts.Name, item.ID), &ts.Spec.TaskTemplate, source.WorkItemToTemplateVars(item))
		if err != nil {
			// A name resolution failure is a configuration problem (bad template,
			// missing key, empty result) affecting every item. Fail the cycle and
			// record it on the TaskSpawner status instead of silently dropping all
			// matching items while reporting a successful discovery.
			return recordCycleFailure(ctx, cl, key, fmt.Errorf("resolving task name for item %s: %w", item.ID, err))
		}
		existing, found := existingTaskMap[taskName]
		if !found {
			newItems = append(newItems, item)
			continue
		}

		// Retrigger: when the source provides a trigger time and the existing
		// task is completed, check whether a new trigger arrived after the task
		// finished. If so, delete the completed task so a new one can be created.
		// Note: if creation is later blocked by maxConcurrency or maxTotalTasks,
		// the item will be picked up as new on the next cycle since the old task
		// no longer exists.
		if !item.TriggerTime.IsZero() &&
			(existing.Status.Phase == kelos.TaskPhaseSucceeded || existing.Status.Phase == kelos.TaskPhaseFailed) &&
			existing.Status.CompletionTime != nil &&
			item.TriggerTime.After(existing.Status.CompletionTime.Time) {

			if err := cl.Delete(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
				log.Error(err, "Deleting completed task for retrigger", "task", taskName)
				continue
			}
			log.Info("Deleted completed task for retrigger", "task", taskName)
			newItems = append(newItems, item)
		}
	}

	// Sort new items by priority labels when configured
	if priorityLabels := priorityLabelsForTaskSpawner(&ts); len(priorityLabels) > 0 {
		source.SortByLabelPriority(newItems, priorityLabels)
	}

	maxConcurrency := int32(0)
	if ts.Spec.MaxConcurrency != nil {
		maxConcurrency = *ts.Spec.MaxConcurrency
	}

	maxTotalTasks := 0
	if ts.Spec.MaxTotalTasks != nil {
		maxTotalTasks = int(*ts.Spec.MaxTotalTasks)
	}

	var contextFetcher *contextfetch.Fetcher
	if len(ts.Spec.TaskTemplate.ContextSources) > 0 {
		contextFetcher = &contextfetch.Fetcher{
			Client:     cl,
			HTTPClient: http.DefaultClient,
			Namespace:  ts.Namespace,
			Logger:     log,
		}
	}

	newTasksCreated := 0
	var createErrs []error
	for _, item := range newItems {
		// Enforce max concurrency limit
		if maxConcurrency > 0 && int32(activeTasks) >= maxConcurrency {
			log.Info("Max concurrency reached, skipping remaining items", "activeTasks", activeTasks, "maxConcurrency", maxConcurrency)
			break
		}

		// Enforce max total tasks limit
		if maxTotalTasks > 0 && ts.Status.TotalTasksCreated+newTasksCreated >= maxTotalTasks {
			log.Info("Max total tasks reached, skipping remaining items", "totalCreated", ts.Status.TotalTasksCreated+newTasksCreated, "maxTotalTasks", maxTotalTasks)
			break
		}

		// Default name used when no nameTemplate is configured; BuildTask
		// resolves the final name (honoring nameTemplate) and sets task.Name.
		defaultName := taskNameForWorkItem(ts.Name, item.ID)

		templateVars := source.WorkItemToTemplateVars(item)

		// Enrich with external context sources
		if contextFetcher != nil {
			contextData, err := contextFetcher.FetchAll(ctx, ts.Spec.TaskTemplate.ContextSources, templateVars)
			if err != nil {
				log.Error(err, "Fetching context sources", "item", item.ID)
				createErrs = append(createErrs, fmt.Errorf("item %s: fetching context sources: %w", item.ID, err))
				continue
			}
			templateVars["Context"] = contextData
		}

		tb, err := taskbuilder.NewTaskBuilder(cl)
		if err != nil {
			log.Error(err, "creating task builder", "item", item.ID)
			createErrs = append(createErrs, fmt.Errorf("item %s: creating task builder: %w", item.ID, err))
			continue
		}

		task, err := tb.BuildTask(
			defaultName,
			ts.Namespace,
			&ts.Spec.TaskTemplate,
			templateVars,
			&taskbuilder.SpawnerRef{
				Name:       ts.Name,
				UID:        string(ts.UID),
				APIVersion: kelos.GroupVersion.String(),
				Kind:       "TaskSpawner",
			},
		)
		if err != nil {
			log.Error(err, "building task", "item", item.ID)
			createErrs = append(createErrs, fmt.Errorf("item %s: building task: %w", item.ID, err))
			continue
		}
		if err := tb.AssignSpawnerCredential(&ts, task); err != nil {
			log.Error(err, "Assigning TaskSpawner credential", "item", item.ID)
			createErrs = append(createErrs, fmt.Errorf("item %s: assigning TaskSpawner credential: %w", item.ID, err))
			continue
		}

		// Apply source-specific annotations (GitHub reporting metadata)
		srcAnnotations := sourceAnnotations(&ts, item)
		if len(srcAnnotations) > 0 {
			if task.Annotations == nil {
				task.Annotations = make(map[string]string)
			}
			for k, v := range srcAnnotations {
				task.Annotations[k] = v
			}
		}

		// Propagate upstream repo for fork workflows. Explicit template
		// value takes precedence; otherwise derive from the source repo
		// override (githubIssues.repo or githubPullRequests.repo).
		if task.Spec.UpstreamRepo == "" {
			if upstreamRepo := deriveUpstreamRepo(&ts); upstreamRepo != "" {
				task.Spec.UpstreamRepo = upstreamRepo
			}
		}

		// Reserve the item upstream only now, with the Task fully built, so a
		// failure above cannot strand a claimed item that never got a Task. An
		// item that already has a Task never reaches this point.
		if claimer, ok := src.(source.Claimer); ok {
			if err := claimer.ClaimItem(ctx, item); err != nil {
				log.Error(err, "Claiming item", "item", item.ID)
				createErrs = append(createErrs, fmt.Errorf("item %s: claiming: %w", item.ID, err))
				continue
			}
		}

		if err := cl.Create(ctx, task); err != nil {
			if apierrors.IsAlreadyExists(err) {
				// The dedup map only holds this spawner's Tasks, so a collision
				// here is with a Task not in it. Confirm ownership before treating
				// it as a benign duplicate; a clash with an unrelated Task (e.g.
				// another spawner rendering the same nameTemplate) is a config
				// error that must surface rather than silently drop this item.
				existing := &kelos.Task{}
				if getErr := cl.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: task.Name}, existing); getErr != nil {
					log.Error(getErr, "Reading existing Task after create conflict", "task", task.Name)
					createErrs = append(createErrs, fmt.Errorf("item %s: reading existing Task %s: %w", item.ID, task.Name, getErr))
				} else if taskbuilder.TaskBelongsToSpawner(existing, ts.Name, ts.UID) {
					log.Info("Task already exists, skipping", "task", task.Name)
				} else {
					err := fmt.Errorf("task %s name collides with an existing Task not owned by spawner %s", task.Name, ts.Name)
					log.Error(err, "creating Task", "task", task.Name)
					createErrs = append(createErrs, fmt.Errorf("item %s: %w", item.ID, err))
				}
			} else {
				log.Error(err, "creating Task", "task", task.Name)
				createErrs = append(createErrs, fmt.Errorf("item %s: creating Task %s: %w", item.ID, task.Name, err))
			}
			continue
		}

		log.Info("Created Task", "task", task.Name, "item", item.ID)
		newTasksCreated++
		activeTasks++
	}

	tasksCreatedTotal.Add(float64(newTasksCreated))

	// Close beads whose pull request has merged. This runs on every cycle,
	// independent of whether discovery found anything, and its failures are
	// reported with the other per-item errors without blocking them.
	if closer, ok := src.(source.MergeCloser); ok {
		if err := closeMergedBeads(ctx, cl, &ts, closer, existingTaskMap); err != nil {
			createErrs = append(createErrs, err)
		}
	}

	// Create child beads from finished Tasks' proposals, once per Task.
	if creator, ok := src.(source.ChildCreator); ok {
		if err := createChildBeads(ctx, cl, &ts, creator, existingTaskMap); err != nil {
			createErrs = append(createErrs, err)
		}
	}

	// Update status in a single batch
	if err := cl.Get(ctx, key, &ts); err != nil {
		return fmt.Errorf("re-fetching TaskSpawner for status update: %w", err)
	}

	cycleErr := errors.Join(createErrs...)

	now := metav1.Now()
	ts.Status.Phase = kelos.TaskSpawnerPhaseRunning
	ts.Status.LastDiscoveryTime = &now
	ts.Status.TotalDiscovered = len(items)
	ts.Status.TotalTasksCreated += newTasksCreated
	ts.Status.ActiveTasks = activeTasks
	ts.Status.Message = fmt.Sprintf("Discovered %d items, created %d tasks total", ts.Status.TotalDiscovered, ts.Status.TotalTasksCreated)
	if cycleErr != nil {
		ts.Status.Message = fmt.Sprintf("Discovered %d items, created %d tasks total; %d creation error(s): %v", ts.Status.TotalDiscovered, ts.Status.TotalTasksCreated, len(createErrs), cycleErr)
	}

	// Record whether task creation hit errors this cycle so a persistent
	// namespace name collision surfaces on the resource instead of the spawner
	// reporting healthy.
	setDiscoveryErrorCondition(&ts, cycleErr)

	// Clear Suspended condition since we are running
	meta.SetStatusCondition(&ts.Status.Conditions, metav1.Condition{
		Type:               "Suspended",
		Status:             metav1.ConditionFalse,
		Reason:             "Running",
		Message:            "TaskSpawner is running",
		ObservedGeneration: ts.Generation,
	})

	// Surface whether the spawner's maxTotalTasks limit has been reached, so
	// clients and tests can observe that task creation has stopped for that
	// reason while the limit itself is still enforced above.
	conditionStatus := metav1.ConditionFalse
	conditionReason := "LimitAvailable"
	conditionMessage := "maxTotalTasks limit has not been reached"
	if maxTotalTasks > 0 && ts.Status.TotalTasksCreated >= maxTotalTasks {
		conditionStatus = metav1.ConditionTrue
		conditionReason = "LimitReached"
		conditionMessage = fmt.Sprintf("Total tasks created (%d) has reached maxTotalTasks (%d)", ts.Status.TotalTasksCreated, maxTotalTasks)
	}
	for _, conditionType := range []string{"MaxTotalTasksReached", "TaskBudgetExhausted"} {
		meta.SetStatusCondition(&ts.Status.Conditions, metav1.Condition{
			Type:               conditionType,
			Status:             conditionStatus,
			Reason:             conditionReason,
			Message:            conditionMessage,
			ObservedGeneration: ts.Generation,
		})
	}

	if err := cl.Status().Update(ctx, &ts); err != nil {
		return fmt.Errorf("updating TaskSpawner status: %w", err)
	}

	// Surface per-item creation failures (e.g. a rendered name colliding with a
	// Task owned by another spawner) after status has been updated, so the
	// reconciler records the error and other items are still processed. A cycle
	// that hit creation errors is not a success, so do not count it as one.
	if cycleErr != nil {
		return cycleErr
	}

	// Count the cycle as successful only after the status write commits.
	discoveryTotal.Inc()

	return nil
}

// conditionDiscoveryError is set on a TaskSpawner when a discovery cycle fails
// to create one or more Tasks (e.g. a name collision or an unresolvable
// nameTemplate), so the failure is visible on the resource.
const conditionDiscoveryError = "DiscoveryError"

// setDiscoveryErrorCondition records (or clears) the DiscoveryError condition
// based on whether the cycle hit creation errors.
func setDiscoveryErrorCondition(ts *kelos.TaskSpawner, cycleErr error) {
	status := metav1.ConditionFalse
	reason := "NoErrors"
	message := "Task creation succeeded for all discovered items"
	if cycleErr != nil {
		status = metav1.ConditionTrue
		reason = "TaskCreationFailed"
		message = cycleErr.Error()
	}
	meta.SetStatusCondition(&ts.Status.Conditions, metav1.Condition{
		Type:               conditionDiscoveryError,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: ts.Generation,
	})
}

// recordCycleFailure marks the TaskSpawner as failed with an actionable message
// for cycle-level errors that abort before the normal status update (e.g. an
// unresolvable nameTemplate), then returns the original error.
func recordCycleFailure(ctx context.Context, cl client.Client, key types.NamespacedName, cycleErr error) error {
	var ts kelos.TaskSpawner
	if getErr := cl.Get(ctx, key, &ts); getErr != nil {
		return errors.Join(cycleErr, fmt.Errorf("fetching TaskSpawner to record failure: %w", getErr))
	}
	// Do not advance LastDiscoveryTime: the cycle aborted without processing the
	// discovered ticks, and CronSource uses that watermark as the lower bound for
	// the next discovery. Advancing it here would permanently skip the ticks that
	// this failed cycle did not create Tasks for once the configuration is fixed.
	ts.Status.Phase = kelos.TaskSpawnerPhaseFailed
	ts.Status.Message = cycleErr.Error()
	setDiscoveryErrorCondition(&ts, cycleErr)
	if updErr := cl.Status().Update(ctx, &ts); updErr != nil {
		return errors.Join(cycleErr, fmt.Errorf("updating TaskSpawner status: %w", updErr))
	}
	return cycleErr
}

// sourceAnnotations returns annotations that stamp GitHub source metadata
// onto a spawned Task. These annotations enable downstream consumers (such
// as the reporting watcher) to identify the originating issue or PR.
func sourceAnnotations(ts *kelos.TaskSpawner, item source.WorkItem) map[string]string {
	if ts.Spec.When.GitHubIssues == nil && ts.Spec.When.GitHubPullRequests == nil {
		return nil
	}

	kind := "issue"
	if item.Kind == "PR" {
		kind = "pull-request"
	}

	annotations := map[string]string{
		reporting.AnnotationSourceKind:   kind,
		reporting.AnnotationSourceNumber: strconv.Itoa(item.Number),
	}

	if reportingEnabled(ts) {
		annotations[reporting.AnnotationGitHubReporting] = "enabled"
		annotations[reporting.AnnotationGitHubCommentMode] = string(resolvedCommentMode(ts))
	}

	if checksReportingEnabled(ts) {
		annotations[reporting.AnnotationGitHubChecks] = "enabled"
		if item.HeadSHA != "" {
			annotations[reporting.AnnotationSourceSHA] = item.HeadSHA
		}
		if name := resolvedCheckName(ts); name != "" {
			annotations[reporting.AnnotationGitHubCheckName] = name
		}
	}

	stampIssueLabelPolicy(ts, annotations)

	return annotations
}

// stampIssueLabelPolicy copies when.githubIssues.onSuccess/onFailure onto the
// Task's annotations. The reporter has no access to the TaskSpawner spec, so
// this stamping is what makes the policy reachable at all — the same pattern
// AnnotationGitHubCheckName already uses.
//
// Consequence worth knowing before enabling it: like every annotation here, this
// is written at Task CREATION time, so turning the policy on covers NO Task
// already in flight. Those keep their trigger label and re-arm the loop one final
// time; the Task spawned after them carries the annotation and is the last one.
// Plan for that one-cycle tail rather than hand-patching live objects.
func stampIssueLabelPolicy(ts *kelos.TaskSpawner, annotations map[string]string) {
	issues := ts.Spec.When.GitHubIssues
	if issues == nil {
		return
	}
	if issues.OnSuccess == nil && issues.OnFailure == nil {
		return
	}

	// The reporter returns early unless comment reporting is enabled, so without
	// it these annotations would sit on the Task looking configured while doing
	// nothing. Log rather than stamp: a visible misconfiguration beats an
	// invisible no-op.
	if !reportingEnabled(ts) {
		ctrl.Log.WithName("spawner").Info(
			"Ignoring when.githubIssues.onSuccess/onFailure because reporting is not enabled; "+
				"the label policy is applied by the reporter, so it cannot fire without it",
			"taskspawner", ts.Name, "namespace", ts.Namespace)
		return
	}

	if oc := issues.OnSuccess; oc != nil && len(oc.RemoveLabels) > 0 {
		annotations[reporting.AnnotationGitHubRemoveLabelsOnSuccess] = strings.Join(oc.RemoveLabels, ",")
	}

	if fp := issues.OnFailure; fp != nil {
		// A nil MaxAttempts means "unset", which defaults to the bead reaper's
		// ceiling. An explicit 0 means "no ceiling" and must survive untouched.
		maxAttempts := int32(reporting.DefaultMaxAttempts)
		if fp.MaxAttempts != nil {
			maxAttempts = *fp.MaxAttempts
		}
		annotations[reporting.AnnotationGitHubFailureMaxAttempts] = strconv.Itoa(int(maxAttempts))

		prefix := fp.AttemptLabelPrefix
		if prefix == "" {
			prefix = reporting.DefaultAttemptLabelPrefix
		}
		annotations[reporting.AnnotationGitHubFailureAttemptLabelPrefix] = prefix

		blocked := fp.BlockedLabel
		if blocked == "" {
			blocked = reporting.DefaultBlockedLabel
		}
		annotations[reporting.AnnotationGitHubFailureBlockedLabel] = blocked

		if len(fp.RemoveLabels) > 0 {
			annotations[reporting.AnnotationGitHubFailureRemoveLabels] = strings.Join(fp.RemoveLabels, ",")
		}
	}
}

// reportingEnabled returns true when GitHub comment reporting is configured
// and enabled on the TaskSpawner. This only covers polling-based sources
// (Issues, PRs); webhook-based reporting is handled by the webhook server
// and its handler.
func reportingEnabled(ts *kelos.TaskSpawner) bool {
	if ts.Spec.When.GitHubIssues != nil && ts.Spec.When.GitHubIssues.Reporting != nil {
		rep := ts.Spec.When.GitHubIssues.Reporting
		return rep.Enabled || rep.Comments != nil
	}
	if ts.Spec.When.GitHubPullRequests != nil && ts.Spec.When.GitHubPullRequests.Reporting != nil {
		rep := ts.Spec.When.GitHubPullRequests.Reporting
		return rep.Enabled || rep.Comments != nil
	}
	return false
}

// resolvedCommentMode returns the configured comment mode. The deprecated
// Enabled field and an empty Comments configuration retain PerTask behavior.
func resolvedCommentMode(ts *kelos.TaskSpawner) kelos.GitHubCommentMode {
	var rep *kelos.GitHubReporting
	if ts.Spec.When.GitHubIssues != nil {
		rep = ts.Spec.When.GitHubIssues.Reporting
	} else if ts.Spec.When.GitHubPullRequests != nil {
		rep = ts.Spec.When.GitHubPullRequests.Reporting
	}
	if rep != nil && rep.Comments != nil && rep.Comments.Mode != "" {
		return rep.Comments.Mode
	}
	return kelos.GitHubCommentModePerTask
}

// checksReportingEnabled returns true when GitHub Checks API reporting is
// configured and enabled on the TaskSpawner.
func checksReportingEnabled(ts *kelos.TaskSpawner) bool {
	if ts.Spec.When.GitHubPullRequests != nil && ts.Spec.When.GitHubPullRequests.Reporting != nil && ts.Spec.When.GitHubPullRequests.Reporting.Checks != nil {
		return true
	}
	return false
}

// resolvedCheckName returns the configured check name, or empty string for
// the default.
func resolvedCheckName(ts *kelos.TaskSpawner) string {
	if ts.Spec.When.GitHubPullRequests != nil && ts.Spec.When.GitHubPullRequests.Reporting != nil && ts.Spec.When.GitHubPullRequests.Reporting.Checks != nil {
		return ts.Spec.When.GitHubPullRequests.Reporting.Checks.Name
	}
	return ""
}

type resolvedGitHubCommentPolicy struct {
	TriggerComment    string
	ExcludeComments   []string
	AllowedUsers      []string
	AllowedTeams      []string
	MinimumPermission string
}

func githubTeamRefsToStrings(teams []kelos.GitHubTeamRef) []string {
	if len(teams) == 0 {
		return nil
	}

	out := make([]string, len(teams))
	for i, team := range teams {
		out[i] = string(team)
	}
	return out
}

func resolveGitHubCommentPolicy(policy *kelos.GitHubCommentPolicy) resolvedGitHubCommentPolicy {
	if policy == nil {
		return resolvedGitHubCommentPolicy{}
	}

	return resolvedGitHubCommentPolicy{
		TriggerComment:    policy.TriggerComment,
		ExcludeComments:   append([]string(nil), policy.ExcludeComments...),
		AllowedUsers:      append([]string(nil), policy.AllowedUsers...),
		AllowedTeams:      githubTeamRefsToStrings(policy.AllowedTeams),
		MinimumPermission: policy.MinimumPermission,
	}
}

func buildSource(ctx context.Context, ts *kelos.TaskSpawner, owner, repo, apiBaseURL string, tokenResolver func(context.Context) (string, error), jiraBaseURL, jiraProject, jiraJQL string, httpClient *http.Client) (source.Source, error) {
	return buildSourceWithProxy(ctx, ts, owner, repo, "", apiBaseURL, tokenResolver, jiraBaseURL, jiraProject, jiraJQL, httpClient)
}

func buildSourceWithProxy(ctx context.Context, ts *kelos.TaskSpawner, owner, repo, ghProxyURL, apiBaseURL string, tokenResolver func(context.Context) (string, error), jiraBaseURL, jiraProject, jiraJQL string, httpClient *http.Client) (source.Source, error) {
	if ts.Spec.When.GitHubIssues != nil {
		gh := ts.Spec.When.GitHubIssues
		commentPolicy := resolveGitHubCommentPolicy(gh.CommentPolicy)
		baseURL := apiBaseURL
		token := ""
		if ghProxyURL != "" {
			baseURL = ghProxyURL
		} else if tokenResolver != nil {
			resolvedToken, err := tokenResolver(ctx)
			if err != nil {
				return nil, err
			}
			token = resolvedToken
		}
		return &source.GitHubSource{
			Owner:             owner,
			Repo:              repo,
			Types:             gh.Types,
			Labels:            gh.Labels,
			ExcludeLabels:     gh.ExcludeLabels,
			State:             gh.State,
			Assignee:          gh.Assignee,
			Author:            gh.Author,
			ExcludeAuthors:    gh.ExcludeAuthors,
			Token:             token,
			BaseURL:           baseURL,
			Client:            httpClient,
			TriggerComment:    commentPolicy.TriggerComment,
			ExcludeComments:   commentPolicy.ExcludeComments,
			AllowedUsers:      commentPolicy.AllowedUsers,
			AllowedTeams:      commentPolicy.AllowedTeams,
			MinimumPermission: commentPolicy.MinimumPermission,
			PriorityLabels:    gh.PriorityLabels,
		}, nil
	}

	if ts.Spec.When.GitHubPullRequests != nil {
		gh := ts.Spec.When.GitHubPullRequests
		commentPolicy := resolveGitHubCommentPolicy(gh.CommentPolicy)
		baseURL := apiBaseURL
		token := ""
		if ghProxyURL != "" {
			baseURL = ghProxyURL
		} else if tokenResolver != nil {
			resolvedToken, err := tokenResolver(ctx)
			if err != nil {
				return nil, err
			}
			token = resolvedToken
		}

		src := &source.GitHubPullRequestSource{
			Owner:             owner,
			Repo:              repo,
			Labels:            gh.Labels,
			ExcludeLabels:     gh.ExcludeLabels,
			State:             gh.State,
			Author:            gh.Author,
			ExcludeAuthors:    gh.ExcludeAuthors,
			Token:             token,
			BaseURL:           baseURL,
			Client:            httpClient,
			ReviewState:       gh.ReviewState,
			TriggerComment:    commentPolicy.TriggerComment,
			ExcludeComments:   commentPolicy.ExcludeComments,
			AllowedUsers:      commentPolicy.AllowedUsers,
			AllowedTeams:      commentPolicy.AllowedTeams,
			MinimumPermission: commentPolicy.MinimumPermission,
			Draft:             gh.Draft,
			PriorityLabels:    gh.PriorityLabels,
		}
		if gh.FilePatterns != nil {
			src.FileInclude = gh.FilePatterns.Include
			src.FileExclude = gh.FilePatterns.Exclude
		}
		return src, nil
	}

	if ts.Spec.When.Jira != nil {
		user := os.Getenv("JIRA_USER")
		token := os.Getenv("JIRA_TOKEN")

		return &source.JiraSource{
			BaseURL: jiraBaseURL,
			Project: jiraProject,
			JQL:     jiraJQL,
			User:    user,
			Token:   token,
		}, nil
	}

	if ts.Spec.When.Beads != nil {
		beads := ts.Spec.When.Beads

		// Unlike the other polled sources, the beads settings are read straight
		// from the spec: none of them need resolving against a flag the
		// controller had to compute. BEADS_WORKDIR is the exception — it is a
		// property of the pod the controller built, not of the spec.
		workDir := os.Getenv("BEADS_WORKDIR")
		if workDir == "" {
			workDir = defaultBeadsWorkDir
		}

		var limit int32
		if beads.Limit != nil {
			limit = *beads.Limit
		}

		var claim *source.BeadsClaim
		if beads.Claim != nil {
			claim = &source.BeadsClaim{Actor: beads.Claim.Actor}
		}

		src := &source.BeadsSource{
			Remote:        beads.Remote,
			Database:      beads.Database,
			Prefix:        beads.Prefix,
			Labels:        beads.Labels,
			ExcludeLabels: beads.ExcludeLabels,
			Limit:         limit,
			Claim:         claim,
			WorkDir:       workDir,
		}
		if beads.Server != nil {
			src.ServerHost = beads.Server.Host
			src.ServerPort = beads.Server.Port
		}

		// Close-on-merge is opt-in and only ever acts on beads this spawner
		// claimed, so it cannot be enabled without a claim actor.
		if closeCfg := beads.CloseOnMerge; closeCfg != nil {
			if beads.Claim == nil || beads.Claim.Actor == "" {
				return nil, fmt.Errorf("when.beads.closeOnMerge requires when.beads.claim.actor")
			}
			maxPerCycle := 0
			if closeCfg.MaxPerCycle != nil {
				maxPerCycle = int(*closeCfg.MaxPerCycle)
			}
			src.CloseOnMerge = &source.BeadsCloseOnMerge{Repo: closeCfg.Repo, MaxPerCycle: maxPerCycle}
			src.PullRequests = &source.GitHubPullRequests{
				BaseURL: closeCfg.APIBaseURL,
				Token:   tokenResolver,
				Client:  httpClient,
			}
		}

		// Creating children writes beads, so like closing it needs the claim
		// actor (only beads this spawner claimed may be split) and server mode.
		if cc := beads.CreateChildren; cc != nil {
			if beads.Claim == nil || beads.Claim.Actor == "" {
				return nil, fmt.Errorf("when.beads.createChildren requires when.beads.claim.actor")
			}
			if beads.Server == nil {
				return nil, fmt.Errorf("when.beads.createChildren requires when.beads.server")
			}
			maxChildren := 0
			if cc.MaxChildren != nil {
				maxChildren = int(*cc.MaxChildren)
			}
			src.CreateChildren = &source.BeadsCreateChildren{MaxChildren: maxChildren, Labels: cc.Labels}
		}
		return src, nil
	}

	if ts.Spec.When.Cron != nil {
		var lastDiscovery time.Time
		if ts.Status.LastDiscoveryTime != nil {
			lastDiscovery = ts.Status.LastDiscoveryTime.Time
		} else {
			lastDiscovery = ts.CreationTimestamp.Time
		}
		return &source.CronSource{
			Schedule:          ts.Spec.When.Cron.Schedule,
			LastDiscoveryTime: lastDiscovery,
		}, nil
	}

	return nil, fmt.Errorf("no source configured in TaskSpawner %s/%s", ts.Namespace, ts.Name)
}

// newGitHubTokenResolver returns a function that resolves a GitHub API token.
// It prefers a static PAT, then falls back to GitHub App credentials.
func newGitHubTokenResolver(token, appID, installID, privateKey, apiBaseURL string) func(context.Context) (string, error) {
	if token != "" {
		return func(context.Context) (string, error) { return token, nil }
	}
	if appID == "" || installID == "" || privateKey == "" {
		return nil
	}

	creds, err := githubapp.ParseCredentials(map[string][]byte{
		"appID":          []byte(appID),
		"installationID": []byte(installID),
		"privateKey":     []byte(privateKey),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to parse GitHub App credentials: %v\n", err)
		os.Exit(1)
	}

	tc := githubapp.NewTokenClient()
	if apiBaseURL != "" {
		tc.BaseURL = apiBaseURL
	}
	return githubapp.NewTokenProvider(tc, creds).Token
}

func priorityLabelsForTaskSpawner(ts *kelos.TaskSpawner) []string {
	if ts.Spec.When.GitHubIssues != nil {
		return ts.Spec.When.GitHubIssues.PriorityLabels
	}
	if ts.Spec.When.GitHubPullRequests != nil {
		return ts.Spec.When.GitHubPullRequests.PriorityLabels
	}
	return nil
}

// deriveUpstreamRepo extracts the owner/repo from the githubIssues.repo or
// githubPullRequests.repo override, returning it in "owner/repo" format.
// Returns an empty string when no override is configured.
func deriveUpstreamRepo(ts *kelos.TaskSpawner) string {
	var repoOverride string
	if ts.Spec.When.GitHubIssues != nil && ts.Spec.When.GitHubIssues.Repo != "" {
		repoOverride = ts.Spec.When.GitHubIssues.Repo
	} else if ts.Spec.When.GitHubPullRequests != nil && ts.Spec.When.GitHubPullRequests.Repo != "" {
		repoOverride = ts.Spec.When.GitHubPullRequests.Repo
	}
	return source.GitHubRepositoryName(repoOverride)
}

func parsePollInterval(s string) time.Duration {
	if s == "" {
		return 5 * time.Minute
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		// Try parsing as plain number (seconds)
		if n, err := strconv.Atoi(s); err == nil {
			return time.Duration(n) * time.Second
		}
		return 5 * time.Minute
	}
	return d
}

// beadCloseAnnotation records, on a Task, the final outcome of the close-on-merge
// check, so a Task whose answer cannot change is not examined again. The value
// is "<action>: <reason>" and the reason is written by the source from fixed text.
const beadCloseAnnotation = "kelos.dev/bead-close"

// beadChildrenAnnotation records, on a Task, the final outcome of the
// child-bead creation check, so a Task is examined for a proposal once.
const beadChildrenAnnotation = "kelos.dev/bead-children"

// createChildBeads offers each Succeeded, not yet decided Task of a
// beads-sourced spawner to the source, which creates the child beads its final
// message proposes. The proposal is the base64 "response: " line the Task
// recorded in status.outputs.
func createChildBeads(ctx context.Context, cl client.Client, ts *kelos.TaskSpawner, creator source.ChildCreator, tasks map[string]*kelos.Task) error {
	log := ctrl.Log.WithName("spawner")

	var eligible []*kelos.Task
	for _, t := range tasks {
		if t.Status.Phase != kelos.TaskPhaseSucceeded {
			continue
		}
		if _, decided := t.Annotations[beadChildrenAnnotation]; decided {
			continue
		}
		eligible = append(eligible, t)
	}
	sort.Slice(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		return a.Name < b.Name
	})

	var candidates []source.ChildCandidate
	byKey := make(map[string]*kelos.Task, len(eligible))
	for _, t := range eligible {
		var response string
		for _, o := range t.Status.Outputs {
			if v, ok := strings.CutPrefix(o, "response: "); ok {
				if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(v)); err == nil {
					response = string(raw)
				}
			}
		}
		beadID, _ := strings.CutPrefix(t.Name, ts.Name+"-")
		candidates = append(candidates, source.ChildCandidate{Key: t.Name, ParentID: beadID, Response: response})
		byKey[t.Name] = t
	}

	var errs []error
	for _, o := range creator.CreateChildBeads(ctx, candidates) {
		if o.Err != nil {
			log.Error(o.Err, "Creating child beads", "task", o.Key, "bead", o.ParentID, "reason", o.Reason)
			errs = append(errs, fmt.Errorf("bead %s: %s: %w", o.ParentID, o.Reason, o.Err))
		} else {
			log.Info("Child-bead decision", "task", o.Key, "bead", o.ParentID, "action", o.Action, "reason", o.Reason, "final", o.Terminal)
		}
		// A terminal outcome is recorded even when it is an error: the parent is
		// already marked, so retrying could never create a second chain.
		if !o.Terminal {
			continue
		}
		task := byKey[o.Key]
		if task == nil {
			continue
		}
		patch := client.MergeFrom(task.DeepCopy())
		if task.Annotations == nil {
			task.Annotations = map[string]string{}
		}
		task.Annotations[beadChildrenAnnotation] = o.Action + ": " + o.Reason
		if err := cl.Patch(ctx, task, patch); err != nil {
			errs = append(errs, fmt.Errorf("recording child-bead outcome on Task %s: %w", task.Name, err))
		}
	}
	return errors.Join(errs...)
}

// closeMergedBeads offers each finished, not yet decided Task of a beads-sourced
// spawner to the source's close-on-merge check, then records terminal outcomes
// on the Tasks. The bead ID is the part of the Task name after "<spawner>-", the
// same form taskNameForWorkItem produces, and the pull requests are the "pr:"
// lines the Task recorded in status.outputs.
func closeMergedBeads(ctx context.Context, cl client.Client, ts *kelos.TaskSpawner, closer source.MergeCloser, tasks map[string]*kelos.Task) error {
	log := ctrl.Log.WithName("spawner")

	var eligible []*kelos.Task
	for _, t := range tasks {
		if t.Status.Phase != kelos.TaskPhaseSucceeded && t.Status.Phase != kelos.TaskPhaseFailed {
			continue
		}
		if _, decided := t.Annotations[beadCloseAnnotation]; decided {
			continue
		}
		eligible = append(eligible, t)
	}
	sort.Slice(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		return a.Name < b.Name
	})

	var candidates []source.CloseCandidate
	byKey := make(map[string]*kelos.Task, len(eligible))
	for _, t := range eligible {
		var urls []string
		for _, o := range t.Status.Outputs {
			if v, ok := strings.CutPrefix(o, "pr: "); ok {
				urls = append(urls, strings.TrimSpace(v))
			}
		}
		beadID, _ := strings.CutPrefix(t.Name, ts.Name+"-")
		candidates = append(candidates, source.CloseCandidate{Key: t.Name, BeadID: beadID, PRURLs: urls})
		byKey[t.Name] = t
	}

	var errs []error
	for _, o := range closer.CloseMerged(ctx, candidates) {
		if o.Err != nil {
			log.Error(o.Err, "Closing bead on merge", "task", o.Key, "bead", o.BeadID, "reason", o.Reason)
			errs = append(errs, fmt.Errorf("bead %s: %s: %w", o.BeadID, o.Reason, o.Err))
		} else {
			log.Info("Close-on-merge decision", "task", o.Key, "bead", o.BeadID, "action", o.Action, "reason", o.Reason, "final", o.Terminal)
		}
		if !o.Terminal || o.Err != nil {
			continue
		}
		task := byKey[o.Key]
		if task == nil {
			continue
		}
		patch := client.MergeFrom(task.DeepCopy())
		if task.Annotations == nil {
			task.Annotations = map[string]string{}
		}
		task.Annotations[beadCloseAnnotation] = o.Action + ": " + o.Reason
		if err := cl.Patch(ctx, task, patch); err != nil {
			errs = append(errs, fmt.Errorf("recording close outcome on Task %s: %w", task.Name, err))
		}
	}
	return errors.Join(errs...)
}

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kelos "github.com/kelos-dev/kelos/api/v1alpha2"
	"github.com/kelos-dev/kelos/internal/source"
)

type fakeChildCreator struct {
	got []source.ChildCandidate
	out map[string]source.ChildOutcome
}

func (f *fakeChildCreator) CreateChildBeads(_ context.Context, c []source.ChildCandidate) []source.ChildOutcome {
	f.got = c
	var res []source.ChildOutcome
	for _, cand := range c {
		o := f.out[cand.Key]
		o.Key, o.ParentID = cand.Key, cand.ParentID
		res = append(res, o)
	}
	return res
}

func childTask(name string, phase kelos.TaskPhase, outputs []string, annotations map[string]string) *kelos.Task {
	return &kelos.Task{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Annotations: annotations},
		Status:     kelos.TaskStatus{Phase: phase, Outputs: outputs},
	}
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestCreateChildBeads_OffersOnlyUndecidedSucceededTasksWithTheirDecodedResponse(t *testing.T) {
	ts := &kelos.TaskSpawner{ObjectMeta: metav1.ObjectMeta{Name: "sunstone-beads", Namespace: "ns"}}
	ok := childTask("sunstone-beads-sunstone-epic", kelos.TaskPhaseSucceeded, []string{"branch: main", "response: " + b64("hello KELOS-CHILDREN-BEGIN")}, nil)
	failed := childTask("sunstone-beads-sunstone-f", kelos.TaskPhaseFailed, []string{"response: " + b64("x")}, nil)
	running := childTask("sunstone-beads-sunstone-r", kelos.TaskPhaseRunning, nil, nil)
	decided := childTask("sunstone-beads-sunstone-d", kelos.TaskPhaseSucceeded, []string{"response: " + b64("x")}, map[string]string{beadChildrenAnnotation: "created: done"})
	cl := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(ok, failed, running, decided).Build()

	creator := &fakeChildCreator{out: map[string]source.ChildOutcome{
		"sunstone-beads-sunstone-epic": {Action: source.ChildActionCreated, Reason: "created 3 child beads as a chain", Terminal: true},
	}}
	tasks := map[string]*kelos.Task{ok.Name: ok, failed.Name: failed, running.Name: running, decided.Name: decided}
	if err := createChildBeads(context.Background(), cl, ts, creator, tasks); err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(creator.got) != 1 {
		t.Fatalf("offered %d candidates, want 1: %+v", len(creator.got), creator.got)
	}
	if c := creator.got[0]; c.ParentID != "sunstone-epic" || c.Response != "hello KELOS-CHILDREN-BEGIN" {
		t.Errorf("candidate = %+v", c)
	}

	var got kelos.Task
	if err := cl.Get(context.Background(), types.NamespacedName{Name: ok.Name, Namespace: "ns"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Annotations[beadChildrenAnnotation] != "created: created 3 child beads as a chain" {
		t.Errorf("annotation = %q", got.Annotations[beadChildrenAnnotation])
	}
}

func TestCreateChildBeads_RecordsATerminalErrorSoItIsNeverRetried(t *testing.T) {
	ts := &kelos.TaskSpawner{ObjectMeta: metav1.ObjectMeta{Name: "sunstone-beads", Namespace: "ns"}}
	task := childTask("sunstone-beads-sunstone-epic", kelos.TaskPhaseSucceeded, []string{"response: " + b64("x")}, nil)
	cl := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(task).Build()
	creator := &fakeChildCreator{out: map[string]source.ChildOutcome{
		task.Name: {Action: source.ChildActionError, Reason: "creating stage 2 of 3 failed", Terminal: true, Err: errors.New("boom")},
	}}
	err := createChildBeads(context.Background(), cl, ts, creator, map[string]*kelos.Task{task.Name: task})
	if err == nil {
		t.Fatal("the error must be reported")
	}
	var got kelos.Task
	if gerr := cl.Get(context.Background(), client.ObjectKeyFromObject(task), &got); gerr != nil {
		t.Fatal(gerr)
	}
	if got.Annotations[beadChildrenAnnotation] == "" {
		t.Error("a terminal error must be recorded on the Task")
	}
}

func TestCreateChildBeads_NonTerminalOutcomeIsNotRecorded(t *testing.T) {
	ts := &kelos.TaskSpawner{ObjectMeta: metav1.ObjectMeta{Name: "sunstone-beads", Namespace: "ns"}}
	task := childTask("sunstone-beads-sunstone-epic", kelos.TaskPhaseSucceeded, nil, nil)
	cl := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(task).Build()
	creator := &fakeChildCreator{out: map[string]source.ChildOutcome{task.Name: {Action: source.ChildActionError, Reason: "could not read the parent bead", Err: errors.New("net")}}}
	_ = createChildBeads(context.Background(), cl, ts, creator, map[string]*kelos.Task{task.Name: task})
	var got kelos.Task
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(task), &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Annotations[beadChildrenAnnotation]; ok {
		t.Error("a retryable failure must not be recorded")
	}
}

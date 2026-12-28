package controllers

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kbatch "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	jobsmanagerv1beta1 "raczylo.com/jobs-manager-operator/api/v1beta1"
)

func TestDuplicateJobNamesFailTheWorkflow(t *testing.T) {
	tests := []struct {
		name          string
		first, second [2]string // group, job
		phase         string
		want          string
	}{
		{name: "good: distinct names run", first: [2]string{"a", "c"}, second: [2]string{"b", "c"}, phase: ExecutionStatusPending, want: ExecutionStatusRunning},
		{name: "bad: names join to the same Job name", first: [2]string{"a-b", "c"}, second: [2]string{"a", "b-c"}, phase: ExecutionStatusPending, want: ExecutionStatusFailed},
		{name: "bad: names differ only in case", first: [2]string{"a", "c"}, second: [2]string{"A", "c"}, phase: ExecutionStatusPending, want: ExecutionStatusFailed},
		{name: "edge: a finished workflow keeps its result", first: [2]string{"a-b", "c"}, second: [2]string{"a", "b-c"}, phase: ExecutionStatusSucceeded, want: ExecutionStatusSucceeded},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewMockClient()
			var groups []*jobsmanagerv1beta1.ManagedJobGroup
			for _, pair := range [][2]string{tt.first, tt.second} {
				group := NewTestGroup(pair[0], []*jobsmanagerv1beta1.ManagedJobDefinition{NewTestJobDef(pair[1], "busybox")})
				group.Parallel = true
				if tt.phase == ExecutionStatusSucceeded {
					group.Status = ExecutionStatusSucceeded
					group.Jobs[0].Status = ExecutionStatusSucceeded
				}
				groups = append(groups, group)
			}
			mj := NewTestManagedJob("wf", "default", groups)
			mj.Status.Phase = tt.phase
			controllerutil.AddFinalizer(mj, FinalizerName)
			c.AddManagedJob(mj)

			for range 3 {
				reconcileMock(t, c, mj)
			}

			assert.Equal(t, tt.want, stored(t, c, "wf").Status.Phase)
			if tt.want == ExecutionStatusFailed {
				assert.Zero(t, c.CreateCalls)
			}
		})
	}
}

func TestMissingRunningJob(t *testing.T) {
	tests := []struct {
		name    string
		uncache func() *MockClient // what the API server holds, beyond the cache
		want    string
	}{
		{name: "good: a Job that the cache does not hold yet keeps running", uncache: func() *MockClient {
			api := NewMockClient()
			api.AddJob(NewTestK8sJob("wf-g1-j1", "default", "wf", "g1", kbatch.JobStatus{Active: 1}))
			return api
		}, want: ExecutionStatusRunning},
		{name: "bad: a deleted Job fails the workflow", uncache: NewMockClient, want: ExecutionStatusFailed},
		{name: "edge: a foreign Job under the same name fails the workflow", uncache: func() *MockClient {
			api := NewMockClient()
			api.AddJob(foreignJob("wf-g1-j1", "wf"))
			return api
		}, want: ExecutionStatusFailed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewMockClient()
			mj := oneJobWorkflow("wf")
			mj.Spec.Retries = 3
			mj.Status.Phase = ExecutionStatusRunning
			mj.Spec.Groups[0].Status = ExecutionStatusRunning
			mj.Spec.Groups[0].Jobs[0].Status = ExecutionStatusRunning
			c.AddManagedJob(mj)
			r := &ManagedJobReconciler{Client: c, APIReader: tt.uncache(), Recorder: NewFakeRecorder()}

			for range 3 {
				_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "wf"}})
				require.NoError(t, err)
			}

			assert.Equal(t, tt.want, stored(t, c, "wf").Status.Phase)
			assert.Zero(t, c.CreateCalls, "a Job must not run twice")
		})
	}
}

func TestGoneWorkflowDropsMetricSeries(t *testing.T) {
	c := NewMockClient()
	before := testutil.CollectAndCount(JobsCreatedTotal)
	RecordJobCreated("default", "forced-wf", "g1")
	r := &ManagedJobReconciler{Client: c, Recorder: NewFakeRecorder()}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "forced-wf"}})

	require.NoError(t, err)
	assert.Equal(t, before, testutil.CollectAndCount(JobsCreatedTotal))
}

func TestDuplicateAddedAfterStart(t *testing.T) {
	tests := []struct {
		name     string
		phase    string // phase of the workflow before the edit
		existing string // status of the job that already ran
		want     string // status of that job after the edit
	}{
		{name: "good: a running job still records its result", phase: ExecutionStatusRunning, existing: ExecutionStatusRunning, want: ExecutionStatusSucceeded},
		{name: "bad: a new job does not take the result of a finished one", phase: ExecutionStatusSucceeded, existing: ExecutionStatusSucceeded, want: ExecutionStatusSucceeded},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewMockClient()
			mj := oneJobWorkflow("wf")
			mj.Status.Phase = tt.phase
			mj.Spec.Groups[0].Status = tt.existing
			mj.Spec.Groups[0].Jobs[0].Status = tt.existing
			mj.Spec.Groups = append(mj.Spec.Groups, NewTestGroup("G1", []*jobsmanagerv1beta1.ManagedJobDefinition{NewTestJobDef("j1", "busybox")}))
			c.AddManagedJob(mj)
			c.AddJob(NewTestK8sJob("wf-g1-j1", "default", "wf", "g1", kbatch.JobStatus{Succeeded: 1}))

			for range 3 {
				reconcileMock(t, c, mj)
			}

			got := stored(t, c, "wf")
			assert.Equal(t, ExecutionStatusFailed, got.Status.Phase)
			assert.Equal(t, tt.want, got.Spec.Groups[0].Jobs[0].Status)
			assert.Equal(t, ExecutionStatusPending, got.Spec.Groups[1].Jobs[0].Status)
			assert.Zero(t, c.CreateCalls)
		})
	}
}

func TestLostJobsNeedOneRead(t *testing.T) {
	jobs := make([]*jobsmanagerv1beta1.ManagedJobDefinition, 50)
	for i := range jobs {
		jobs[i] = NewTestJobDef(fmt.Sprintf("j%d", i), "busybox")
		jobs[i].Parallel = true
		jobs[i].Status = ExecutionStatusRunning
	}
	c, api := NewMockClient(), NewMockClient()
	mj := NewTestManagedJob("wf", "default", []*jobsmanagerv1beta1.ManagedJobGroup{NewTestGroup("g1", jobs)})
	mj.Spec.Groups[0].Status = ExecutionStatusRunning
	controllerutil.AddFinalizer(mj, FinalizerName)
	c.AddManagedJob(mj)
	r := &ManagedJobReconciler{Client: c, APIReader: api, Recorder: events.NewFakeRecorder(200)}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "wf"}})

	require.NoError(t, err)
	assert.Equal(t, ExecutionStatusFailed, stored(t, c, "wf").Status.Phase)
	assert.Equal(t, 1, api.GetCalls+api.ListCalls)
}

// pagedReader serves one Job of metadata per page.
type pagedReader struct {
	client.Reader
	jobs  []metav1.PartialObjectMetadata
	pages int
}

func (p *pagedReader) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	options := (&client.ListOptions{}).ApplyOptions(opts)
	metadata, ok := list.(*metav1.PartialObjectMetadataList)
	if !ok || options.Limit == 0 {
		return fmt.Errorf("want a paged metadata list, got %T with limit %d", list, options.Limit)
	}
	page, _ := strconv.Atoi(options.Continue)
	metadata.Items = []metav1.PartialObjectMetadata{p.jobs[page]}
	metadata.Continue = ""
	if page+1 < len(p.jobs) {
		metadata.Continue = strconv.Itoa(page + 1)
	}
	p.pages++
	return nil
}

func TestLostJobsReadMetadataInPages(t *testing.T) {
	mj := oneJobWorkflow("wf")
	mj.Status.Phase = ExecutionStatusRunning
	mj.Spec.Groups[0].Status = ExecutionStatusRunning
	mj.Spec.Groups[0].Jobs[0].Status = ExecutionStatusRunning
	c := NewMockClient()
	c.AddManagedJob(mj)
	other := NewTestK8sJob("other", "default", "other", "g1", kbatch.JobStatus{})
	owned := NewTestK8sJob("wf-g1-j1", "default", "wf", "g1", kbatch.JobStatus{})
	api := &pagedReader{jobs: []metav1.PartialObjectMetadata{{ObjectMeta: other.ObjectMeta}, {ObjectMeta: owned.ObjectMeta}}}
	r := &ManagedJobReconciler{Client: c, APIReader: api, Recorder: NewFakeRecorder()}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "wf"}})

	require.NoError(t, err)
	assert.Equal(t, ExecutionStatusRunning, stored(t, c, "wf").Status.Phase)
	assert.Equal(t, 2, api.pages)
}

func TestDeletedJobFailsTheWorkflowOnTheAPIServer(t *testing.T) {
	s := startAPIServer(t)
	ctx := context.Background()
	key := s.create(t, "lost")
	s.reconcile(t, key, 4)
	var job kbatch.Job
	require.NoError(t, s.client.Get(ctx, types.NamespacedName{Name: "lost-g1-j1", Namespace: "default"}, &job))

	// Without its labels the Job leaves the cached list, but it is not lost.
	job.Labels = nil
	require.NoError(t, s.client.Update(ctx, &job))
	s.reconcile(t, key, 1)
	mj := &jobsmanagerv1beta1.ManagedJob{}
	require.NoError(t, s.client.Get(ctx, key, mj))
	require.Equal(t, ExecutionStatusRunning, mj.Status.Phase)

	require.NoError(t, s.client.Delete(ctx, &job, client.PropagationPolicy(metav1.DeletePropagationBackground)))
	s.reconcile(t, key, 2)

	require.NoError(t, s.client.Get(ctx, key, mj))
	assert.Equal(t, ExecutionStatusFailed, mj.Status.Phase)
}

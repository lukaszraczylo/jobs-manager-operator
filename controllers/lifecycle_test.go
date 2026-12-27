package controllers

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kbatch "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
)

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

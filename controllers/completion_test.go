package controllers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kbatch "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	jobsmanagerv1beta1 "raczylo.com/jobs-manager-operator/api/v1beta1"
)

func TestSameJobNameUpdatesEveryDefinition(t *testing.T) {
	c := NewMockClient()
	mj := NewTestManagedJob("wf", "default", []*jobsmanagerv1beta1.ManagedJobGroup{
		NewTestGroup("a-b", []*jobsmanagerv1beta1.ManagedJobDefinition{NewTestJobDef("c", "busybox")}),
		NewTestGroup("a", []*jobsmanagerv1beta1.ManagedJobDefinition{NewTestJobDef("b-c", "busybox")}),
	})
	mj.Spec.Groups[1].Parallel = true
	controllerutil.AddFinalizer(mj, FinalizerName)
	c.AddManagedJob(mj)
	c.AddJob(NewTestK8sJob("wf-a-b-c", "default", "wf", "a", kbatch.JobStatus{Succeeded: 1}))

	for range 3 {
		reconcileMock(t, c, mj)
	}

	assert.Equal(t, ExecutionStatusSucceeded, stored(t, c, "wf").Status.Phase)
}

func TestFailedJobFailsTheWorkflow(t *testing.T) {
	c := NewMockClient()
	mj := NewTestManagedJob("wf", "default", []*jobsmanagerv1beta1.ManagedJobGroup{
		NewTestGroup("g1", []*jobsmanagerv1beta1.ManagedJobDefinition{
			NewTestJobDef("j1", "busybox"),
			NewTestJobDef("j2", "busybox"),
			NewTestJobDef("j3", "busybox"),
		}),
		NewTestGroup("g2", []*jobsmanagerv1beta1.ManagedJobDefinition{NewTestJobDef("j4", "busybox")}),
	})
	controllerutil.AddFinalizer(mj, FinalizerName)
	c.AddManagedJob(mj)

	for range 3 {
		reconcileMock(t, c, mj)
	}
	job := c.GetJobByKey("default/wf-g1-j1")
	require.NotNil(t, job)
	job.Status = failedJobStatus()
	job.Labels = job.Spec.Template.Labels // the API server copies these
	c.AddJob(job)
	for range 4 {
		reconcileMock(t, c, mj)
	}

	got := stored(t, c, "wf")
	assert.Equal(t, ExecutionStatusFailed, got.Status.Phase)
	assert.Equal(t, ExecutionStatusAborted, got.Spec.Groups[0].Jobs[2].Status)
	assert.Equal(t, ExecutionStatusAborted, got.Spec.Groups[1].Status)
}

func TestSpecRestartPolicyIsKept(t *testing.T) {
	s := startAPIServer(t)
	ctx := context.Background()
	mj := &jobsmanagerv1beta1.ManagedJob{}
	key := s.create(t, "restart")
	require.NoError(t, s.client.Get(ctx, key, mj))
	mj.Spec.Params.RestartPolicy = string(corev1.RestartPolicyNever)
	require.NoError(t, s.client.Update(ctx, mj))

	s.reconcile(t, key, 4)

	var job kbatch.Job
	require.NoError(t, s.client.Get(ctx, types.NamespacedName{Name: "restart-g1-j1", Namespace: "default"}, &job))
	assert.Equal(t, corev1.RestartPolicyNever, job.Spec.Template.Spec.RestartPolicy)
}

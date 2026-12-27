package controllers

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kbatch "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	jobsmanagerv1beta1 "raczylo.com/jobs-manager-operator/api/v1beta1"
)

// lagClient serves ManagedJob Gets from a snapshot, as a lagging informer cache does.
type lagClient struct {
	*MockClient
	snapshot *jobsmanagerv1beta1.ManagedJob
}

func (l *lagClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if mj, ok := obj.(*jobsmanagerv1beta1.ManagedJob); ok && l.snapshot != nil {
		l.snapshot.DeepCopyInto(mj)
		return nil
	}
	return l.MockClient.Get(ctx, key, obj, opts...)
}

func TestStaleCacheDoesNotStartDependentJobs(t *testing.T) {
	ctx := context.Background()
	c := &lagClient{MockClient: NewMockClient()}
	mj := NewTestManagedJob("wf", "default", []*jobsmanagerv1beta1.ManagedJobGroup{
		NewTestGroup("a", []*jobsmanagerv1beta1.ManagedJobDefinition{NewTestJobDef("first", "busybox")}),
		NewTestGroup("b", []*jobsmanagerv1beta1.ManagedJobDefinition{NewTestJobDef("second", "busybox")}),
	})
	mj.Spec.Params.ServiceAccount = "restricted"
	require.NoError(t, c.Create(ctx, mj))
	r := &ManagedJobReconciler{Client: c, Recorder: NewFakeRecorder()}
	key := types.NamespacedName{Namespace: "default", Name: "wf"}

	for range 4 {
		snapshot := &jobsmanagerv1beta1.ManagedJob{}
		require.NoError(t, c.MockClient.Get(ctx, key, snapshot))
		c.snapshot = snapshot
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
	}

	require.Len(t, c.jobs, 1)
	for _, job := range c.jobs {
		assert.Equal(t, "restricted", job.Spec.Template.Spec.ServiceAccountName)
	}
}

// Only the Jobs of a workflow enter the cache, so other Jobs cannot fill operator memory.
func TestCacheHoldsOnlyWorkflowJobs(t *testing.T) {
	byObject := CacheOptions().ByObject
	require.Len(t, byObject, 1)
	for object, options := range byObject {
		assert.IsType(t, &kbatch.Job{}, object)
		assert.True(t, options.Label.Matches(labelSetFromMap(map[string]string{LabelWorkflowName: "wf"})))
		assert.False(t, options.Label.Matches(labelSetFromMap(map[string]string{"app": "other"})))
	}
}

func TestAuthorLabelsDoNotReplaceOperatorLabels(t *testing.T) {
	ctx := context.Background()
	c := NewMockClient()
	mj := oneJobWorkflow("wf")
	mj.Spec.Params.Labels = map[string]string{LabelWorkflowName: "other", "team": "a"}
	require.NoError(t, c.Create(ctx, mj))
	r := &ManagedJobReconciler{Client: c, Recorder: NewFakeRecorder()}
	for range 4 {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "wf"}})
		require.NoError(t, err)
	}

	require.Len(t, c.jobs, 1)
	for _, job := range c.jobs {
		assert.Equal(t, "wf", job.Spec.Template.Labels[LabelWorkflowName])
		assert.Equal(t, "a", job.Spec.Template.Labels["team"])
	}
}

func TestManagerRunsAWorkflowWithTheLimitedCache(t *testing.T) {
	s := startAPIServer(t)
	config, err := s.env.AddUser(envtest.User{Name: "manager", Groups: []string{"system:masters"}}, nil)
	require.NoError(t, err)
	mgr, err := ctrl.NewManager(config.Config(), ctrl.Options{
		Scheme:  s.client.Scheme(),
		Cache:   CacheOptions(),
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	require.NoError(t, err)
	require.NoError(t, (&ManagedJobReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
		Recorder:  mgr.GetEventRecorder("test"),
	}).SetupWithManager(mgr))
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		stop()
		require.NoError(t, <-done)
	})

	foreign := &kbatch.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "live-g1-j1", Namespace: "default"},
		Spec: kbatch.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers:    []corev1.Container{{Name: "c", Image: "busybox"}},
		}}},
	}
	require.NoError(t, s.client.Create(context.Background(), foreign))
	own := s.create(t, "own")
	taken := s.create(t, "live")

	phase := func(key types.NamespacedName) string {
		status, _ := s.get(t, key).Object["status"].(map[string]any)
		value, _ := status["phase"].(string)
		return value
	}
	// The foreign Job is outside the cache, so only the direct read can find it.
	require.Eventually(t, func() bool { return phase(taken) == ExecutionStatusFailed }, 30*time.Second, 100*time.Millisecond)
	require.Eventually(t, func() bool {
		return s.client.Get(context.Background(), types.NamespacedName{Name: "own-g1-j1", Namespace: "default"}, &kbatch.Job{}) == nil
	}, 30*time.Second, 100*time.Millisecond)
	assert.Equal(t, ExecutionStatusRunning, phase(own))
}

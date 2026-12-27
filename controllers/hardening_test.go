package controllers

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kbatch "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/yaml"

	jobsmanagerv1beta1 "raczylo.com/jobs-manager-operator/api/v1beta1"
)

func reconcileMock(t *testing.T, c *MockClient, mj *jobsmanagerv1beta1.ManagedJob) {
	t.Helper()
	r := &ManagedJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: NewFakeRecorder()}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: mj.Name, Namespace: mj.Namespace}})
	require.NoError(t, err)
}

func stored(t *testing.T, c *MockClient, name string) *jobsmanagerv1beta1.ManagedJob {
	t.Helper()
	mj := &jobsmanagerv1beta1.ManagedJob{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, mj))
	return mj
}

func oneJobWorkflow(name string) *jobsmanagerv1beta1.ManagedJob {
	mj := NewTestManagedJob(name, "default", []*jobsmanagerv1beta1.ManagedJobGroup{
		NewTestGroup("g1", []*jobsmanagerv1beta1.ManagedJobDefinition{NewTestJobDef("j1", "busybox")}),
	})
	controllerutil.AddFinalizer(mj, FinalizerName)
	return mj
}

func foreignJob(name, workflow string) *kbatch.Job {
	job := NewTestK8sJob(name, "default", workflow, "g1", kbatch.JobStatus{Succeeded: 1})
	job.OwnerReferences = nil
	return job
}

func TestDeletionKeepsJobsItDoesNotOwn(t *testing.T) {
	c := NewMockClient()
	mj := oneJobWorkflow("wf")
	now := metav1.Now()
	mj.DeletionTimestamp = &now
	c.AddManagedJob(mj)
	c.AddJob(foreignJob("foreign", "wf"))

	reconcileMock(t, c, mj)

	assert.NotNil(t, c.GetJobByKey("default/foreign"))
}

func TestForeignJobDoesNotCompleteWorkflow(t *testing.T) {
	c := NewMockClient()
	mj := oneJobWorkflow("wf")
	c.AddManagedJob(mj)
	c.AddJob(foreignJob("wf-g1-j1", "wf"))
	c.CreateError = apierrors.NewAlreadyExists(kbatch.Resource("jobs"), "wf-g1-j1")

	for range 3 {
		reconcileMock(t, c, mj)
	}

	assert.Equal(t, ExecutionStatusFailed, stored(t, c, "wf").Status.Phase)
}

func TestOversizedWorkflowIsNotExpanded(t *testing.T) {
	jobs := make([]*jobsmanagerv1beta1.ManagedJobDefinition, 400)
	for i := range jobs {
		jobs[i] = NewTestJobDef(fmt.Sprintf("job-%03d", i), "busybox")
	}
	c := NewMockClient()
	mj := NewTestManagedJob("wf", "default", []*jobsmanagerv1beta1.ManagedJobGroup{NewTestGroup("g1", jobs)})
	controllerutil.AddFinalizer(mj, FinalizerName)
	c.AddManagedJob(mj)

	reconcileMock(t, c, mj)

	assert.Empty(t, stored(t, c, "wf").Spec.Groups[0].Jobs[399].Dependencies)
	assert.Equal(t, ExecutionStatusFailed, stored(t, c, "wf").Status.Phase)
	assert.Zero(t, c.CreateCalls)
}

func TestDeletionDropsMetricSeries(t *testing.T) {
	c := NewMockClient()
	mj := oneJobWorkflow("metrics-wf")
	now := metav1.Now()
	mj.DeletionTimestamp = &now
	c.AddManagedJob(mj)
	before := testutil.CollectAndCount(JobsCreatedTotal)
	RecordJobCreated("default", "metrics-wf", "g1")

	reconcileMock(t, c, mj)

	assert.Equal(t, before, testutil.CollectAndCount(JobsCreatedTotal))
}

func TestRecorderEventsAreAllowed(t *testing.T) {
	for _, path := range []string{"../config/rbac/role.yaml", "../charts/jobs-manager-operator/templates/manager-rbac.yaml"} {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Regexp(t, `(?s)- events\.k8s\.io\s+resources:\s+- events\s+verbs:\s+- create\s+- patch`, string(data), path)
	}
}

// Helm prunes every CR field that the chart schema does not declare.
func TestChartCRDMatchesGeneratedCRD(t *testing.T) {
	schema := func(path string) any {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		templates := regexp.MustCompile(`(?m)^.*\{\{.*\}\}.*\n?`)
		var crd struct {
			Spec struct {
				Versions []struct {
					Schema  map[string]any `json:"schema"`
					Columns []any          `json:"additionalPrinterColumns"`
				} `json:"versions"`
			} `json:"spec"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(templates.ReplaceAllString(string(data), "")), &crd))
		require.Len(t, crd.Spec.Versions, 1)
		return crd.Spec.Versions[0]
	}

	generated := schema("../config/crd/bases/jobsmanager.raczylo.com_managedjobs.yaml")
	chart := schema("../charts/jobs-manager-operator/templates/managedjob-crd.yaml")
	assert.True(t, reflect.DeepEqual(generated, chart), "chart CRD schema differs from config/crd/bases")
	assert.False(t, strings.Contains(fmt.Sprint(chart), "jsonPath:.status "))
}

func TestExpansionBoundCountsInheritedParameters(t *testing.T) {
	big := strings.Repeat("a", 64<<10)
	huge := resource.MustParse("1")
	tests := []struct {
		name   string
		level  string
		params jobsmanagerv1beta1.ManagedJobParameters
		want   bool
	}{
		{name: "bad spec annotations", level: "spec", params: jobsmanagerv1beta1.ManagedJobParameters{Annotations: map[string]string{"a": big}}, want: true},
		{name: "bad group labels", level: "group", params: jobsmanagerv1beta1.ManagedJobParameters{Labels: map[string]string{"a": big}}, want: true},
		{name: "bad spec service account", level: "spec", params: jobsmanagerv1beta1.ManagedJobParameters{ServiceAccount: big}, want: true},
		{name: "bad spec resources", level: "spec", params: jobsmanagerv1beta1.ManagedJobParameters{Resources: &corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceName(big): huge}}}, want: true},
		{name: "good small annotations", level: "spec", params: jobsmanagerv1beta1.ManagedJobParameters{Annotations: map[string]string{"a": "b"}}},
		{name: "edge no parameters", level: "spec"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jobs := make([]*jobsmanagerv1beta1.ManagedJobDefinition, 100)
			for i := range jobs {
				jobs[i] = NewTestJobDef(fmt.Sprintf("job-%03d", i), "busybox")
				jobs[i].Parallel = true
			}
			mj := NewTestManagedJob("wf", "default", []*jobsmanagerv1beta1.ManagedJobGroup{NewTestGroup("g1", jobs)})
			if tt.level == "group" {
				mj.Spec.Groups[0].Params = tt.params
			} else {
				mj.Spec.Params = tt.params
			}

			assert.Equal(t, tt.want, expansionTooLarge(mj))
		})
	}
}

func TestJobStatusIsStable(t *testing.T) {
	failed := []kbatch.JobCondition{{Type: kbatch.JobFailed, Status: corev1.ConditionTrue}}
	tests := []struct {
		name   string
		status kbatch.JobStatus
		want   string
	}{
		{name: "good retried then succeeded", want: ExecutionStatusSucceeded, status: kbatch.JobStatus{Failed: 1, Succeeded: 1}},
		{name: "bad retries exhausted", want: ExecutionStatusFailed, status: kbatch.JobStatus{Failed: 2, Conditions: failed}},
		{name: "edge waiting for retry", want: ExecutionStatusRunning, status: kbatch.JobStatus{Failed: 1}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewMockClient()
			mj := oneJobWorkflow("wf")
			mj.Spec.Groups[0].Status = ExecutionStatusRunning
			mj.Spec.Groups[0].Jobs[0].Status = ExecutionStatusRunning
			c.AddManagedJob(mj)
			c.AddJob(NewTestK8sJob("wf-g1-j1", "default", "wf", "g1", tt.status))

			for range 3 {
				reconcileMock(t, c, mj)
				assert.Equal(t, tt.want, stored(t, c, "wf").Spec.Groups[0].Jobs[0].Status)
			}
		})
	}
}

// A zero-valued params block inherits, so it must not hide the parent's size.
func TestExpansionBoundWithEmptyJobParameters(t *testing.T) {
	big := strings.Repeat("a", 64<<10)
	type params = jobsmanagerv1beta1.ManagedJobParameters
	tests := map[string]struct{ parent, job params }{
		"annotations": {parent: params{Annotations: map[string]string{"a": big}}, job: params{Annotations: map[string]string{}}},
		"labels":      {parent: params{Labels: map[string]string{"a": big}}, job: params{Labels: map[string]string{}}},
		"resources": {
			parent: params{Resources: &corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceName(big): resource.MustParse("1")}}},
			job:    params{Resources: &corev1.ResourceRequirements{}},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			jobs := make([]*jobsmanagerv1beta1.ManagedJobDefinition, 100)
			for i := range jobs {
				jobs[i] = NewTestJobDef(fmt.Sprintf("job-%03d", i), "busybox")
				jobs[i].Parallel = true
				jobs[i].Params = tt.job
			}
			mj := NewTestManagedJob("wf", "default", []*jobsmanagerv1beta1.ManagedJobGroup{NewTestGroup("g1", jobs)})
			mj.Spec.Params = tt.parent

			assert.True(t, expansionTooLarge(mj))
		})
	}
}

// Overridden maps must cost nothing: the expansion bound cannot count them.
func TestOverriddenParameterMapsAreNotCopied(t *testing.T) {
	parent := jobsmanagerv1beta1.ManagedJobParameters{Labels: map[string]string{}, Annotations: map[string]string{}}
	for i := range 10_000 {
		parent.Labels[fmt.Sprint(i)] = ""
		parent.Annotations[fmt.Sprint(i)] = ""
	}
	child := jobsmanagerv1beta1.ManagedJobParameters{Labels: map[string]string{"l": "1"}, Annotations: map[string]string{"a": "2"}}
	var cp connPackage

	var got jobsmanagerv1beta1.ManagedJobParameters
	allocations := testing.AllocsPerRun(5, func() { got = cp.compileParameters(parent, parent, child) })

	assert.Equal(t, child.Labels, got.Labels)
	assert.Equal(t, child.Annotations, got.Annotations)
	assert.Less(t, allocations, 20.0)
}

func TestNamesAreValidatedByTheCRD(t *testing.T) {
	s := startAPIServer(t)
	ctx := context.Background()

	tests := []struct {
		name  string
		group string
		valid bool
	}{
		{name: "good lower case", group: "init-group", valid: true},
		{name: "good mixed case and dots", group: "Init.group_1", valid: true},
		{name: "bad escape sequence", group: "a\x1b[2J"},
		{name: "bad space", group: "a b"},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mj := oneJobWorkflow(fmt.Sprintf("names-%d", i))
			mj.ObjectMeta = metav1.ObjectMeta{Name: mj.Name, Namespace: mj.Namespace}
			mj.Status = jobsmanagerv1beta1.ManagedJobStatus{}
			mj.Spec.Groups[0].Name = tt.group

			err := s.client.Create(ctx, mj, client.DryRunAll)

			assert.Equal(t, tt.valid, err == nil, "%v", err)
		})
	}
}

func TestRetriesBecomeTheBackoffLimit(t *testing.T) {
	tests := []struct {
		name    string
		retries int
		want    int32
	}{
		{name: "good value", retries: 3, want: 3},
		{name: "edge zero means no retry", retries: 0, want: 0},
		{name: "bad value falls back to one", retries: 101, want: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			c := NewMockClient()
			mj := oneJobWorkflow("wf")
			mj.Spec.Retries = tt.retries
			require.NoError(t, c.Create(ctx, mj))
			r := &ManagedJobReconciler{Client: c, Recorder: NewFakeRecorder()}
			for range 4 {
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "wf"}})
				require.NoError(t, err)
			}

			require.Len(t, c.jobs, 1)
			for _, job := range c.jobs {
				require.NotNil(t, job.Spec.BackoffLimit)
				assert.Equal(t, tt.want, *job.Spec.BackoffLimit)
			}
		})
	}
}

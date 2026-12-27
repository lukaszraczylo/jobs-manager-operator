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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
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

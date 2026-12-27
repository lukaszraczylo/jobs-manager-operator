package controllers

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
)

func TestGoneWorkflowDropsMetricSeries(t *testing.T) {
	c := NewMockClient()
	before := testutil.CollectAndCount(JobsCreatedTotal)
	RecordJobCreated("default", "forced-wf", "g1")
	r := &ManagedJobReconciler{Client: c, Recorder: NewFakeRecorder()}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "forced-wf"}})

	require.NoError(t, err)
	assert.Equal(t, before, testutil.CollectAndCount(JobsCreatedTotal))
}

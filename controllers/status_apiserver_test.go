package controllers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	jobsmanagerv1beta1 "raczylo.com/jobs-manager-operator/api/v1beta1"
)

type apiServer struct {
	env        *envtest.Environment
	client     client.Client
	reconciler *ManagedJobReconciler
}

func startAPIServer(t *testing.T) apiServer {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run through `make test`")
	}

	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, env.Stop()) })

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	require.NoError(t, jobsmanagerv1beta1.AddToScheme(scheme))

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)

	return apiServer{
		env:        env,
		client:     c,
		reconciler: &ManagedJobReconciler{Client: c, Scheme: scheme, Recorder: NewFakeRecorder()},
	}
}

func (s apiServer) create(t *testing.T, name string) types.NamespacedName {
	t.Helper()
	mj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": jobsmanagerv1beta1.GroupVersion.String(),
		"kind":       "ManagedJob",
		"metadata":   map[string]any{"name": name, "namespace": "default"},
		"spec": map[string]any{
			"retries": int64(1),
			"groups": []any{map[string]any{
				"name": "g1",
				"jobs": []any{map[string]any{"name": "j1", "image": "busybox:1.36"}},
			}},
		},
	}}
	require.NoError(t, s.client.Create(context.Background(), mj))
	return types.NamespacedName{Name: name, Namespace: "default"}
}

func (s apiServer) get(t *testing.T, key types.NamespacedName) *unstructured.Unstructured {
	t.Helper()
	mj := &unstructured.Unstructured{}
	mj.SetGroupVersionKind(jobsmanagerv1beta1.GroupVersion.WithKind("ManagedJob"))
	require.NoError(t, s.client.Get(context.Background(), key, mj))
	return mj
}

func (s apiServer) reconcile(t *testing.T, key types.NamespacedName, times int) {
	t.Helper()
	for range times {
		_, err := s.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
	}
}

func assertStructuredStatus(t *testing.T, mj *unstructured.Unstructured, phase string) {
	t.Helper()
	status, ok := mj.Object["status"].(map[string]any)
	require.Truef(t, ok, ".status is %T (%v), want object", mj.Object["status"], mj.Object["status"])
	assert.Equal(t, phase, status["phase"])
	assert.Equal(t, mj.GetGeneration(), status["observedGeneration"])
	conditions, ok := status["conditions"].([]any)
	require.True(t, ok, "status.conditions missing")
	assert.NotEmpty(t, conditions)
}

func TestStatusIsStructuredObject(t *testing.T) {
	s := startAPIServer(t)
	key := s.create(t, "structured")

	s.reconcile(t, key, 4)

	assertStructuredStatus(t, s.get(t, key), ExecutionStatusRunning)
}

// Objects stored by operator <= 0.1.x keep a string status after the CRD upgrade.
func TestUpgradeFromStringStatus(t *testing.T) {
	s := startAPIServer(t)
	ctx := context.Background()

	crd := &apiextensionsv1.CustomResourceDefinition{}
	crdKey := types.NamespacedName{Name: "managedjobs.jobsmanager.raczylo.com"}
	require.NoError(t, s.client.Get(ctx, crdKey, crd))
	current := crd.Spec.DeepCopy()

	version := &crd.Spec.Versions[0]
	version.Schema.OpenAPIV3Schema.Properties["status"] = apiextensionsv1.JSONSchemaProps{Type: "string"}
	version.AdditionalPrinterColumns = nil
	require.NoError(t, s.client.Update(ctx, crd))

	keys := map[string]types.NamespacedName{}
	require.Eventually(t, func() bool {
		probe := &unstructured.Unstructured{}
		probe.SetGroupVersionKind(jobsmanagerv1beta1.GroupVersion.WithKind("ManagedJob"))
		key := s.create(t, "probe-"+time.Now().Format("150405.000000"))
		require.NoError(t, s.client.Get(ctx, key, probe))
		probe.Object["status"] = ExecutionStatusSucceeded
		if s.client.Status().Update(ctx, probe) != nil {
			return false
		}
		keys["live"] = key
		return true
	}, 30*time.Second, 500*time.Millisecond, "old schema never served")

	keys["deleted"] = s.create(t, "deleted")
	deleted := s.get(t, keys["deleted"])
	deleted.SetFinalizers([]string{FinalizerName})
	require.NoError(t, s.client.Update(ctx, deleted))
	deleted.Object["status"] = ExecutionStatusRunning
	require.NoError(t, s.client.Status().Update(ctx, deleted))

	require.NoError(t, s.client.Get(ctx, crdKey, crd))
	crd.Spec = *current
	require.NoError(t, s.client.Update(ctx, crd))
	require.Eventually(t, func() bool {
		probe := s.get(t, keys["live"])
		probe.Object["status"] = map[string]any{"phase": "bogus"}
		err := s.client.Status().Update(ctx, probe, client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), "status.phase")
	}, 30*time.Second, 500*time.Millisecond, "new schema never served")

	require.Equal(t, ExecutionStatusSucceeded, s.get(t, keys["live"]).Object["status"], "precondition: stored string status")

	var list jobsmanagerv1beta1.ManagedJobList
	require.NoError(t, s.client.List(ctx, &list), "typed list must decode legacy objects")

	s.reconcile(t, keys["live"], 1)
	migrated := s.get(t, keys["live"])
	status, ok := migrated.Object["status"].(map[string]any)
	require.Truef(t, ok, ".status is %T, want object", migrated.Object["status"])
	assert.Equal(t, ExecutionStatusSucceeded, status["phase"], "migration must keep the phase")

	require.NoError(t, s.client.Delete(ctx, s.get(t, keys["deleted"])))
	s.reconcile(t, keys["deleted"], 2)
	gone := &jobsmanagerv1beta1.ManagedJob{}
	assert.True(t, client.IgnoreNotFound(s.client.Get(ctx, keys["deleted"], gone)) == nil)
	assert.Empty(t, gone.Name, "legacy object stuck on finalizer")
}

package controllers

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	jobsmanagerv1beta1 "raczylo.com/jobs-manager-operator/api/v1beta1"
)

func TestAdmissionPolicyRequiresJobCreate(t *testing.T) {
	s := startAPIServer(t)
	ctx := context.Background()

	data, err := os.ReadFile("../config/admission/policy.yaml")
	require.NoError(t, err)
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		obj := &unstructured.Unstructured{}
		decodeErr := decoder.Decode(obj)
		if errors.Is(decodeErr, io.EOF) {
			break
		}
		require.NoError(t, decodeErr)
		require.NoError(t, s.client.Create(ctx, obj))
	}

	bind := func(name string, rule rbacv1.PolicyRule) {
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Rules: []rbacv1.PolicyRule{rule}}
		require.NoError(t, s.client.Create(ctx, role))
		require.NoError(t, s.client.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
			Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: "editor"}},
		}))
	}
	bind("editor", rbacv1.PolicyRule{APIGroups: []string{jobsmanagerv1beta1.GroupVersion.Group}, Resources: []string{"managedjobs"}, Verbs: []string{"create", "get", "update"}})

	user, err := s.env.AddUser(envtest.User{Name: "editor"}, nil)
	require.NoError(t, err)
	editor, err := client.New(user.Config(), client.Options{Scheme: s.client.Scheme()})
	require.NoError(t, err)

	create := func() error {
		mj := oneJobWorkflow("by-editor")
		mj.ObjectMeta = metav1.ObjectMeta{Name: mj.Name, Namespace: mj.Namespace}
		mj.Status = jobsmanagerv1beta1.ManagedJobStatus{}
		return editor.Create(ctx, mj, client.DryRunAll)
	}
	require.Eventually(t, func() bool {
		err := create()
		return apierrors.IsForbidden(err) || apierrors.IsInvalid(err)
	}, 30*time.Second, 500*time.Millisecond, "editor without job create must be denied")

	bind("jobs", rbacv1.PolicyRule{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, Verbs: []string{"create"}})
	assert.Eventually(t, func() bool { return create() == nil }, 30*time.Second, 500*time.Millisecond, "editor with job create must pass")

	// The operator, which may create jobs, keeps working under the policy.
	key := s.create(t, "by-operator")
	s.reconcile(t, key, 4)
	assertStructuredStatus(t, s.get(t, key), ExecutionStatusRunning)
}

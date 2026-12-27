package controllers

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kbatch "k8s.io/api/batch/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

// The manager role grants what a workflow needs, and nothing that it does not use.
func TestManagerRoleIsSufficientAndMinimal(t *testing.T) {
	s := startAPIServer(t)
	ctx := context.Background()

	data, err := os.ReadFile("../config/rbac/role.yaml")
	require.NoError(t, err)
	role := &rbacv1.ClusterRole{}
	require.NoError(t, yaml.Unmarshal(data, role))
	require.NoError(t, s.client.Create(ctx, role))
	require.NoError(t, s.client.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "manager"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: "operator"}},
	}))

	granted := map[string][]string{}
	for _, rule := range role.Rules {
		for _, group := range rule.APIGroups {
			for _, resource := range rule.Resources {
				granted[group+"/"+resource] = rule.Verbs
			}
		}
	}
	assert.Equal(t, map[string][]string{
		"/events":                             {"create", "patch"},
		"events.k8s.io/events":                {"create", "patch"},
		"batch/jobs":                          {"create", "delete", "get", "list", "watch"},
		"jobsmanager.raczylo.com/managedjobs": {"get", "list", "update", "watch"},
		"jobsmanager.raczylo.com/managedjobs/finalizers": {"update"},
		"jobsmanager.raczylo.com/managedjobs/status":     {"get", "update"},
	}, granted)

	user, err := s.env.AddUser(envtest.User{Name: "operator"}, nil)
	require.NoError(t, err)
	restricted, err := client.New(user.Config(), client.Options{Scheme: s.client.Scheme()})
	require.NoError(t, err)

	admin := s.client
	s.reconciler.Client = restricted
	key := s.create(t, "rbac")
	s.reconcile(t, key, 4)
	assertStructuredStatus(t, s.get(t, key), ExecutionStatusRunning)
	require.NoError(t, admin.Get(ctx, types.NamespacedName{Name: "rbac-g1-j1", Namespace: "default"}, &kbatch.Job{}))

	require.NoError(t, admin.Delete(ctx, s.get(t, key)))
	s.reconcile(t, key, 2)
}

// The chart carries a hand-written copy of the generated manager role.
func TestChartManagerRoleMatchesGeneratedRole(t *testing.T) {
	rules := func(path string) []rbacv1.PolicyRule {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		_, body, found := strings.Cut(string(data), "\nrules:\n")
		require.True(t, found, path)
		body, _, _ = strings.Cut(body, "\n---")
		role := rbacv1.ClusterRole{}
		require.NoError(t, yaml.Unmarshal([]byte("rules:\n"+body), &role))
		return role.Rules
	}

	assert.Equal(t, rules("../config/rbac/role.yaml"), rules("../charts/jobs-manager-operator/templates/manager-rbac.yaml"))
}

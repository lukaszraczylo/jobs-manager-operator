package controllers

import (
	"context"
	"strings"
	"sync"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	jobsmanagerv1beta1 "raczylo.com/jobs-manager-operator/api/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
)

func jobNameGenerator(name ...string) string {
	// join name parts with "-" and convert to lowercase
	return strings.ToLower(strings.Join(name, "-"))
}

// duplicateJobName returns a Job name that two definitions generate, or "".
func (cp *connPackage) duplicateJobName() string {
	seen := map[string]bool{}
	for _, group := range cp.mj.Spec.Groups {
		for _, job := range group.Jobs {
			name := jobNameGenerator(cp.mj.Name, group.Name, job.Name)
			if seen[name] {
				return name
			}
			seen[name] = true
		}
	}
	return ""
}

func (cp *connPackage) allJobsSucceeded() bool {
	for _, group := range cp.mj.Spec.Groups {
		for _, job := range group.Jobs {
			if job.Status != ExecutionStatusSucceeded {
				return false
			}
		}
	}
	return true
}

type connPackage struct {
	ctx context.Context
	r   *ManagedJobReconciler
	mj  *jobsmanagerv1beta1.ManagedJob
	// jobDepMap maps job names to dependencies that reference them (for O(1) lookup)
	jobDepMap map[string][]*jobsmanagerv1beta1.ManagedJobDependencies
	// groupDepMap maps group names to dependencies that reference them (for O(1) lookup)
	groupDepMap map[string][]*jobsmanagerv1beta1.ManagedJobDependencies
	req         ctrl.Request
	logger      logr.Logger
	mtx         sync.Mutex
}

// buildDependencyMaps constructs lookup maps for efficient dependency status updates.
// This converts O(n*m) lookups to O(1) by mapping job/group names to their dependents.
func (cp *connPackage) buildDependencyMaps() {
	cp.jobDepMap = make(map[string][]*jobsmanagerv1beta1.ManagedJobDependencies)
	cp.groupDepMap = make(map[string][]*jobsmanagerv1beta1.ManagedJobDependencies)

	for _, group := range cp.mj.Spec.Groups {
		// Map group dependencies
		for _, dep := range group.Dependencies {
			cp.groupDepMap[dep.Name] = append(cp.groupDepMap[dep.Name], dep)
		}
		// Map job dependencies
		for _, job := range group.Jobs {
			for _, dep := range job.Dependencies {
				cp.jobDepMap[dep.Name] = append(cp.jobDepMap[dep.Name], dep)
			}
		}
	}
}

func (cp *connPackage) ownerReference() metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: jobsmanagerv1beta1.GroupVersion.String(),
		Kind:       "ManagedJob",
		Name:       cp.mj.Name,
		UID:        cp.mj.UID,
		Controller: new(true),
	}
}

func (cp *connPackage) updateCRDStatusDirectly() error {
	cp.mtx.Lock()
	defer cp.mtx.Unlock()

	// Update decodes the server response into cp.mj. A cached Get could return an older object.
	if err := cp.r.Update(cp.ctx, cp.mj); err != nil {
		cp.logger.Error(err, "Unable to update ManagedJob status directly")
		return err
	}

	return nil
}

// getImagePullPolicy returns the specified pull policy or IfNotPresent as default
func getImagePullPolicy(policy string) corev1.PullPolicy {
	if policy == "" {
		return corev1.PullIfNotPresent
	}
	return corev1.PullPolicy(policy)
}

// getRestartPolicy returns the specified policy or OnFailure as default.
// The CRD has no default, which would override the spec-level policy on every job.
func getRestartPolicy(policy string) corev1.RestartPolicy {
	if policy == "" {
		return corev1.RestartPolicyOnFailure
	}
	return corev1.RestartPolicy(policy)
}

// getResources returns the resource requirements or empty requirements if nil
func getResources(resources *corev1.ResourceRequirements) corev1.ResourceRequirements {
	if resources == nil {
		return corev1.ResourceRequirements{}
	}
	return *resources
}

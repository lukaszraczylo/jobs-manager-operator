/*
Copyright 2023.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"fmt"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"slices"
	"time"

	"github.com/lukaszraczylo/pandati"
	kbatch "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/recorder"

	jobsmanagerv1beta1 "raczylo.com/jobs-manager-operator/api/v1beta1"
)

const (
	// RequeueDelay is the time to wait before requeuing when jobs are running
	RequeueDelay = 30 * time.Second

	// eventAction is the events.k8s.io action recorded for controller events.
	// The controller reports state transitions, so the reason already names
	// what happened and the action stays generic.
	eventAction = "Reconcile"
)

// ManagedJobReconciler reconciles a ManagedJob object
type ManagedJobReconciler struct {
	// APIReader reads objects that the cache does not hold. Client is the fallback.
	APIReader client.Reader
	client.Client
	Scheme   *runtime.Scheme
	Recorder recorder.EventRecorder
}

//+kubebuilder:rbac:groups=jobsmanager.raczylo.com,resources=managedjobs,verbs=get;list;watch;update
//+kubebuilder:rbac:groups=jobsmanager.raczylo.com,resources=managedjobs/status,verbs=get;update
//+kubebuilder:rbac:groups=jobsmanager.raczylo.com,resources=managedjobs/finalizers,verbs=update
//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile ensures ManagedJob workflows progress toward completion.
// It orchestrates job execution respecting dependencies, manages retries,
// and tracks overall workflow status.
func (r *ManagedJobReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("managedJob", req.NamespacedName)

	var managedJob jobsmanagerv1beta1.ManagedJob
	if err := r.Get(ctx, req.NamespacedName, &managedJob); err != nil {
		if apierrors.IsNotFound(err) {
			// A hand-removed finalizer skips handleDeletion.
			forgetMetrics(req.Namespace, req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	cp := &connPackage{
		r:      r,
		ctx:    ctx,
		req:    req,
		logger: logger,
		mj:     &managedJob,
	}

	// A status without observedGeneration is new, or a legacy string. The latter
	// must be rewritten before any other write, or the API server rejects the object.
	if managedJob.Status.ObservedGeneration == 0 {
		phase := managedJob.Status.Phase
		// The status enum rejects any other legacy value.
		if !slices.Contains(statusPhases, phase) {
			phase = ExecutionStatusPending
		}
		if err := cp.writeStatus(phase); err != nil {
			return ctrl.Result{}, fmt.Errorf("initialise status: %w", err)
		}
	}

	// Handle deletion with finalizer
	if !managedJob.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, cp)
	}

	// Add finalizer if not present
	if !controllerutil.ContainsFinalizer(&managedJob, FinalizerName) {
		controllerutil.AddFinalizer(&managedJob, FinalizerName)
		if err := r.Update(ctx, &managedJob); err != nil {
			logger.Error(err, "Failed to add finalizer")
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	if expansionTooLarge(cp.mj) {
		if cp.mj.Status.Phase != ExecutionStatusFailed {
			r.Recorder.Eventf(cp.mj, nil, corev1.EventTypeWarning, "TooLarge", eventAction, "Workflow expands beyond %d bytes", maxExpandedBytes)
		}
		if err := cp.writeStatus(ExecutionStatusFailed); err != nil {
			return ctrl.Result{}, fmt.Errorf("update status: %w", err)
		}
		return ctrl.Result{}, nil
	}

	// A finished workflow keeps its result, also if an older release accepted it.
	finished := cp.mj.Status.Phase == ExecutionStatusSucceeded && cp.allJobsSucceeded()
	if name := cp.duplicateJobName(); name != "" && !finished {
		return ctrl.Result{}, r.rejectDuplicate(cp, name)
	}

	originalMainJobDefinition := cp.mj.DeepCopy()
	cp.generateDependencyTree()
	cp.buildDependencyMaps() // Build lookup maps for O(1) dependency updates
	_, theSame, _ := pandati.CompareStructsReplaced(originalMainJobDefinition, cp.mj)
	if !theSame {
		if err := cp.updateCRDStatusDirectly(); err != nil {
			return ctrl.Result{}, fmt.Errorf("persist dependencies: %w", err)
		}
		return ctrl.Result{}, nil
	}
	originalMainJobDefinition = cp.mj.DeepCopy()

	cp.checkRunningJobsStatus()
	cp.runPendingJobs()

	_, theSame, _ = pandati.CompareStructsReplaced(originalMainJobDefinition, cp.mj)
	if !theSame {
		if err := cp.updateCRDStatusDirectly(); err != nil {
			logger.Error(err, "Failed to update CRD status after job processing")
		}
	}

	if err := cp.checkOverallStatus(); err != nil {
		return ctrl.Result{}, fmt.Errorf("update status: %w", err)
	}

	// If workflow is still running, requeue after a delay to check status
	if cp.mj.Status.Phase == ExecutionStatusRunning {
		return ctrl.Result{RequeueAfter: RequeueDelay}, nil
	}

	return ctrl.Result{}, nil
}

// rejectDuplicate fails the workflow and records the Jobs that already run, without starting one.
func (r *ManagedJobReconciler) rejectDuplicate(cp *connPackage, name string) error {
	before := cp.mj.DeepCopy()
	cp.checkRunningJobsStatus()
	if !equality.Semantic.DeepEqual(before.Spec, cp.mj.Spec) {
		if err := cp.updateCRDStatusDirectly(); err != nil {
			return fmt.Errorf("persist job states: %w", err)
		}
	}
	if cp.mj.Status.Phase != ExecutionStatusFailed {
		r.Recorder.Eventf(cp.mj, nil, corev1.EventTypeWarning, "DuplicateJobName", eventAction, "More than one job generates the name %s", name)
	}
	if err := cp.writeStatus(ExecutionStatusFailed); err != nil {
		return fmt.Errorf("update status: %w", err)
	}
	return nil
}

// handleDeletion cleans up child jobs before removing the finalizer
func (r *ManagedJobReconciler) handleDeletion(ctx context.Context, cp *connPackage) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(cp.mj, FinalizerName) {
		return ctrl.Result{}, nil
	}

	cp.logger.Info("Cleaning up child jobs before deletion")

	// Delete all child jobs
	if err := r.deleteChildJobs(ctx, cp); err != nil {
		cp.logger.Error(err, "Failed to delete child jobs")
		return ctrl.Result{}, err
	}

	forgetMetrics(cp.mj.Namespace, cp.mj.Name)

	// Remove finalizer
	controllerutil.RemoveFinalizer(cp.mj, FinalizerName)
	if err := r.Update(ctx, cp.mj); err != nil {
		cp.logger.Error(err, "Failed to remove finalizer")
		return ctrl.Result{}, err
	}

	cp.logger.Info("Successfully cleaned up ManagedJob")
	return ctrl.Result{}, nil
}

// deleteChildJobs removes all jobs owned by this ManagedJob
func (r *ManagedJobReconciler) deleteChildJobs(ctx context.Context, cp *connPackage) error {
	var childJobs kbatch.JobList
	labelSelector := labels.SelectorFromSet(labels.Set{
		LabelWorkflowName: cp.mj.Name,
	})
	listOptions := &client.ListOptions{
		LabelSelector: labelSelector,
		Namespace:     cp.mj.Namespace,
	}

	if err := r.List(ctx, &childJobs, listOptions); err != nil {
		return err
	}

	for i := range childJobs.Items {
		job := &childJobs.Items[i]
		if !metav1.IsControlledBy(job, cp.mj) {
			continue
		}
		if err := r.Delete(ctx, job, client.PropagationPolicy("Background")); err != nil {
			cp.logger.Error(err, "Failed to delete child job", "job", job.Name)
			// Continue trying to delete other jobs
		} else {
			cp.logger.Info("Deleted child job", "job", job.Name)
		}
	}

	return nil
}

// statusPhases are the values that the status enum accepts.
var statusPhases = []string{
	ExecutionStatusPending, ExecutionStatusRunning, ExecutionStatusSucceeded,
	ExecutionStatusFailed, ExecutionStatusAborted,
}

// CacheOptions limits the Job informer to the Jobs of workflows.
func CacheOptions() cache.Options {
	// Exists needs no values, so the requirement cannot fail.
	workflowJobs, _ := labels.NewRequirement(LabelWorkflowName, selection.Exists, nil)
	return cache.Options{ByObject: map[client.Object]cache.ByObject{
		&kbatch.Job{}: {Label: labels.NewSelector().Add(*workflowJobs)},
	}}
}

// SetupWithManager sets up the controller with the Manager.
func (r *ManagedJobReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&jobsmanagerv1beta1.ManagedJob{}).
		Owns(&kbatch.Job{}).
		Complete(r)
}

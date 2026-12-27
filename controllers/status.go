package controllers

import (
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Condition types reported on a ManagedJob
const (
	ConditionReady       = "Ready"
	ConditionProgressing = "Progressing"
)

var phaseReasons = map[string]string{
	ExecutionStatusPending:   "Pending",
	ExecutionStatusRunning:   "Running",
	ExecutionStatusSucceeded: "Succeeded",
	ExecutionStatusFailed:    "Failed",
	ExecutionStatusAborted:   "Aborted",
}

// writeStatus records phase through the status subresource, skipping no-op writes.
func (cp *connPackage) writeStatus(phase string) error {
	previous := cp.mj.Status.DeepCopy()

	cp.mj.Status.Phase = phase
	cp.mj.Status.ObservedGeneration = cp.mj.Generation
	for conditionType, active := range map[string]bool{
		ConditionReady:       phase == ExecutionStatusSucceeded,
		ConditionProgressing: phase == ExecutionStatusRunning,
	} {
		status := metav1.ConditionFalse
		if active {
			status = metav1.ConditionTrue
		}
		meta.SetStatusCondition(&cp.mj.Status.Conditions, metav1.Condition{
			Type:               conditionType,
			Status:             status,
			Reason:             phaseReasons[phase],
			Message:            fmt.Sprintf("Workflow is %s", phase),
			ObservedGeneration: cp.mj.Generation,
		})
	}

	if equality.Semantic.DeepEqual(previous, &cp.mj.Status) {
		return nil
	}
	return cp.r.Status().Update(cp.ctx, cp.mj)
}

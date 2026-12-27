package controllers

import (
	"encoding/json"

	jobsmanagerv1beta1 "raczylo.com/jobs-manager-operator/api/v1beta1"
)

const (
	// maxExpandedBytes is the etcd object limit: a larger expansion can never be stored.
	maxExpandedBytes = 3 << 19 // 1.5 MiB
	// dependencyBytes is the JSON size of {"name":"","status":"pending"}.
	dependencyBytes = 28
)

// expansionTooLarge computes a lower bound of the object that dependency and
// parameter expansion would produce. It stops at the limit, before the expansion.
func expansionTooLarge(mj *jobsmanagerv1beta1.ManagedJob) bool {
	var cp connPackage
	total, groupNames := 0, 0
	for i, group := range mj.Spec.Groups {
		if !group.Parallel {
			total += i*dependencyBytes + groupNames
		}
		groupNames += len(group.Name)

		jobNames := 0
		for n, job := range group.Jobs {
			compiled, err := json.Marshal(cp.compileParameters(mj.Spec.Params, group.Params, job.Params))
			if err != nil {
				return true
			}
			total += len(compiled)
			if !job.Parallel {
				total += n*(dependencyBytes+len(mj.Name)+len(group.Name)+2) + jobNames
			}
			jobNames += len(job.Name)
			if total > maxExpandedBytes {
				return true
			}
		}
	}
	return total > maxExpandedBytes
}

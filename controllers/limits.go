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
// parameter expansion would produce, without allocating it.
func expansionTooLarge(mj *jobsmanagerv1beta1.ManagedJob) bool {
	total, groupNames := 0, 0
	specParams := appendedBytes(mj.Spec.Params)
	for i, group := range mj.Spec.Groups {
		if !group.Parallel {
			total += i*dependencyBytes + groupNames
		}
		groupNames += len(group.Name)

		inherited := specParams + appendedBytes(group.Params)
		jobNames := 0
		for n, job := range group.Jobs {
			total += inherited + appendedBytes(job.Params)
			generated := len(mj.Name) + len(group.Name) + 2
			if !job.Parallel {
				total += n*(dependencyBytes+generated) + jobNames
			}
			jobNames += len(job.Name)
			if total > maxExpandedBytes {
				return true
			}
		}
	}
	return total > maxExpandedBytes
}

// appendedBytes sizes the list parameters, which every level appends to each job.
func appendedBytes(p jobsmanagerv1beta1.ManagedJobParameters) int {
	size := 0
	for _, list := range []any{p.FromEnv, p.Env, p.Volumes, p.VolumeMounts, p.ImagePullSecrets} {
		data, err := json.Marshal(list)
		if err != nil || string(data) == "null" {
			continue
		}
		size += len(data) - len("[]")
	}
	return size
}

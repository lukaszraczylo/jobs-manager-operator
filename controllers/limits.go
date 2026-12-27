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
	specReplaced := replacedBytes(mj.Spec.Params)
	for i, group := range mj.Spec.Groups {
		if !group.Parallel {
			total += i*dependencyBytes + groupNames
		}
		groupNames += len(group.Name)

		groupParams := appendedBytes(group.Params)
		groupReplaced := replacedBytes(group.Params).over(specReplaced)
		jobNames := 0
		for n, job := range group.Jobs {
			total += specParams + groupParams + appendedBytes(job.Params) + replacedBytes(job.Params).over(groupReplaced).total()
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

// replacedSizes holds the size of each parameter that a lower level replaces.
type replacedSizes [6]int

func replacedBytes(p jobsmanagerv1beta1.ManagedJobParameters) replacedSizes {
	sizes := replacedSizes{len(p.ServiceAccount), len(p.RestartPolicy), len(p.ImagePullPolicy)}
	for i, value := range map[int]any{3: p.Labels, 4: p.Annotations, 5: p.Resources} {
		data, err := json.Marshal(value)
		if err == nil && string(data) != "null" {
			sizes[i] = len(data)
		}
	}
	return sizes
}

// over returns the sizes that a job inherits: its own where set, else the parent's.
func (s replacedSizes) over(parent replacedSizes) replacedSizes {
	for i := range s {
		if s[i] == 0 {
			s[i] = parent[i]
		}
	}
	return s
}

func (s replacedSizes) total() int {
	sum := 0
	for _, size := range s {
		sum += size
	}
	return sum
}

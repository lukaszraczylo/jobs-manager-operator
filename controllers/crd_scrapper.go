package controllers

import (
	"maps"

	"github.com/lukaszraczylo/pandati"
	kbatch "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	jobsmanagerv1beta1 "raczylo.com/jobs-manager-operator/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// jobPageSize bounds one page: annotations can make each Job's metadata 256 KiB.
const jobPageSize = 100

func (cp *connPackage) compileParameters(params ...jobsmanagerv1beta1.ManagedJobParameters) jobsmanagerv1beta1.ManagedJobParameters {
	cparams := jobsmanagerv1beta1.ManagedJobParameters{}
	for _, params := range params {
		if !pandati.IsZero(params) {
			if params.FromEnv != nil {
				cparams.FromEnv = append(cparams.FromEnv, params.FromEnv...)
			}
			if params.Env != nil {
				cparams.Env = append(cparams.Env, params.Env...)
			}
			if params.Volumes != nil {
				cparams.Volumes = append(cparams.Volumes, params.Volumes...)
			}
			if params.VolumeMounts != nil {
				cparams.VolumeMounts = append(cparams.VolumeMounts, params.VolumeMounts...)
			}
			if params.ServiceAccount != "" {
				cparams.ServiceAccount = params.ServiceAccount
			}
			if params.RestartPolicy != "" {
				cparams.RestartPolicy = params.RestartPolicy
			}
			if params.ImagePullSecrets != nil {
				cparams.ImagePullSecrets = append(cparams.ImagePullSecrets, params.ImagePullSecrets...)
			}
			if params.ImagePullPolicy != "" {
				cparams.ImagePullPolicy = params.ImagePullPolicy
			}
			if params.Labels != nil {
				cparams.Labels = params.Labels
			}
			if params.Annotations != nil {
				cparams.Annotations = params.Annotations
			}
			if params.Resources != nil {
				cparams.Resources = params.Resources
			}
		}
	}
	// Copy only the winners, so that an overridden map costs nothing.
	cparams.Labels = maps.Clone(cparams.Labels)
	cparams.Annotations = maps.Clone(cparams.Annotations)
	return cparams
}

// updateDependentJobs updates the status of all dependencies that reference the completed job.
// Uses the pre-built jobDepMap for O(1) lookup instead of iterating through all jobs.
func (cp *connPackage) updateDependentJobs(completedJob string, jobStatus string) {
	if deps, exists := cp.jobDepMap[completedJob]; exists {
		for _, dep := range deps {
			if dep.Status != jobStatus {
				dep.Status = jobStatus
			}
		}
	}
}

// updateDependentGroups updates the status of all dependencies that reference the completed group.
// Uses the pre-built groupDepMap for O(1) lookup instead of iterating through all groups.
func (cp *connPackage) updateDependentGroups(completedGroup string, jobStatus string) {
	if deps, exists := cp.groupDepMap[completedGroup]; exists {
		for _, dep := range deps {
			if dep.Status != jobStatus {
				dep.Status = jobStatus
			}
		}
	}
}

func (cp *connPackage) checkRunningJobsStatus() {
	var childJobs kbatch.JobList
	labelSelector := labels.SelectorFromSet(labels.Set{
		LabelWorkflowName: cp.mj.Name,
	})
	listOptions := &client.ListOptions{LabelSelector: labelSelector, Namespace: cp.mj.Namespace}
	err := cp.r.List(cp.ctx, &childJobs, listOptions)
	if err != nil {
		cp.logger.Error(err, "Unable to list child jobs")
		return
	}

	type definition struct {
		job   *jobsmanagerv1beta1.ManagedJobDefinition
		group string
	}
	definitions := make(map[string][]definition) // names can collide across groups
	for _, group := range cp.mj.Spec.Groups {
		for _, job := range group.Jobs {
			name := jobNameGenerator(cp.mj.Name, group.Name, job.Name)
			definitions[name] = append(definitions[name], definition{job: job, group: group.Name})
		}
	}

	activeJobCount := 0
	owned := map[string]bool{}
	for _, childJob := range childJobs.Items {
		if !metav1.IsControlledBy(&childJob, cp.mj) {
			continue
		}
		owned[childJob.Name] = true
		if childJob.Status.Active > 0 {
			activeJobCount++
		}
		for _, found := range definitions[childJob.Name] {
			job := found.job
			// Under a shared name, a job that never started does not own the Job.
			if job.Status == ExecutionStatusPending && len(definitions[childJob.Name]) > 1 {
				continue
			}
			if state := jobState(childJob.Status); state != "" && state != job.Status {
				cp.recordTransition(childJob.Name, job.Status, state, found.group)
				job.Status = state
			}
		}
		if found := definitions[childJob.Name]; len(found) > 0 {
			cp.updateDependentJobs(childJob.Name, found[len(found)-1].job.Status)
		}
	}
	SetActiveJobs(cp.mj.Namespace, cp.mj.Name, float64(activeJobCount))

	cp.failLostJobs(owned)
}

// failLostJobs fails each running job whose Job is gone. A new Job would run the
// work twice, which retries does not allow.
func (cp *connPackage) failLostJobs(cached map[string]bool) {
	var held map[string]bool
	for _, group := range cp.mj.Spec.Groups {
		for _, job := range group.Jobs {
			name := jobNameGenerator(cp.mj.Name, group.Name, job.Name)
			if job.Status != ExecutionStatusRunning || cached[name] {
				continue
			}
			// One uncached list serves every missing job: the cache can be late.
			if held == nil {
				var err error
				if held, err = cp.uncachedJobNames(); err != nil {
					cp.logger.Error(err, "Unable to confirm lost jobs")
					return
				}
			}
			if held[name] {
				continue
			}
			cp.recordTransition(name, job.Status, ExecutionStatusFailed, group.Name)
			job.Status = ExecutionStatusFailed
			cp.failDependents(group, job)
		}
	}
}

// uncachedJobNames lists the Jobs that this workflow owns, also those without its labels.
// Metadata in pages bounds the memory that a large namespace costs.
func (cp *connPackage) uncachedJobNames() (map[string]bool, error) {
	var jobs metav1.PartialObjectMetadataList
	jobs.SetGroupVersionKind(kbatch.SchemeGroupVersion.WithKind("JobList"))
	names := map[string]bool{}
	for {
		page := []client.ListOption{client.InNamespace(cp.mj.Namespace), client.Limit(jobPageSize), client.Continue(jobs.Continue)}
		if err := cp.uncachedReader().List(cp.ctx, &jobs, page...); err != nil {
			return nil, err
		}
		for i := range jobs.Items {
			if metav1.IsControlledBy(&jobs.Items[i], cp.mj) {
				names[jobs.Items[i].Name] = true
			}
		}
		if jobs.Continue == "" {
			return names, nil
		}
	}
}

// jobState derives the status from the Job alone, so that a retried Job cannot flip it.
func jobState(status kbatch.JobStatus) string {
	if status.Succeeded > 0 {
		return ExecutionStatusSucceeded
	}
	for _, condition := range status.Conditions {
		if condition.Type == kbatch.JobFailed && condition.Status == corev1.ConditionTrue {
			return ExecutionStatusFailed
		}
	}
	// A failed pod without the Failed condition waits for a retry.
	if status.Active > 0 || status.Failed > 0 {
		return ExecutionStatusRunning
	}
	return ""
}

func (cp *connPackage) recordTransition(name, previous, state, group string) {
	eventType, reason, verb := corev1.EventTypeNormal, "Running", "running"
	switch state {
	case ExecutionStatusSucceeded:
		reason, verb = "Completed", "completed"
		RecordJobSucceeded(cp.mj.Namespace, cp.mj.Name, group)
	case ExecutionStatusFailed:
		eventType, reason, verb = corev1.EventTypeWarning, "Failed", "failed"
		RecordJobFailed(cp.mj.Namespace, cp.mj.Name, group)
	}
	cp.r.Recorder.Eventf(cp.mj, nil, eventType, reason, eventAction, "Job %s %s [prev: %s]", name, verb, previous)
}

func (cp *connPackage) runPendingJobs() {
	for _, group := range cp.mj.Spec.Groups {
		runGroup := false

		groupJobsCompleted := 0
		for _, job := range group.Jobs {
			if job.Status == ExecutionStatusSucceeded {
				groupJobsCompleted++
			}
		}
		if groupJobsCompleted == len(group.Jobs) {
			group.Status = ExecutionStatusSucceeded
			cp.updateDependentGroups(group.Name, group.Status)
			continue
		}

		approvedStatuses := []string{ExecutionStatusSucceeded, ExecutionStatusFailed, ExecutionStatusAborted}
		if pandati.ExistsInSlice(approvedStatuses, group.Status) {
			cp.updateDependentGroups(group.Name, group.Status)
		}

		if cp.failStalledGroup(group) {
			continue
		}

		approvedStatuses = []string{ExecutionStatusPending, ExecutionStatusRunning}
		if pandati.ExistsInSlice(approvedStatuses, group.Status) {
			if len(group.Dependencies) > 0 {
				groupsCompleted := 0
				for _, groupDep := range group.Dependencies {
					if groupDep.Status == ExecutionStatusSucceeded {
						groupsCompleted++
					}
					if groupDep.Status == ExecutionStatusFailed {
						group.Status = ExecutionStatusAborted
						cp.updateDependentGroups(group.Name, ExecutionStatusFailed)
						break // once is enough, and each call visits every dependency
					}
				}
				if groupsCompleted == len(group.Dependencies) {
					runGroup = true
				}
			} else {
				runGroup = true
			}

			if !runGroup {
				continue // not running the group as dependencies were not met
			} else {
				group.Status = ExecutionStatusRunning
				cp.updateDependentGroups(group.Name, ExecutionStatusRunning)

				for _, job := range group.Jobs {
					runJob := false
					if job.Status == ExecutionStatusPending {
						if len(job.Dependencies) > 0 {
							jobsCompleted := 0
							for _, jobDep := range job.Dependencies {
								if jobDep.Status == ExecutionStatusSucceeded {
									jobsCompleted++
								}
								if jobDep.Status == ExecutionStatusFailed {
									job.Status = ExecutionStatusAborted
									cp.failDependents(group, job)
									break
								}
							}
							if jobsCompleted == len(job.Dependencies) {
								runJob = true
							}
						} else {
							runJob = true
						}
					}

					if !runJob {
						continue // job is not ready as dependencies were not met
					} else {
						approvedStatuses = []string{ExecutionStatusRunning, ExecutionStatusFailed, ExecutionStatusAborted}
						if !pandati.ExistsInSlice(approvedStatuses, job.Status) {
							err := cp.executeJob(job, group)
							if err != nil {
								cp.logger.Error(err, "Unable to execute job", "job", job.Name, "group", group.Name)
								if !apierrors.IsAlreadyExists(err) || cp.isForeignJob(jobNameGenerator(cp.mj.Name, group.Name, job.Name)) {
									job.Status = ExecutionStatusFailed
									group.Status = ExecutionStatusFailed
									cp.failDependents(group, job)
									cp.updateDependentGroups(group.Name, ExecutionStatusFailed)
									cp.r.Recorder.Eventf(cp.mj, nil, corev1.EventTypeWarning, "Failed", eventAction, "Job %q from group %q failed", job.Name, group.Name)
								}
								return
							}
							job.Status = ExecutionStatusRunning
							cp.updateDependentJobs(job.Name, ExecutionStatusRunning)
							cp.r.Recorder.Eventf(cp.mj, nil, corev1.EventTypeNormal, "Running", eventAction, "Job %q from group %q running", job.Name, group.Name)
						}
					}
				}
			}
		}
	}
}

// isForeignJob reports whether another owner holds the job name.
func (cp *connPackage) isForeignJob(name string) bool {
	var existing kbatch.Job
	if err := cp.uncachedReader().Get(cp.ctx, client.ObjectKey{Namespace: cp.mj.Namespace, Name: name}, &existing); err != nil {
		return false
	}
	return !metav1.IsControlledBy(&existing, cp.mj)
}

func (cp *connPackage) uncachedReader() client.Reader {
	if cp.r.APIReader != nil {
		return cp.r.APIReader
	}
	return cp.r.Client
}

// failDependents reports a failed job under both names that a dependency can use.
func (cp *connPackage) failDependents(group *jobsmanagerv1beta1.ManagedJobGroup, job *jobsmanagerv1beta1.ManagedJobDefinition) {
	cp.updateDependentJobs(job.Name, ExecutionStatusFailed)
	cp.updateDependentJobs(jobNameGenerator(cp.mj.Name, group.Name, job.Name), ExecutionStatusFailed)
}

// failStalledGroup fails a group that has a failed job and nothing left that can run.
func (cp *connPackage) failStalledGroup(group *jobsmanagerv1beta1.ManagedJobGroup) bool {
	failed := false
	for _, job := range group.Jobs {
		switch job.Status {
		case ExecutionStatusRunning:
			return false
		case ExecutionStatusFailed, ExecutionStatusAborted:
			failed = true
		case ExecutionStatusPending:
			if dependenciesSucceeded(job) {
				return false
			}
		}
	}
	if !failed {
		return false
	}

	for _, job := range group.Jobs {
		if job.Status == ExecutionStatusPending {
			job.Status = ExecutionStatusAborted
			cp.failDependents(group, job)
		}
	}
	group.Status = ExecutionStatusFailed
	cp.updateDependentGroups(group.Name, ExecutionStatusFailed)
	return true
}

func dependenciesSucceeded(job *jobsmanagerv1beta1.ManagedJobDefinition) bool {
	for _, dependency := range job.Dependencies {
		if dependency.Status != ExecutionStatusSucceeded {
			return false
		}
	}
	return true
}

func (cp *connPackage) executeJob(j *jobsmanagerv1beta1.ManagedJobDefinition, g *jobsmanagerv1beta1.ManagedJobGroup) (err error) {
	generatedJobName := jobNameGenerator(cp.mj.Name, g.Name, j.Name)
	convertRetries := func(retries int) *int32 {
		// Ensure retries is within int32 bounds (max reasonable value for k8s backoff limit)
		if retries < 0 || retries > 100 {
			retries = 1 // default to 1 for invalid values
		}
		retries32 := int32(retries) // #nosec G115 - bounds checked above
		return &retries32
	}

	// The operator labels win: the cache and the status read select Jobs by them.
	labels := map[string]string{}
	maps.Copy(labels, j.CompiledParams.Labels)
	maps.Copy(labels, map[string]string{
		LabelWorkflowName: cp.mj.Name,
		LabelGroupName:    g.Name,
		LabelJobName:      generatedJobName,
		LabelJobID:        j.Name,
	})

	annotations := map[string]string{}

	for k, v := range j.CompiledParams.Annotations {
		annotations[k] = v
	}

	k8sJob := kbatch.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      generatedJobName,
			Namespace: cp.mj.Namespace,
		},
		Spec: kbatch.JobSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Name:        generatedJobName,
					Namespace:   cp.mj.Namespace,
					Labels:      labels,
					Annotations: annotations,
				},
				Spec: corev1.PodSpec{
					Volumes:            j.CompiledParams.Volumes,
					ImagePullSecrets:   j.CompiledParams.ImagePullSecrets,
					ServiceAccountName: j.CompiledParams.ServiceAccount,
					Containers: []corev1.Container{
						{
							Name:            generatedJobName,
							Image:           j.Image,
							Args:            j.Args,
							ImagePullPolicy: getImagePullPolicy(j.CompiledParams.ImagePullPolicy),
							EnvFrom:         j.CompiledParams.FromEnv,
							Env:             j.CompiledParams.Env,
							VolumeMounts:    j.CompiledParams.VolumeMounts,
							Resources:       getResources(j.CompiledParams.Resources),
						},
					},
					RestartPolicy: getRestartPolicy(j.CompiledParams.RestartPolicy),
				},
			},
			BackoffLimit: convertRetries(cp.mj.Spec.Retries),
		},
	}

	k8sJob.SetOwnerReferences([]metav1.OwnerReference{cp.ownerReference()})

	err = cp.r.Create(cp.ctx, &k8sJob)
	if err != nil || pandati.IsZero(k8sJob) {
		return err
	}

	cp.r.Recorder.Eventf(cp.mj, nil, corev1.EventTypeNormal, "Created", eventAction, "Created job %s", k8sJob.Name)
	RecordJobCreated(cp.mj.Namespace, cp.mj.Name, g.Name)
	return nil
}

func (cp *connPackage) checkOverallStatus() error {
	groupsCompleted := 0
	failedGroup := ""
	negativeStatuses := []string{ExecutionStatusFailed, ExecutionStatusAborted}
	for _, group := range cp.mj.Spec.Groups {
		if group.Status == ExecutionStatusSucceeded {
			groupsCompleted++
		} else if failedGroup == "" && pandati.ExistsInSlice(negativeStatuses, group.Status) {
			failedGroup = group.Name
		}
	}

	phase := ExecutionStatusRunning
	switch {
	case failedGroup != "":
		phase = ExecutionStatusFailed
		if cp.mj.Status.Phase != phase {
			cp.r.Recorder.Eventf(cp.mj, nil, corev1.EventTypeWarning, "Failure", eventAction, "Run failed in group %q", failedGroup)
		}
	case groupsCompleted == len(cp.mj.Spec.Groups):
		phase = ExecutionStatusSucceeded
		if cp.mj.Status.Phase != phase {
			cp.r.Recorder.Eventf(cp.mj, nil, corev1.EventTypeNormal, "Success", eventAction, "Run completed successfully")
		}
	}
	return cp.writeStatus(phase)
}

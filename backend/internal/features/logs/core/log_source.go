package logs_core

import (
	"regexp"
	"strings"
)

// A log's source is what Volume & noise counts by and a sampling rule's
// service names: its service_name or, for a log without one (most container
// logs), its pod's workload as "k8s_workload=<name>", or NoServiceSource.
// The last two are written so that a Site from before v1.3.11, which compares
// a rule's service with service_name only, matches nothing and keeps the logs.
const (
	// SourceField is a log's source, for grouped counts only
	// (GroupWindowsRequestDTO).
	SourceField = "obzly_log_source"
	// NoServiceSource: neither a service_name nor a pod name.
	NoServiceSource = "(no service)"

	// WorkloadSourcePrefix comes before the workload's name.
	WorkloadSourcePrefix = WorkloadField + "="
)

var (
	generatedNamePart  = regexp.MustCompile(GeneratedNamePartPattern)
	statefulSetOrdinal = regexp.MustCompile(StatefulSetOrdinalPattern)
)

// SourceWithoutService is the source of a log of pod ("" for none) that has
// no service_name.
func SourceWithoutService(pod string) string {
	if pod == "" {
		return NoServiceSource
	}
	return WorkloadSourcePrefix + WorkloadOfPod(pod)
}

// IsSourceWithoutService is SourceWithoutService(pod) == source, for every
// ingested log: most pods are told apart without the name's regexes.
func IsSourceWithoutService(source, pod string) bool {
	if pod == "" {
		return source == NoServiceSource
	}
	workload, ok := strings.CutPrefix(source, WorkloadSourcePrefix)
	return ok && strings.HasPrefix(pod, workload) && WorkloadOfPod(pod) == workload
}

// SourceName splits a source into the name to show ("" for NoServiceSource)
// and whether that is a workload's.
func SourceName(source string) (name string, workload bool) {
	if source == NoServiceSource {
		return "", false
	}
	return strings.CutPrefix(source, WorkloadSourcePrefix)
}

// WorkloadOfPod is a pod's workload: its name without the generated parts
// (Deployment: <name>-<hash>-<suffix>, DaemonSet or Job: <name>-<suffix>,
// StatefulSet: <name>-<ordinal>).
func WorkloadOfPod(pod string) string {
	if generatedNamePart.MatchString(pod) {
		name := generatedNamePart.ReplaceAllString(pod, "")
		if generatedNamePart.MatchString(name) {
			name = generatedNamePart.ReplaceAllString(name, "")
		}
		return name
	}
	if statefulSetOrdinal.MatchString(pod) {
		return statefulSetOrdinal.ReplaceAllString(pod, "")
	}
	return pod
}

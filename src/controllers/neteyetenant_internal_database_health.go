// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// How long the database may stay in a state that CloudNativePG recovers from
// by itself (a node that restarts, a failover) before it is reported as a
// failure that needs a person. A primary that cannot be reached is reported at
// once, as a component that is not ready: only the failure waits.
//
// It is the wait that the database already has for a pod or a volume
// (internalDatabaseStuckAfter), so that the database has one convention.
const internalDatabaseRecoversAfter = internalDatabaseStuckAfter

// databaseHealth is what the operator can say about the Cluster of the Internal
// database from what CloudNativePG reports, which is not one field: the
// condition Ready stays true while a replica is missing, the phase is free
// text, and a primary may answer while the Cluster reports a failure.
type databaseHealth int

const (
	// databaseHealthy: the primary serves and every instance is ready.
	databaseHealthy databaseHealth = iota
	// databaseRedundancyDegraded: the primary serves, but fewer instances are
	// ready than the spec asks for. The services keep working.
	databaseRedundancyDegraded
	// databaseProvisioning: the Cluster has no primary yet, as it is new.
	databaseProvisioning
	// databaseFailingOver: the primary changes. CloudNativePG decides, and the
	// operator waits.
	databaseFailingOver
	// databasePrimaryUnavailable: no primary serves, and no failover is under
	// way. It waits for CloudNativePG, and fails after internalDatabaseRecoversAfter.
	databasePrimaryUnavailable
)

// databaseAssessment is the health of the Cluster, with the reason and the
// message that the status of the tenant carries. The message keeps what
// CloudNativePG says, so that an error is never hidden.
type databaseAssessment struct {
	Health  databaseHealth
	Reason  string
	Message string
	// Failed is set when the state has lasted longer than CloudNativePG needs
	// to recover from it: a person must look.
	Failed bool
	// PrimaryServing is whether the services can reach a primary.
	PrimaryServing bool
}

// clusterConditionOf returns the condition of the Cluster of a type: its
// status, reason and message, and when it last changed.
func clusterConditionOf(cluster *unstructured.Unstructured, conditionType string) (status, reason, message string, changed time.Time, found bool) {
	conditions, _, _ := unstructured.NestedSlice(cluster.Object, "status", "conditions")
	for _, item := range conditions {
		condition, _ := item.(map[string]any)
		if condition["type"] != conditionType {
			continue
		}
		status, _ = condition["status"].(string)
		reason, _ = condition["reason"].(string)
		message, _ = condition["message"].(string)
		if text, _ := condition["lastTransitionTime"].(string); text != "" {
			changed, _ = time.Parse(time.RFC3339, text)
		}
		return status, reason, message, changed, true
	}
	return "", "", "", time.Time{}, false
}

// podIsReady reports whether the pod is running and ready, and not going away.
func podIsReady(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// readWriteEndpointsReady reports whether the Service of the primary has an
// endpoint that is ready. known is false when there is no EndpointSlice to
// tell: a Service that has no endpoint at all is not known either, since the
// slices of a Service with no pod can be missing for a moment.
func readWriteEndpointsReady(slices []discoveryv1.EndpointSlice) (ready, known bool) {
	for i := range slices {
		for _, endpoint := range slices[i].Endpoints {
			known = true
			if endpoint.Conditions.Ready == nil || *endpoint.Conditions.Ready {
				return true, true
			}
		}
	}
	return false, known
}

// assessInternalDatabase says how the Cluster is, from its structured status:
// the current and the target primary, the instances that are ready and the
// desired ones, the condition Ready; and from what is observable outside it:
// the pod of the primary and the endpoints of the Service of the primary. The
// free text of the phase is never the decision: it is kept in the message, and
// it tells a failover from a plain outage only together with the structured
// fields.
//
// podsRead and endpointsRead say whether the pods and the slices could be read:
// when they could not, the answer falls back to what CloudNativePG reports.
func assessInternalDatabase(cluster *unstructured.Unstructured, pods []corev1.Pod, podsRead bool, endpoints []discoveryv1.EndpointSlice, endpointsRead bool, now time.Time) databaseAssessment {
	desired, _, _ := unstructured.NestedInt64(cluster.Object, "spec", "instances")
	ready, _, _ := unstructured.NestedInt64(cluster.Object, "status", "readyInstances")
	phase, _, _ := unstructured.NestedString(cluster.Object, "status", "phase")
	phaseReason, _, _ := unstructured.NestedString(cluster.Object, "status", "phaseReason")
	current, _, _ := unstructured.NestedString(cluster.Object, "status", "currentPrimary")
	target, _, _ := unstructured.NestedString(cluster.Object, "status", "targetPrimary")
	readyStatus, readyReason, readyMessage, changed, _ := clusterConditionOf(cluster, "Ready")

	// What CloudNativePG says, in its own words.
	reported := phase
	if reported == "" {
		reported = "no state yet"
	}
	if phaseReason != "" {
		reported += " (" + phaseReason + ")"
	}
	if readyStatus != "True" && readyMessage != "" && readyMessage != phase {
		reported += "; " + readyReason + ": " + readyMessage
	}

	switching := target != "" && current != "" && target != current

	// The Cluster says that it is ready, has every instance and keeps its
	// primary: there is nothing to look for outside it.
	if readyStatus == "True" && ready >= desired && desired > 0 && !switching {
		return databaseAssessment{Health: databaseHealthy, Reason: "ClusterReady", PrimaryServing: true}
	}
	failingOver := switching || strings.Contains(strings.ToLower(phase), "failing over") || strings.Contains(strings.ToLower(phase), "switchover")

	serving := current != "" && !switching
	if serving && podsRead {
		primaryReady := false
		for i := range pods {
			if pods[i].Name == current {
				primaryReady = podIsReady(&pods[i])
			}
		}
		serving = primaryReady
	} else if serving {
		serving = readyStatus == "True"
	}
	if serving && endpointsRead {
		if endpointsReady, known := readWriteEndpointsReady(endpoints); known && !endpointsReady {
			serving = false
		}
	}

	if serving {
		return databaseAssessment{
			Health:         databaseRedundancyDegraded,
			Reason:         "RedundancyDegraded",
			Message:        fmt.Sprintf("the primary %s serves, but %d of %d instances are ready, so the database has no redundancy until the others are back; CloudNativePG reports: %s", current, ready, desired, reported),
			PrimaryServing: true,
		}
	}
	if current == "" && !failingOver {
		return databaseAssessment{Health: databaseProvisioning, Reason: "WaitingForCluster", Message: fmt.Sprintf("waiting for the Cluster %s to be ready: %s", internalDatabaseClusterName, reported)}
	}
	if failingOver {
		return databaseAssessment{
			Health:  databaseFailingOver,
			Reason:  "FailoverInProgress",
			Message: fmt.Sprintf("CloudNativePG is changing the primary (current %q, target %q): %d of %d instances are ready; CloudNativePG reports: %s", current, target, ready, desired, reported),
		}
	}
	// No primary and no failover. A Cluster that CloudNativePG calls
	// unrecoverable is flagged only after the time it needs to recover: it
	// has been seen to heal by itself within seconds after a node restarts.
	assessment := databaseAssessment{
		Health:  databasePrimaryUnavailable,
		Reason:  "PrimaryUnavailable",
		Message: fmt.Sprintf("no primary serves the database: %d of %d instances are ready; CloudNativePG reports: %s", ready, desired, reported),
	}
	if !changed.IsZero() && now.Sub(changed) >= internalDatabaseRecoversAfter {
		assessment.Failed = true
		assessment.Message += fmt.Sprintf("; the database has not recovered in %s", internalDatabaseRecoversAfter)
	}
	return assessment
}

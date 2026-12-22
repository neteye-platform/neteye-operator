// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

// These tests check what the operator can check without CloudNativePG: the
// Cluster it writes, how it reads the status that CloudNativePG writes, and
// that it stays out of the way. What needs CloudNativePG running (the pods that
// are or are not recreated, the writes that go on during a failover, the time
// the tenant takes to recover) is in the plan of the checks on a real cluster.

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
	"github.com/neteye-platform/neteye-operator/internal/resources"
)

// ---- the assessment of the Cluster, with no cluster at all ----

type fakeClusterStatus struct {
	instances, ready       int64
	current, target        string
	phase, phaseReason     string
	readyStatus, readyMsg  string
	readyChangedSecondsAgo int
	noReadyCondition       bool
}

func clusterWith(s fakeClusterStatus) *unstructured.Unstructured {
	cluster := &unstructured.Unstructured{Object: map[string]any{}}
	_ = unstructured.SetNestedField(cluster.Object, s.instances, "spec", "instances")
	if s.ready > 0 {
		_ = unstructured.SetNestedField(cluster.Object, s.ready, "status", "readyInstances")
	}
	if s.current != "" {
		_ = unstructured.SetNestedField(cluster.Object, s.current, "status", "currentPrimary")
	}
	if s.target != "" {
		_ = unstructured.SetNestedField(cluster.Object, s.target, "status", "targetPrimary")
	}
	if s.phase != "" {
		_ = unstructured.SetNestedField(cluster.Object, s.phase, "status", "phase")
	}
	if s.phaseReason != "" {
		_ = unstructured.SetNestedField(cluster.Object, s.phaseReason, "status", "phaseReason")
	}
	if !s.noReadyCondition {
		changed := time.Now().Add(-time.Duration(s.readyChangedSecondsAgo) * time.Second).UTC().Format(time.RFC3339)
		_ = unstructured.SetNestedSlice(cluster.Object, []any{map[string]any{"type": "Ready", "status": s.readyStatus, "reason": "Reason", "message": s.readyMsg, "lastTransitionTime": changed}}, "status", "conditions")
	}
	return cluster
}

func readyPod(name string, ready bool) corev1.Pod {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}}}
}

func rwSlice(ready bool) []discoveryv1.EndpointSlice {
	return []discoveryv1.EndpointSlice{{Endpoints: []discoveryv1.Endpoint{{Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(ready)}}}}}
}

func TestAssessInternalDatabase(t *testing.T) {
	const unrecoverable = "Cluster is unrecoverable and needs manual intervention"
	cases := []struct {
		name     string
		status   fakeClusterStatus
		pods     []corev1.Pod
		slices   []discoveryv1.EndpointSlice
		health   databaseHealth
		reason   string
		serving  bool
		failed   bool
		contains []string
	}{
		{
			name:   "one instance, healthy",
			status: fakeClusterStatus{instances: 1, ready: 1, current: "db-1", target: "db-1", phase: "Cluster in healthy state", readyStatus: "True"},
			health: databaseHealthy, reason: "ClusterReady", serving: true,
		},
		{
			name:   "two instances, both ready",
			status: fakeClusterStatus{instances: 2, ready: 2, current: "db-1", target: "db-1", phase: "Cluster in healthy state", readyStatus: "True"},
			health: databaseHealthy, reason: "ClusterReady", serving: true,
		},
		{
			// CloudNativePG keeps the condition Ready true and the phase
			// healthy with a replica missing.
			name:   "a replica is lost, the primary serves, CloudNativePG still says healthy",
			status: fakeClusterStatus{instances: 2, ready: 1, current: "db-1", target: "db-1", phase: "Cluster in healthy state", readyStatus: "True"},
			pods:   []corev1.Pod{readyPod("db-1", true), readyPod("db-2", false)},
			slices: rwSlice(true),
			health: databaseRedundancyDegraded, reason: "RedundancyDegraded", serving: true,
			contains: []string{"1 of 2 instances are ready", "db-1", "Cluster in healthy state"},
		},
		{
			name:   "a replica is lost and the Cluster is not ready",
			status: fakeClusterStatus{instances: 3, ready: 2, current: "db-1", target: "db-1", phase: "Waiting for the instances to become active", readyStatus: "False", readyMsg: "Not ready"},
			pods:   []corev1.Pod{readyPod("db-1", true), readyPod("db-2", true), readyPod("db-3", false)},
			health: databaseRedundancyDegraded, reason: "RedundancyDegraded", serving: true,
			contains: []string{"2 of 3", "Waiting for the instances to become active"},
		},
		{
			name:   "the target primary is not the current one: failing over",
			status: fakeClusterStatus{instances: 2, ready: 1, current: "db-1", target: "db-2", phase: "Failing over", readyStatus: "False"},
			pods:   []corev1.Pod{readyPod("db-1", false), readyPod("db-2", true)},
			health: databaseFailingOver, reason: "FailoverInProgress",
			contains: []string{`"db-1"`, `"db-2"`, "Failing over"},
		},
		{
			// The old primary is still ready for a moment: the Cluster is
			// switching, so the operator does not call the database served.
			name:   "a switchover is pending although the old primary answers",
			status: fakeClusterStatus{instances: 2, ready: 2, current: "db-1", target: "db-2", phase: "Switchover in progress", readyStatus: "True"},
			pods:   []corev1.Pod{readyPod("db-1", true), readyPod("db-2", true)},
			health: databaseFailingOver, reason: "FailoverInProgress",
		},
		{
			name:   "the new primary serves, the old one has not come back",
			status: fakeClusterStatus{instances: 2, ready: 1, current: "db-2", target: "db-2", phase: "Waiting for the instances to become active", readyStatus: "False"},
			pods:   []corev1.Pod{readyPod("db-1", false), readyPod("db-2", true)},
			slices: rwSlice(true),
			health: databaseRedundancyDegraded, reason: "RedundancyDegraded", serving: true,
		},
		{
			name:   "the old primary is back as a replica: healthy on the new primary",
			status: fakeClusterStatus{instances: 2, ready: 2, current: "db-2", target: "db-2", phase: "Cluster in healthy state", readyStatus: "True"},
			pods:   []corev1.Pod{readyPod("db-1", true), readyPod("db-2", true)},
			health: databaseHealthy, reason: "ClusterReady", serving: true,
		},
		{
			name:   "unrecoverable for a few seconds: waits, and keeps the words of CloudNativePG",
			status: fakeClusterStatus{instances: 1, ready: 0, current: "db-1", target: "db-1", phase: unrecoverable, readyStatus: "False", readyMsg: unrecoverable, readyChangedSecondsAgo: 5},
			pods:   []corev1.Pod{readyPod("db-1", false)},
			health: databasePrimaryUnavailable, reason: "PrimaryUnavailable",
			contains: []string{unrecoverable},
		},
		{
			name:   "unrecoverable for longer than CloudNativePG needs: fails, with its words",
			status: fakeClusterStatus{instances: 1, ready: 0, current: "db-1", target: "db-1", phase: unrecoverable, phaseReason: "see the logs", readyStatus: "False", readyMsg: unrecoverable, readyChangedSecondsAgo: 600},
			pods:   []corev1.Pod{readyPod("db-1", false)},
			health: databasePrimaryUnavailable, reason: "PrimaryUnavailable", failed: true,
			contains: []string{unrecoverable, "see the logs", "has not recovered"},
		},
		{
			// A Cluster that reports a failure while a primary answers is a
			// replica problem, not an outage.
			name:   "unrecoverable reported, but the primary serves",
			status: fakeClusterStatus{instances: 2, ready: 1, current: "db-1", target: "db-1", phase: unrecoverable, readyStatus: "False", readyMsg: unrecoverable, readyChangedSecondsAgo: 600},
			pods:   []corev1.Pod{readyPod("db-1", true), readyPod("db-2", false)},
			slices: rwSlice(true),
			health: databaseRedundancyDegraded, reason: "RedundancyDegraded", serving: true,
			contains: []string{unrecoverable},
		},
		{
			name:   "the Service of the primary has no ready endpoint although CloudNativePG reports a primary",
			status: fakeClusterStatus{instances: 2, ready: 1, current: "db-1", target: "db-1", phase: "Cluster in healthy state", readyStatus: "False"},
			pods:   []corev1.Pod{readyPod("db-1", true), readyPod("db-2", false)},
			slices: rwSlice(false),
			health: databasePrimaryUnavailable, reason: "PrimaryUnavailable",
		},
		{
			name:   "the pod of the primary is not ready",
			status: fakeClusterStatus{instances: 2, ready: 1, current: "db-1", target: "db-1", phase: "Instance Status Extraction Error", readyStatus: "False", readyChangedSecondsAgo: 3},
			pods:   []corev1.Pod{readyPod("db-1", false), readyPod("db-2", true)},
			health: databasePrimaryUnavailable, reason: "PrimaryUnavailable",
			contains: []string{"Instance Status Extraction Error"},
		},
		{
			name:   "a new Cluster has no primary yet",
			status: fakeClusterStatus{instances: 1, phase: "Setting up primary", noReadyCondition: true},
			health: databaseProvisioning, reason: "WaitingForCluster",
			contains: []string{"Setting up primary"},
		},
		{
			name:   "no status at all",
			status: fakeClusterStatus{instances: 1, noReadyCondition: true},
			health: databaseProvisioning, reason: "WaitingForCluster",
			contains: []string{"no state yet"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := assessInternalDatabase(clusterWith(tc.status), tc.pods, tc.pods != nil, tc.slices, tc.slices != nil, time.Now())
			if got.Health != tc.health || got.Reason != tc.reason || got.PrimaryServing != tc.serving || got.Failed != tc.failed {
				t.Errorf("assessment = %+v, want health %d reason %s serving %t failed %t", got, tc.health, tc.reason, tc.serving, tc.failed)
			}
			for _, want := range tc.contains {
				if !strings.Contains(got.Message, want) {
					t.Errorf("message %q does not contain %q", got.Message, want)
				}
			}
		})
	}
}

// When the pods and the endpoints cannot be read, the assessment follows what
// CloudNativePG reports and does not invent an outage.
func TestAssessInternalDatabaseFallsBackToTheClusterStatus(t *testing.T) {
	cluster := clusterWith(fakeClusterStatus{instances: 2, ready: 1, current: "db-1", target: "db-1", phase: "Cluster in healthy state", readyStatus: "True"})
	got := assessInternalDatabase(cluster, nil, false, nil, false, time.Now())
	if got.Health != databaseRedundancyDegraded || !got.PrimaryServing {
		t.Errorf("assessment = %+v, want a degraded redundancy that the primary serves", got)
	}
}

// ---- the Cluster that the operator writes ----

// clusterSpecWithoutInstances is the spec of the Cluster with the field that
// is allowed to change.
func clusterSpecWithoutInstances(t *testing.T, c client.Client) map[string]any {
	t.Helper()
	spec := runtimeCopyValue(internalCluster(t, c).Object["spec"]).(map[string]any)
	delete(spec, "instances")
	return spec
}

func setInstances(t *testing.T, c client.Client, n int32) {
	t.Helper()
	tenant := getTenant(t, c, testTenant, testTenant)
	tenant.Spec.Database.Internal.Instances = n
	if err := c.Update(context.Background(), tenant); err != nil {
		t.Fatal(err)
	}
}

// Changing only the number of instances changes only that field of the
// Cluster: what CloudNativePG builds the pods from stays as it was, so the
// pods that exist are not rolled. It holds up and down, with the fields that
// CloudNativePG and the administrator set on the Cluster too.
func TestInternalDatabaseScalingChangesOnlyTheInstances(t *testing.T) {
	steps := []struct{ from, to int32 }{{1, 2}, {2, 1}, {2, 3}, {3, 5}, {5, 2}}
	for _, step := range steps {
		r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithInstances(step.from), netEyeResource())
		reconcileTenant(t, r)

		// What CloudNativePG and an administrator add to the spec.
		cluster := internalCluster(t, c)
		_ = unstructured.SetNestedField(cluster.Object, "kubernetes.io/hostname", "spec", "affinity", "topologyKey")
		_ = unstructured.SetNestedField(cluster.Object, true, "spec", "affinity", "enablePodAntiAffinity")
		_ = unstructured.SetNestedField(cluster.Object, "switchover", "spec", "primaryUpdateMethod")
		_ = unstructured.SetNestedField(cluster.Object, int64(60), "spec", "switchoverDelay")
		if err := c.Update(context.Background(), cluster); err != nil {
			t.Fatal(err)
		}
		before := clusterSpecWithoutInstances(t, c)

		setInstances(t, c, step.to)
		reconcileTenant(t, r)

		if got := nested[int64](t, internalCluster(t, c), "spec", "instances"); got != int64(step.to) {
			t.Errorf("%d -> %d: instances = %d", step.from, step.to, got)
		}
		if after := clusterSpecWithoutInstances(t, c); !reflect.DeepEqual(before, after) {
			t.Errorf("%d -> %d: the spec of the Cluster changed beyond the instances:\nbefore %v\nafter  %v", step.from, step.to, before, after)
		}
	}
}

// A tenant has a Cluster with the same pod-relevant spec at 1, 2, 3 and 5
// instances, and a tenant that names no instances has the same as one with 1.
func TestInternalDatabaseSpecDoesNotDependOnTheNumberOfInstances(t *testing.T) {
	var reference map[string]any
	for _, n := range []int32{0, 1, 2, 3, 5} {
		tenant := tenantWithInstances(n)
		if n == 0 {
			tenant = tenantResource()
		}
		r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenant, netEyeResource())
		reconcileTenant(t, r)
		want := int64(n)
		if n == 0 {
			want = 1
		}
		if got := nested[int64](t, internalCluster(t, c), "spec", "instances"); got != want {
			t.Errorf("instances %d: Cluster has %d, want %d", n, got, want)
		}
		spec := clusterSpecWithoutInstances(t, c)
		if reference == nil {
			reference = spec
		} else if !reflect.DeepEqual(reference, spec) {
			t.Errorf("instances %d: spec %v differs from %v", n, spec, reference)
		}
	}
}

// Reconciling again, with nothing changed, writes nothing: the Cluster keeps its
// resource version. Neither does a status that moves, in any phase of a failover.
func TestInternalDatabaseReconcileIsIdempotentThroughAFailover(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithInstances(2), netEyeResource())
	reconcileTenant(t, r)
	makeInternalDatabaseReady(t, c)
	reconcileTenant(t, r)

	statuses := []map[string]any{
		{"phase": "Cluster in healthy state", "currentPrimary": "neteye-database-1", "targetPrimary": "neteye-database-1", "readyInstances": int64(2)},
		{"phase": "Cluster in healthy state", "currentPrimary": "neteye-database-1", "targetPrimary": "neteye-database-1", "readyInstances": int64(1)},
		{"phase": "Failing over", "currentPrimary": "neteye-database-1", "targetPrimary": "neteye-database-2", "readyInstances": int64(1)},
		{"phase": "Waiting for the instances to become active", "currentPrimary": "neteye-database-2", "targetPrimary": "neteye-database-2", "readyInstances": int64(1), "timelineID": int64(2)},
		{"phase": "Cluster in healthy state", "currentPrimary": "neteye-database-2", "targetPrimary": "neteye-database-2", "readyInstances": int64(2), "timelineID": int64(2)},
	}
	for _, status := range statuses {
		cluster := internalCluster(t, c)
		for key, value := range status {
			_ = unstructured.SetNestedField(cluster.Object, value, "status", key)
		}
		if err := c.Update(context.Background(), cluster); err != nil {
			t.Fatal(err)
		}
		before := internalCluster(t, c)
		for range 3 {
			reconcileTenantRequestAllowingError(t, r)
		}
		after := internalCluster(t, c)
		if before.GetResourceVersion() != after.GetResourceVersion() {
			t.Errorf("with the status %v the Cluster was written: resource version %s -> %s", status, before.GetResourceVersion(), after.GetResourceVersion())
		}
		if !reflect.DeepEqual(before.Object["status"], after.Object["status"]) || !reflect.DeepEqual(before.Object["spec"], after.Object["spec"]) {
			t.Errorf("with the status %v the Cluster changed", status)
		}
	}
}

// The operator writes the Cluster only when a field that it owns differs: it
// never sets the primary, the roles of the instances or the volumes.
func TestInternalDatabaseNeverWritesWhatCloudNativePGOwns(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithInstances(2), netEyeResource())
	reconcileTenant(t, r)
	cluster := internalCluster(t, c)
	for _, key := range []string{"primaryUpdateStrategy", "primaryUpdateMethod", "failoverDelay", "switchoverDelay", "maxSyncReplicas"} {
		if _, found, _ := unstructured.NestedFieldNoCopy(cluster.Object, "spec", key); found {
			t.Errorf("the operator sets spec.%s, which CloudNativePG owns", key)
		}
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(cluster.Object, "status"); found {
		t.Errorf("the operator wrote the status of the Cluster: %v", cluster.Object["status"])
	}
	// The reconciler may not delete or patch anything on a Cluster that fails.
	pods := &corev1.PodList{}
	if err := c.List(context.Background(), pods, client.InNamespace(testTenant)); err != nil || len(pods.Items) != 0 {
		t.Errorf("pods = %d, err %v: the operator makes no pod", len(pods.Items), err)
	}
}

// A Cluster of a build that ran one instance with the preferred anti-affinity
// is brought to the required one, and nothing else of it changes. This is the
// roll-out, once, that the tenants of those builds have.
func TestInternalDatabaseBringsAnOlderClusterToTheStableAntiAffinity(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithInstances(1), netEyeResource())
	reconcileTenant(t, r)
	cluster := internalCluster(t, c)
	_ = unstructured.SetNestedField(cluster.Object, "preferred", "spec", "affinity", "podAntiAffinityType")
	if err := c.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	beforeRest := clusterSpecWithoutAffinity(t, c)
	reconcileTenant(t, r)
	if got := nested[string](t, internalCluster(t, c), "spec", "affinity", "podAntiAffinityType"); got != "required" {
		t.Errorf("podAntiAffinityType = %q, want required", got)
	}
	if after := clusterSpecWithoutAffinity(t, c); !reflect.DeepEqual(beforeRest, after) {
		t.Errorf("more than the anti-affinity changed:\n%v\n%v", beforeRest, after)
	}

	// A Cluster that already has the required one is left alone.
	version := internalCluster(t, c).GetResourceVersion()
	reconcileTenant(t, r)
	if got := internalCluster(t, c).GetResourceVersion(); got != version {
		t.Errorf("the Cluster was written again: %s -> %s", version, got)
	}
}

func clusterSpecWithoutAffinity(t *testing.T, c client.Client) map[string]any {
	t.Helper()
	spec := runtimeCopyValue(internalCluster(t, c).Object["spec"]).(map[string]any)
	delete(spec, "affinity")
	return spec
}

// ---- what the tenant says ----

// settleDatabaseWith makes the Cluster ready, then writes the status that the
// test describes over it, and reconciles.
func settleDatabaseWith(t *testing.T, r *NetEyeTenantReconciler, c client.Client, instances int32, status map[string]any, conditions []any) {
	t.Helper()
	reconcileTenant(t, r)
	makeInternalDatabaseReady(t, c)
	cluster := internalCluster(t, c)
	for key, value := range status {
		_ = unstructured.SetNestedField(cluster.Object, value, "status", key)
	}
	if conditions != nil {
		_ = unstructured.SetNestedSlice(cluster.Object, conditions, "status", "conditions")
	}
	if err := c.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	reconcileTenantRequestAllowingError(t, r)
}

func readyCondition(status, message string, ago time.Duration) []any {
	return []any{map[string]any{"type": "Ready", "status": status, "reason": "Reason", "message": message, "lastTransitionTime": time.Now().Add(-ago).UTC().Format(time.RFC3339)}}
}

func databaseEndpointSlice(ready bool) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Namespace: testTenant, Name: "neteye-database-rw-x", Labels: map[string]string{discoveryv1.LabelServiceName: internalDatabaseServiceName}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(ready)}}},
	}
}

func classisServerExists(t *testing.T, c client.Client) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: classisServerName}, &appsv1.Deployment{})
	return err == nil
}

// A replica that is lost with the primary serving: the database is not ready,
// since the redundancy is not there, and the Classis Server is not held back.
func TestInternalDatabaseWithALostReplicaIsNotReadyButServes(t *testing.T) {
	primary := databasePodReady("neteye-database-1")
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithInstances(2), netEyeResource(), primary, databaseEndpointSlice(true))
	settleDatabaseWith(t, r, c, 2, map[string]any{"readyInstances": int64(1), "phase": "Cluster in healthy state"}, nil)

	state, message := tenantComponentState(t, c, tenantDatabaseComponentID)
	if state != "waiting" || !strings.Contains(message, "1 of 2 instances are ready") || !strings.Contains(message, "no redundancy") {
		t.Errorf("database = %q %q, want waiting with the redundancy lost", state, message)
	}
	if !classisServerExists(t, c) {
		t.Errorf("the Classis Server is held back by a lost replica, with the primary serving")
	}
	if status := getTenant(t, c, testTenant, testTenant).Status.ServicesStatus.Database; status == nil || status.Status == "Ready" {
		t.Errorf("status.servicesStatus.database = %+v, want not Ready", status)
	}
}

// With the replica back the database is ready again.
func TestInternalDatabaseIsReadyAgainWhenTheReplicaIsBack(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithInstances(2), netEyeResource(), databasePodReady("neteye-database-1"), databaseEndpointSlice(true))
	settleDatabaseWith(t, r, c, 2, map[string]any{"readyInstances": int64(1)}, nil)
	if state, _ := tenantComponentState(t, c, tenantDatabaseComponentID); state != "waiting" {
		t.Fatalf("database = %q, want waiting", state)
	}
	cluster := internalCluster(t, c)
	_ = unstructured.SetNestedField(cluster.Object, int64(2), "status", "readyInstances")
	if err := c.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)
	if state, message := tenantComponentState(t, c, tenantDatabaseComponentID); state != "" {
		t.Errorf("database = %q %q, want ready", state, message)
	}
}

// During a failover the database waits, and the services wait for it: the
// primary is not known to serve.
func TestInternalDatabaseWaitsDuringAFailover(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithInstances(2), netEyeResource())
	settleDatabaseWith(t, r, c, 2, map[string]any{"phase": "Failing over", "currentPrimary": "neteye-database-1", "targetPrimary": "neteye-database-2", "readyInstances": int64(1)}, readyCondition("False", "Failing over", time.Hour))
	state, message := tenantComponentState(t, c, tenantDatabaseComponentID)
	if state != "waiting" || !strings.Contains(message, "changing the primary") || !strings.Contains(message, "Failing over") {
		t.Errorf("database = %q %q, want waiting for the failover, even after an hour: CloudNativePG decides", state, message)
	}
}

// A failure of CloudNativePG that lasts a few seconds is a wait; the same one
// that lasts is a failure, with the words of CloudNativePG.
func TestInternalDatabaseTellsATransientFailureFromAPersistentOne(t *testing.T) {
	const unrecoverable = "Cluster is unrecoverable and needs manual intervention"
	status := map[string]any{"phase": unrecoverable, "readyInstances": int64(0)}

	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantResource(), netEyeResource())
	settleDatabaseWith(t, r, c, 1, status, readyCondition("False", unrecoverable, 3*time.Second))
	if state, message := tenantComponentState(t, c, tenantDatabaseComponentID); state != "waiting" || !strings.Contains(message, unrecoverable) {
		t.Errorf("a failure of 3 seconds: database = %q %q, want waiting, with the message of CloudNativePG", state, message)
	}

	r, c = newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantResource(), netEyeResource())
	settleDatabaseWith(t, r, c, 1, status, readyCondition("False", unrecoverable, time.Hour))
	if state, message := tenantComponentState(t, c, tenantDatabaseComponentID); state != "failed" || !strings.Contains(message, unrecoverable) {
		t.Errorf("a failure of an hour: database = %q %q, want failed, with the message of CloudNativePG", state, message)
	}
}

// A primary that cannot be reached is not ready at once: the services wait, and
// only the failure waits for its time.
func TestInternalDatabaseSaysAtOnceThatNoPrimaryServes(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantResource(), netEyeResource(), databasePodNotReady("neteye-database-1"))
	settleDatabaseWith(t, r, c, 1, map[string]any{"phase": "Instance Status Extraction Error", "readyInstances": int64(0)}, readyCondition("False", "not ready", time.Second))
	if state, message := tenantComponentState(t, c, tenantDatabaseComponentID); state != "waiting" || !strings.Contains(message, "no primary serves") || !strings.Contains(message, "Instance Status Extraction Error") {
		t.Errorf("database = %q %q, want waiting with no primary", state, message)
	}
}

func databasePodReady(name string) *corev1.Pod {
	pod := databasePodNotReady(name)
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	return pod
}

func databasePodNotReady(name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: name, Labels: map[string]string{internalDatabaseClusterLabel: internalDatabaseClusterName}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}},
	}
}

// ---- nodes ----

// An instance that no node can take, with the nodes that the instances need
// there but one of them down, waits for the node, and the primary serves.
func TestInternalDatabaseWaitsForANodeThatIsAway(t *testing.T) {
	pending := databasePod("neteye-database-2", "", time.Hour, "0/2 nodes are available: 1 node(s) had untolerated taint node.kubernetes.io/unreachable")
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithInstances(2), netEyeResource(), pending,
		databasePodReady("neteye-database-1"), databaseEndpointSlice(true), workerNode("w1", true, false), workerNode("w2", false, false))
	settleDatabaseWith(t, r, c, 2, map[string]any{"readyInstances": int64(1)}, nil)
	state, message := tenantComponentState(t, c, tenantDatabaseComponentID)
	if state != "waiting" || !strings.Contains(message, "neteye-database-2") || !strings.Contains(message, "not ready or not schedulable") {
		t.Errorf("database = %q %q, want waiting for the node", state, message)
	}
	if !classisServerExists(t, c) {
		t.Errorf("the Classis Server is held back although the primary serves")
	}
}

// With fewer nodes than instances nothing will come back by itself: it fails,
// and the instances stay what the spec says.
func TestInternalDatabaseFailsWhenTheNodesCannotHostTheInstances(t *testing.T) {
	pending := databasePod("neteye-database-3", "", time.Hour, "0/2 nodes are available: 2 node(s) didn't match pod anti-affinity rules")
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithInstances(3), netEyeResource(), pending,
		databasePodReady("neteye-database-1"), workerNode("w1", true, false), workerNode("w2", true, false))
	settleDatabaseWith(t, r, c, 3, map[string]any{"readyInstances": int64(2)}, nil)
	state, message := tenantComponentState(t, c, tenantDatabaseComponentID)
	if state != "failed" || !strings.Contains(message, "lower spec.database.internal.instances") {
		t.Errorf("database = %q %q, want failed, with the way out", state, message)
	}
	if got := nested[int64](t, internalCluster(t, c), "spec", "instances"); got != 3 {
		t.Errorf("instances = %d, want the 3 of the spec: the operator does not scale the database to the nodes", got)
	}
}

// A control plane node does not count among the nodes that host an instance.
func TestInternalDatabaseDoesNotCountTheControlPlaneNodes(t *testing.T) {
	control := workerNode("cp", true, false)
	control.Spec.Taints = []corev1.Taint{{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule}}
	pending := databasePod("neteye-database-2", "", time.Hour, "0/2 nodes are available")
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithInstances(2), netEyeResource(), pending, control, workerNode("w1", true, false))
	reconcileTenantRequestAllowingError(t, r)
	if state, _ := tenantComponentState(t, c, tenantDatabaseComponentID); state != "failed" {
		t.Errorf("database = %q, want failed: one node can host the instances, not two", state)
	}
}

// A volume that is Pending on a node that is down waits for the node, and a
// volume Pending on a node that is up is still the configuration error.
func TestInternalDatabaseVolumePendingOnANodeThatIsAway(t *testing.T) {
	claim := func() *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: "neteye-database-2", Labels: map[string]string{internalDatabaseClusterLabel: internalDatabaseClusterName},
				Annotations: map[string]string{selectedNodeAnnotation: "node-b"}, CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Hour))},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
		}
	}
	for _, tc := range []struct {
		node  *corev1.Node
		state string
	}{
		{workerNode("node-b", false, false), "waiting"},
		{workerNode("node-b", true, true), "waiting"},
		{workerNode("node-b", true, false), "failed"},
	} {
		r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithInstances(2), netEyeResource(), claim(), tc.node)
		reconcileTenantRequestAllowingError(t, r)
		if state, message := tenantComponentState(t, c, tenantDatabaseComponentID); state != tc.state {
			t.Errorf("node ready %t: database = %q %q, want %q", nodeIsReady(tc.node), state, message, tc.state)
		}
		claims := &corev1.PersistentVolumeClaimList{}
		if err := c.List(context.Background(), claims, client.InNamespace(testTenant)); err != nil || len(claims.Items) != 1 {
			t.Errorf("claims = %d, err %v: the operator never deletes or makes a volume", len(claims.Items), err)
		}
	}
}

// ---- the NetworkPolicy ----

// The egress that reaches the instances of the Cluster names their pods by
// label, only on the port of PostgreSQL, in the namespace of the policy: no
// address, no other namespace, no destination that is open.
func TestInternalDatabaseNetworkPolicyReachesTheInstancesByLabelOnly(t *testing.T) {
	spec := internalDatabaseNetworkPolicySpec()
	for _, rule := range spec["egress"].([]any) {
		rule := rule.(map[string]any)
		ports, _ := rule["ports"].([]any)
		reaches5432 := false
		for _, port := range ports {
			if reflect.DeepEqual(port, resources.NetworkPolicyPorts("TCP", int64(internalDatabasePort))[0]) {
				reaches5432 = true
			}
		}
		if !reaches5432 {
			continue
		}
		to, _ := rule["to"].([]any)
		if len(to) != 1 {
			t.Errorf("the egress to the port 5432 has %d destinations, want one: the pods of the Cluster (%v)", len(to), rule)
			continue
		}
		peer := to[0].(map[string]any)
		if len(peer) != 1 || peer["podSelector"] == nil {
			t.Errorf("the destination of the port 5432 is %v, want a podSelector alone: no namespaceSelector, no ipBlock", peer)
		}
		if !reflect.DeepEqual(peer["podSelector"], podSelector(map[string]string{internalDatabaseClusterLabel: internalDatabaseClusterName})) {
			t.Errorf("podSelector = %v, want the pods of the Cluster by label", peer["podSelector"])
		}
	}
	for _, rule := range spec["egress"].([]any) {
		if _, hasTo := rule.(map[string]any)["to"]; hasTo {
			continue
		}
		for _, port := range rule.(map[string]any)["ports"].([]any) {
			if reflect.DeepEqual(port, resources.NetworkPolicyPorts("TCP", int64(internalDatabasePort))[0]) {
				t.Errorf("the port 5432 is open to any destination: %v", rule)
			}
		}
	}
}

// Two tenants each have the policy in their own namespace, and it names only
// the pods of their own namespace: they share nodes, and nothing else.
func TestInternalDatabaseNetworkPoliciesKeepTenantsApart(t *testing.T) {
	other := tenantNamed(otherTenant, "other-uid", "Other")
	other.Spec.Database = &neteye.TenantDatabaseSpec{Internal: &neteye.TenantInternalDatabaseSpec{Instances: 3}}
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithInstances(2), netEyeResource(), plainNamespace(otherTenant), other)
	reconcileTenant(t, r)
	reconcileTenantRequest(t, r, otherTenant, otherTenant)
	for _, namespace := range []string{testTenant, otherTenant} {
		policy := &unstructured.Unstructured{}
		policy.SetGroupVersionKind(resources.NetworkPolicyGVK())
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: internalDatabaseClusterName}, policy); err != nil {
			t.Fatalf("the policy of %s: %v", namespace, err)
		}
		if strings.Contains(strings.Join(allNamespaceSelectors(policy.Object["spec"]), ","), otherTenant) {
			t.Errorf("the policy of %s names another tenant", namespace)
		}
		ingress := policy.Object["spec"].(map[string]any)["ingress"].([]any)
		// The services of the namespace, and the namespace of CloudNativePG.
		for _, selector := range allNamespaceSelectors(map[string]any{"ingress": ingress}) {
			if selector != cnpgOperatorNamespace {
				t.Errorf("the policy of %s admits the namespace %s", namespace, selector)
			}
		}
	}
}

// allNamespaceSelectors lists the namespaces that the policy names by name.
func allNamespaceSelectors(spec any) []string {
	var found []string
	var walk func(value any)
	walk = func(value any) {
		switch v := value.(type) {
		case map[string]any:
			if selector, ok := v["namespaceSelector"].(map[string]any); ok {
				if labels, ok := selector["matchLabels"].(map[string]any); ok {
					if name, ok := labels["kubernetes.io/metadata.name"].(string); ok {
						found = append(found, name)
					}
				}
			}
			for _, child := range v {
				walk(child)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		}
	}
	walk(spec)
	return found
}

// On an API server with the CRDs of CloudNativePG 1.31.0, which defaults and
// prunes the Cluster as the real one does, the instances change in both
// directions and nothing else of the spec does: the pods that exist have the
// template that they had. Whether CloudNativePG then leaves the pods alone
// needs CloudNativePG, and is checked on a real cluster.
func TestInternalDatabaseScalingAgainstAPIServer(t *testing.T) {
	c, _, _ := startEnvtestWithCloudNativePG(t, true)
	ctx := context.Background()
	tenant := internalTenantOnAPIServer(t, c)
	r := reconcilerOnAPIServer(c)
	if _, err := r.reconcileInternalDatabase(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	reference := clusterSpecWithoutInstances(t, c)
	if got := nested[string](t, internalCluster(t, c), "spec", "affinity", "podAntiAffinityType"); got != "required" {
		t.Fatalf("podAntiAffinityType = %q, want required with the default instance", got)
	}

	for _, n := range []int32{2, 3, 5, 2, 1} {
		current := &neteye.NetEyeTenant{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(tenant), current); err != nil {
			t.Fatal(err)
		}
		if current.Spec.Database.Internal == nil {
			current.Spec.Database.Internal = &neteye.TenantInternalDatabaseSpec{}
		}
		current.Spec.Database.Internal.Instances = n
		if err := c.Update(ctx, current); err != nil {
			t.Fatalf("set %d instances: %v", n, err)
		}
		if _, err := r.reconcileInternalDatabase(ctx, current); err != nil {
			t.Fatal(err)
		}
		if got := nested[int64](t, internalCluster(t, c), "spec", "instances"); got != int64(n) {
			t.Errorf("instances = %d, want %d", got, n)
		}
		if got := clusterSpecWithoutInstances(t, c); !reflect.DeepEqual(reference, got) {
			t.Errorf("with %d instances the spec of the Cluster changed beyond the instances:\n%v\n%v", n, reference, got)
		}
	}
}

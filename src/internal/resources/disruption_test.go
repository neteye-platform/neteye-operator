// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package resources

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPreferSpreadAcrossNodesIsSoft(t *testing.T) {
	affinity := PreferSpreadAcrossNodes(map[string]string{"app": "demo"})
	if affinity.PodAntiAffinity == nil || len(affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) != 0 {
		t.Fatalf("anti-affinity must only be preferred: %#v", affinity.PodAntiAffinity)
	}
	terms := affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution
	if len(terms) != 1 || terms[0].PodAffinityTerm.TopologyKey != corev1.LabelHostname || terms[0].PodAffinityTerm.LabelSelector.MatchLabels["app"] != "demo" {
		t.Fatalf("terms = %#v", terms)
	}
	if affinity.PodAffinity != nil || affinity.NodeAffinity != nil {
		t.Fatalf("unexpected affinity: %#v", affinity)
	}
}

func TestEnsurePodDisruptionBudgetNeverBlocksDrainAndIsIdempotent(t *testing.T) {
	const namespace, name = "ns", "demo"
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()
	owner := policyTestOwner("owner-uid")
	ctx := context.Background()
	if err := EnsurePodDisruptionBudget(ctx, c, namespace, name, map[string]string{"app": "demo"}, owner); err != nil {
		t.Fatal(err)
	}
	pdb := &policyv1.PodDisruptionBudget{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, pdb); err != nil {
		t.Fatal(err)
	}
	if pdb.Spec.MinAvailable != nil || pdb.Spec.MaxUnavailable == nil || pdb.Spec.MaxUnavailable.IntValue() != 1 {
		t.Fatalf("budget must allow one eviction: %#v", pdb.Spec)
	}
	if pdb.Spec.UnhealthyPodEvictionPolicy == nil || *pdb.Spec.UnhealthyPodEvictionPolicy != policyv1.AlwaysAllow {
		t.Fatalf("unhealthy pods must stay evictable: %#v", pdb.Spec.UnhealthyPodEvictionPolicy)
	}
	if pdb.Spec.Selector == nil || pdb.Spec.Selector.MatchLabels["app"] != "demo" || len(pdb.OwnerReferences) != 1 || pdb.OwnerReferences[0].UID != owner.UID {
		t.Fatalf("pdb = %#v", pdb)
	}
	version := pdb.ResourceVersion
	if err := EnsurePodDisruptionBudget(ctx, c, namespace, name, map[string]string{"app": "demo"}, owner); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, pdb); err != nil {
		t.Fatal(err)
	}
	if pdb.ResourceVersion != version {
		t.Fatalf("unchanged budget was updated: %s -> %s", version, pdb.ResourceVersion)
	}
}

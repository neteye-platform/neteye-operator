// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package resources

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PreferSpreadAcrossNodes asks the scheduler to place the replicas selected by
// matchLabels on different nodes, without blocking scheduling when it can't.
func PreferSpreadAcrossNodes(matchLabels map[string]string) *corev1.Affinity {
	return &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
			Weight: 100,
			PodAffinityTerm: corev1.PodAffinityTerm{
				LabelSelector: &metav1.LabelSelector{MatchLabels: matchLabels},
				TopologyKey:   corev1.LabelHostname,
			},
		}},
	}}
}

// EnsurePodDisruptionBudget lets voluntary evictions take one pod at a time.
// It never blocks a drain: a single replica can still be evicted, and so can
// an unhealthy pod.
func EnsurePodDisruptionBudget(ctx context.Context, c client.Client, namespace, name string, matchLabels map[string]string, owner metav1.OwnerReference) error {
	labels := make(map[string]any, len(matchLabels))
	for key, value := range matchLabels {
		labels[key] = value
	}
	spec := map[string]any{
		"maxUnavailable":             int64(1),
		"selector":                   map[string]any{"matchLabels": labels},
		"unhealthyPodEvictionPolicy": "AlwaysAllow",
	}
	_, err := Apply(ctx, c, ObjectDefinition{GVK: PodDisruptionBudgetGVK(), Name: name, Namespace: namespace, Spec: spec, Owner: &owner})
	return err
}

func PodDisruptionBudgetGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: "policy", Version: "v1", Kind: "PodDisruptionBudget"}
}

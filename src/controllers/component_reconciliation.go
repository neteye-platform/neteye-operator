// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"fmt"
	"sort"
	"time"
)

type componentID string

type componentState string

const (
	identityComponentID      componentID = "identity"
	otelCollectorComponentID componentID = "otel-collector"
	edotGatewayComponentID   componentID = "edot-gateway"

	componentStateReady       componentState = "Ready"
	componentStateProgressing componentState = "Progressing"
	componentStateDegraded    componentState = "Degraded"
	componentStateBlocked     componentState = "Blocked"

	dependencyNotReadyReason = "DependencyNotReady"
)

// componentOperation performs one component reconciliation. Its returned
// error is reserved for adapter and contract failures; operational failures
// are represented by a degraded componentResult.
type componentOperation func() (componentResult, error)

// componentResult is the observation made for one component in a reconciliation pass.
type componentResult struct {
	ID                   componentID
	State                componentState
	Reason               string
	Message              string
	RequeueAfter         time.Duration
	BlockingDependencies []componentID
	// ServesDependants marks a progressing component that is already usable, with only non-essential work pending, so
	// that its dependants do not wait for it.
	ServesDependants bool
	Err              error
}

func readyResult(id componentID, reason, message string) (componentResult, error) {
	if err := validateComponentID(id); err != nil {
		return componentResult{}, err
	}
	return componentResult{ID: id, State: componentStateReady, Reason: reason, Message: message}, nil
}

func progressingResult(id componentID, reason, message string, requeueAfter time.Duration) (componentResult, error) {
	if err := validateComponentID(id); err != nil {
		return componentResult{}, err
	}
	return componentResult{ID: id, State: componentStateProgressing, Reason: reason, Message: message, RequeueAfter: requeueAfter}, nil
}

func degradedResult(id componentID, reason, message string, requeueAfter time.Duration, err error) (componentResult, error) {
	if err := validateComponentID(id); err != nil {
		return componentResult{}, err
	}
	if err == nil {
		return componentResult{}, fmt.Errorf("degraded component result requires an error")
	}
	return componentResult{ID: id, State: componentStateDegraded, Reason: reason, Message: message, RequeueAfter: requeueAfter, Err: err}, nil
}

func blockedResult(id componentID, blocking []componentID, message string, requeueAfter time.Duration) (componentResult, error) {
	if err := validateComponentID(id); err != nil {
		return componentResult{}, err
	}
	if len(blocking) == 0 {
		return componentResult{}, fmt.Errorf("blocked component result requires dependencies")
	}
	return componentResult{
		ID:                   id,
		State:                componentStateBlocked,
		Reason:               dependencyNotReadyReason,
		Message:              message,
		RequeueAfter:         requeueAfter,
		BlockingDependencies: append([]componentID(nil), blocking...),
	}, nil
}

func validateComponentID(id componentID) error {
	if id == "" {
		return fmt.Errorf("component result has empty ID")
	}
	return nil
}

type lifecycleNode struct {
	ID componentID
	// Dependencies must be ready before the node runs, and run before it.
	Dependencies []componentID
	// After only run before the node in a pass: the node does not wait for
	// them to be ready, but it sees what they did in the same pass.
	After []componentID
}

// predecessors returns the nodes that run before the node in a pass: its
// dependencies and the nodes it runs after, each once.
func (node lifecycleNode) predecessors() []componentID {
	seen := make(map[componentID]struct{}, len(node.Dependencies)+len(node.After))
	predecessors := make([]componentID, 0, len(node.Dependencies)+len(node.After))
	for _, id := range append(append([]componentID(nil), node.Dependencies...), node.After...) {
		if _, exists := seen[id]; !exists {
			seen[id] = struct{}{}
			predecessors = append(predecessors, id)
		}
	}
	return predecessors
}

type lifecycleGraph struct {
	nodes map[componentID]lifecycleNode
	order []componentID
}

func newLifecycleGraph(nodes []lifecycleNode) (*lifecycleGraph, error) {
	g := &lifecycleGraph{nodes: make(map[componentID]lifecycleNode, len(nodes))}
	for _, node := range nodes {
		if node.ID == "" {
			return nil, fmt.Errorf("lifecycle node has empty ID")
		}
		if _, exists := g.nodes[node.ID]; exists {
			return nil, fmt.Errorf("duplicate lifecycle node %q", node.ID)
		}
		node.Dependencies = append([]componentID(nil), node.Dependencies...)
		node.After = append([]componentID(nil), node.After...)
		g.nodes[node.ID] = node
	}
	for _, node := range g.nodes {
		seen := make(map[componentID]struct{}, len(node.Dependencies))
		for _, dependency := range node.Dependencies {
			if _, exists := g.nodes[dependency]; !exists {
				return nil, fmt.Errorf("lifecycle node %q depends on unknown node %q", node.ID, dependency)
			}
			if _, exists := seen[dependency]; exists {
				return nil, fmt.Errorf("lifecycle node %q has duplicate dependency %q", node.ID, dependency)
			}
			seen[dependency] = struct{}{}
		}
		after := make(map[componentID]struct{}, len(node.After))
		for _, predecessor := range node.After {
			if _, exists := g.nodes[predecessor]; !exists {
				return nil, fmt.Errorf("lifecycle node %q runs after unknown node %q", node.ID, predecessor)
			}
			if _, exists := after[predecessor]; exists {
				return nil, fmt.Errorf("lifecycle node %q runs after node %q twice", node.ID, predecessor)
			}
			after[predecessor] = struct{}{}
		}
	}
	if err := g.setOrder(); err != nil {
		return nil, err
	}
	return g, nil
}

func (g *lifecycleGraph) setOrder() error {
	remaining := make(map[componentID]int, len(g.nodes))
	dependants := make(map[componentID][]componentID, len(g.nodes))
	for id, node := range g.nodes {
		predecessors := node.predecessors()
		remaining[id] = len(predecessors)
		for _, predecessor := range predecessors {
			dependants[predecessor] = append(dependants[predecessor], id)
		}
	}
	ready := make([]componentID, 0, len(g.nodes))
	for id, count := range remaining {
		if count == 0 {
			ready = append(ready, id)
		}
	}
	for len(ready) > 0 {
		sort.Slice(ready, func(i, j int) bool { return ready[i] < ready[j] })
		id := ready[0]
		ready = ready[1:]
		g.order = append(g.order, id)
		for _, dependent := range dependants[id] {
			remaining[dependent]--
			if remaining[dependent] == 0 {
				ready = append(ready, dependent)
			}
		}
	}
	if len(g.order) != len(g.nodes) {
		return fmt.Errorf("lifecycle graph contains a cycle")
	}
	return nil
}

func (g *lifecycleGraph) orderedNodes() []lifecycleNode {
	nodes := make([]lifecycleNode, 0, len(g.order))
	for _, id := range g.order {
		node := g.nodes[id]
		node.Dependencies = append([]componentID(nil), node.Dependencies...)
		node.After = append([]componentID(nil), node.After...)
		nodes = append(nodes, node)
	}
	return nodes
}

// eligible returns every node that is not blocked by a direct dependency.
// Missing dependency results are not ready, while ready nodes remain eligible
// so that callers can observe and reconcile them on every complete pass.
func (g *lifecycleGraph) eligible(results map[componentID]componentResult) []lifecycleNode {
	eligible := make([]lifecycleNode, 0, len(g.nodes))
	for _, node := range g.orderedNodes() {
		if len(blockingDependenciesForNode(node, results)) == 0 {
			eligible = append(eligible, node)
		}
	}
	return eligible
}

// blockingDependencies returns the direct dependencies that are not ready.
// Asking about a component outside the graph is an error, not an eligible root.
func (g *lifecycleGraph) blockingDependencies(id componentID, results map[componentID]componentResult) ([]componentID, error) {
	node, exists := g.nodes[id]
	if !exists {
		return nil, fmt.Errorf("unknown lifecycle node %q", id)
	}
	return blockingDependenciesForNode(node, results), nil
}

func blockingDependenciesForNode(node lifecycleNode, results map[componentID]componentResult) []componentID {
	blocking := make([]componentID, 0, len(node.Dependencies))
	for _, dependency := range node.Dependencies {
		if !isReadyEquivalent(results[dependency]) {
			blocking = append(blocking, dependency)
		}
	}
	return blocking
}

func isReadyEquivalent(result componentResult) bool {
	return result.State == componentStateReady || (result.State == componentStateProgressing && result.ServesDependants)
}

// runComponentOperations executes a complete lifecycle graph synchronously in
// deterministic topological order. It validates the operation contract before
// executing any operation, so mismatches are systemic failures.
func runComponentOperations(g *lifecycleGraph, operations map[componentID]componentOperation) (map[componentID]componentResult, error) {
	if len(operations) != len(g.nodes) {
		return nil, fmt.Errorf("component operations do not match lifecycle graph")
	}
	for id, operation := range operations {
		if _, exists := g.nodes[id]; !exists || operation == nil {
			return nil, fmt.Errorf("component operation %q does not match lifecycle graph", id)
		}
	}

	results := make(map[componentID]componentResult, len(g.nodes))
	for _, node := range g.orderedNodes() {
		blocking := blockingDependenciesForNode(node, results)
		if len(blocking) > 0 {
			result, err := blockedResult(node.ID, blocking, "waiting for dependencies: "+componentIDsMessage(blocking), 0)
			if err != nil {
				return nil, fmt.Errorf("construct blocked result for %q: %w", node.ID, err)
			}
			results[node.ID] = result
			continue
		}
		result, err := operations[node.ID]()
		if err != nil {
			return nil, fmt.Errorf("reconcile component %q: %w", node.ID, err)
		}
		if err := validateOperationResult(node.ID, result); err != nil {
			return nil, err
		}
		results[node.ID] = result
	}
	return results, nil
}

func validateOperationResult(id componentID, result componentResult) error {
	if result.ID != id {
		return fmt.Errorf("component operation %q returned result for %q", id, result.ID)
	}
	if result.RequeueAfter < 0 {
		return fmt.Errorf("component operation %q returned negative requeue delay", id)
	}
	switch result.State {
	case componentStateReady, componentStateProgressing, componentStateDegraded, componentStateBlocked:
	default:
		return fmt.Errorf("component operation %q returned invalid state %q", id, result.State)
	}
	if result.State != componentStateDegraded && result.Err != nil {
		return fmt.Errorf("component operation %q returned error for non-degraded result", id)
	}
	if result.State == componentStateDegraded && result.Err == nil {
		return fmt.Errorf("component operation %q returned degraded result without error", id)
	}
	if result.ServesDependants && result.State != componentStateProgressing {
		return fmt.Errorf("component operation %q marked a %s result as serving its dependants", id, result.State)
	}
	if result.State != componentStateBlocked && len(result.BlockingDependencies) != 0 {
		return fmt.Errorf("component operation %q returned blocking dependencies for non-blocked result", id)
	}
	if result.State == componentStateBlocked {
		if result.Reason != dependencyNotReadyReason {
			return fmt.Errorf("component operation %q returned blocked result with reason %q", id, result.Reason)
		}
		if len(result.BlockingDependencies) == 0 {
			return fmt.Errorf("component operation %q returned blocked result without dependencies", id)
		}
		seen := make(map[componentID]struct{}, len(result.BlockingDependencies))
		for _, blocker := range result.BlockingDependencies {
			if err := validateComponentID(blocker); err != nil {
				return fmt.Errorf("component operation %q returned invalid blocking dependency: %w", id, err)
			}
			if _, exists := seen[blocker]; exists {
				return fmt.Errorf("component operation %q returned duplicate blocking dependency %q", id, blocker)
			}
			seen[blocker] = struct{}{}
		}
	}
	return nil
}

func componentIDsMessage(ids []componentID) string {
	message := ""
	for i, id := range ids {
		if i > 0 {
			message += ", "
		}
		message += string(id)
	}
	return message
}

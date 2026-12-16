// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TotalSlots is the number of hash slots of a Redis Cluster.
const TotalSlots = 16384

// topologySeparator separates the outputs of the commands GetTopology runs in a single exec.
const topologySeparator = "--redkey-e2e--"

// RedisPodState is the live state of one Redis pod, as reported by the pod's own Redis node.
type RedisPodState struct {
	Pod      string
	Ordinal  int
	Revision string // controller-revision-hash label of the pod
	// Myself is the node's own CLUSTER NODES entry; Nodes is its whole CLUSTER NODES view.
	Myself       ClusterNode
	Nodes        []ClusterNode
	ClusterState string // cluster_state of CLUSTER INFO
	MasterLinkUp bool   // master_link_status:up of INFO replication (replicas only)
}

// IsSlotOwner returns true if the node is a primary that owns slots.
func (s RedisPodState) IsSlotOwner() bool {
	return s.Myself.IsPrimary() && len(s.Myself.OwnedSlots()) > 0
}

// SlotRange returns the slots and slot ranges owned by the node, joined by commas.
func (s RedisPodState) SlotRange() string {
	return strings.Join(s.Myself.OwnedSlots(), ",")
}

// Topology is the role layout of a cluster's live Redis pods, read from each node's own view. It
// does not assume any relation between StatefulSet ordinals and roles.
type Topology struct {
	UpdateRevision string
	Pods           []RedisPodState // sorted by ordinal
}

// GetTopology reads the topology of the running, non-terminating Redis pods of a cluster: one exec
// per pod (CLUSTER NODES, CLUSTER INFO and INFO replication), run in parallel.
func GetTopology(ctx context.Context, c client.Client, namespace, clusterName string) (*Topology, error) {
	sts := &appsv1.StatefulSet{}
	if err := c.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: namespace}, sts); err != nil {
		return nil, fmt.Errorf("getting StatefulSet %s: %w", clusterName, err)
	}
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(namespace),
		client.MatchingLabels(RedisPodLabels(clusterName))); err != nil {
		return nil, fmt.Errorf("listing Redis pods: %w", err)
	}

	var live []corev1.Pod
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning {
			live = append(live, pod)
		}
	}
	states := make([]RedisPodState, len(live))
	errs := make([]error, len(live))
	var wg sync.WaitGroup
	for i := range live {
		wg.Go(func() { states[i], errs[i] = readPodState(ctx, live[i]) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	slices.SortFunc(states, func(a, b RedisPodState) int { return a.Ordinal - b.Ordinal })
	return &Topology{UpdateRevision: sts.Status.UpdateRevision, Pods: states}, nil
}

func readPodState(ctx context.Context, pod corev1.Pod) (RedisPodState, error) {
	cmd := fmt.Sprintf("redis-cli cluster nodes && echo %[1]s && redis-cli cluster info && echo %[1]s && "+
		"redis-cli info replication", topologySeparator)
	stdout, _, err := ExecInPodContext(ctx, pod.Namespace, pod.Name, "", cmd)
	if err != nil {
		return RedisPodState{}, err
	}
	sections := strings.Split(stdout, topologySeparator)
	if len(sections) != 3 {
		return RedisPodState{}, fmt.Errorf("unexpected output from %s: %q", pod.Name, stdout)
	}
	state := RedisPodState{
		Pod:          pod.Name,
		Ordinal:      podOrdinal(pod.Name),
		Revision:     pod.Labels[appsv1.ControllerRevisionHashLabelKey],
		Nodes:        ParseClusterNodes(sections[0]),
		ClusterState: ParseClusterInfo(sections[1]).State,
		MasterLinkUp: strings.Contains(sections[2], "master_link_status:up"),
	}
	for _, n := range state.Nodes {
		if strings.Contains(n.Flags, "myself") {
			state.Myself = n
		}
	}
	if state.Myself.ID == "" {
		return RedisPodState{}, fmt.Errorf("CLUSTER NODES of %s has no myself entry", pod.Name)
	}
	return state, nil
}

func podOrdinal(podName string) int {
	ordinal, err := strconv.Atoi(podName[strings.LastIndex(podName, "-")+1:])
	if err != nil {
		return -1
	}
	return ordinal
}

// Pod returns the state of the given pod.
func (t *Topology) Pod(name string) (RedisPodState, bool) {
	for _, s := range t.Pods {
		if s.Pod == name {
			return s, true
		}
	}
	return RedisPodState{}, false
}

// SlotOwners returns the primaries that own slots, by ordinal.
func (t *Topology) SlotOwners() []RedisPodState {
	var owners []RedisPodState
	for _, s := range t.Pods {
		if s.IsSlotOwner() {
			owners = append(owners, s)
		}
	}
	return owners
}

// ReplicasOf returns the pods replicating the node with the given ID, by ordinal.
func (t *Topology) ReplicasOf(nodeID string) []RedisPodState {
	var replicas []RedisPodState
	for _, s := range t.Pods {
		if s.Myself.IsReplica() && s.Myself.MasterID == nodeID {
			replicas = append(replicas, s)
		}
	}
	return replicas
}

// OwnerOf returns the slot owner whose slot range is exactly slotRange.
func (t *Topology) OwnerOf(slotRange string) (RedisPodState, bool) {
	for _, s := range t.SlotOwners() {
		if s.SlotRange() == slotRange {
			return s, true
		}
	}
	return RedisPodState{}, false
}

// SlotRanges returns the slot ranges of the slot owners, sorted: the per-shard slot layout,
// regardless of which pod serves each shard.
func (t *Topology) SlotRanges() []string {
	owners := t.SlotOwners()
	ranges := make([]string, 0, len(owners))
	for _, s := range owners {
		ranges = append(ranges, s.SlotRange())
	}
	slices.Sort(ranges)
	return ranges
}

// String summarizes the topology, e.g. "c-0 master [0-5460] epoch=1 rev=abc; c-3 replica-of c-0 link=up ...".
func (t *Topology) String() string {
	podByID := map[string]string{}
	for _, s := range t.Pods {
		podByID[s.Myself.ID] = s.Pod
	}
	parts := make([]string, 0, len(t.Pods))
	for _, s := range t.Pods {
		var desc string
		switch {
		case s.Myself.IsReplica():
			master := podByID[s.Myself.MasterID]
			if master == "" {
				master = s.Myself.MasterID
			}
			desc = fmt.Sprintf("%s replica-of %s link-up=%t", s.Pod, master, s.MasterLinkUp)
		default:
			desc = fmt.Sprintf("%s master [%s] epoch=%d", s.Pod, s.SlotRange(), s.Myself.ConfigEpoch)
		}
		parts = append(parts, fmt.Sprintf("%s rev=%s state=%s", desc, s.Revision, s.ClusterState))
	}
	return fmt.Sprintf("updateRevision=%s: %s", t.UpdateRevision, strings.Join(parts, "; "))
}

// VerifyRoleTopology checks the role layout of a cluster without assuming which ordinal holds
// which role: exactly primaries slot-owning primaries covering the 16384 slots, each with exactly
// replicasPerPrimary linked replicas (master_link_status:up), no other node, no open slot, every
// node reporting cluster_state:ok and a full view of the cluster with no node flagged fail or
// fail?, and every pod on the StatefulSet's update revision.
func VerifyRoleTopology(
	ctx context.Context, c client.Client, namespace, clusterName string, primaries, replicasPerPrimary int,
) error {
	t, err := GetTopology(ctx, c, namespace, clusterName)
	if err != nil {
		return err
	}
	if err := t.Verify(primaries, replicasPerPrimary); err != nil {
		return fmt.Errorf("%w (topology: %s)", err, t)
	}
	return nil
}

// Verify checks the topology as described by VerifyRoleTopology.
func (t *Topology) Verify(primaries, replicasPerPrimary int) error {
	total := primaries * (1 + replicasPerPrimary)
	if len(t.Pods) != total {
		return fmt.Errorf("%d running Redis pods, expected %d", len(t.Pods), total)
	}
	for _, s := range t.Pods {
		if err := s.verifyView(t.UpdateRevision, total); err != nil {
			return err
		}
	}

	owners := t.SlotOwners()
	if len(owners) != primaries {
		return fmt.Errorf("%d slot-owning primaries, expected %d", len(owners), primaries)
	}
	slots := 0
	linked := 0
	for _, owner := range owners {
		slots += owner.Myself.SlotCount()
		replicas := t.ReplicasOf(owner.Myself.ID)
		if len(replicas) != replicasPerPrimary {
			return fmt.Errorf("primary %s has %d replicas, expected %d", owner.Pod, len(replicas), replicasPerPrimary)
		}
		for _, r := range replicas {
			if !r.MasterLinkUp {
				return fmt.Errorf("replica %s of %s has no master_link_status:up", r.Pod, owner.Pod)
			}
		}
		linked += len(replicas)
	}
	if slots != TotalSlots {
		return fmt.Errorf("slot owners cover %d slots, expected %d", slots, TotalSlots)
	}
	if linked+len(owners) != total {
		return fmt.Errorf("%d pods are neither slot owners nor their replicas", total-linked-len(owners))
	}
	return nil
}

// verifyView checks the pod's own state and its view of the other nodes.
func (s RedisPodState) verifyView(updateRevision string, total int) error {
	if s.Revision != updateRevision {
		return fmt.Errorf("pod %s is on revision %q, expected the update revision %q",
			s.Pod, s.Revision, updateRevision)
	}
	if s.ClusterState != "ok" {
		return fmt.Errorf("pod %s reports cluster_state %q", s.Pod, s.ClusterState)
	}
	if open := s.Myself.OpenSlots(); len(open) > 0 {
		return fmt.Errorf("pod %s has open slots %v", s.Pod, open)
	}
	if len(s.Nodes) != total {
		return fmt.Errorf("pod %s knows %d nodes, expected %d", s.Pod, len(s.Nodes), total)
	}
	for _, n := range s.Nodes {
		if n.IsFailing() || (!n.IsPrimary() && !n.IsReplica()) {
			return fmt.Errorf("pod %s sees node %s %s:%d with flags %q", s.Pod, n.ID, n.IP, n.Port, n.Flags)
		}
	}
	return nil
}

// ReadClusterKeys returns the keys matching pattern, with their values, served by the slot-owning
// primaries of the cluster.
func ReadClusterKeys(ctx context.Context, c client.Client, namespace, clusterName, pattern string) (
	map[string]string, error,
) {
	t, err := GetTopology(ctx, c, namespace, clusterName)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for _, owner := range t.SlotOwners() {
		nodeValues, err := ReadNodeKeys(namespace, owner.Pod, pattern)
		if err != nil {
			return nil, err
		}
		for k, v := range nodeValues {
			values[k] = v
		}
	}
	return values, nil
}

// MissingIndexes returns the indexes, among the given ones, whose key prefix:i values does not hold with the value i.
func MissingIndexes(values map[string]string, prefix string, indexes []int) []int {
	var missing []int
	for _, i := range indexes {
		if values[KeyName(prefix, i)] != strconv.Itoa(i) {
			missing = append(missing, i)
		}
	}
	return missing
}

// MissingKeys returns the keys prefix:i, for each index, that values does not hold with the value i.
func MissingKeys(values map[string]string, prefix string, indexes []int) []string {
	missingIndexes := MissingIndexes(values, prefix, indexes)
	missing := make([]string, 0, len(missingIndexes))
	for _, i := range missingIndexes {
		missing = append(missing, KeyName(prefix, i))
	}
	return missing
}

// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"math/rand"
	"testing"

	"github.com/inditextech/redkey-operator/test/chaos/framework"
	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

func shard(primary, replica, id string, slots string, replicated bool) []e2e.RedisPodState {
	pods := []e2e.RedisPodState{{
		Pod: primary, ClusterState: "ok",
		Myself: e2e.ClusterNode{ID: id, Flags: "myself,master", MasterID: "-", Slots: []string{slots}},
	}}
	if replicated {
		pods = append(pods, e2e.RedisPodState{
			Pod: replica, ClusterState: "ok", MasterLinkUp: true,
			Myself: e2e.ClusterNode{ID: id + "r", Flags: "myself,slave", MasterID: id},
		})
	}
	return pods
}

// emptyVictims counts the faults, over every kind and many draws, that name a pod that does not exist.
func emptyVictims(topology *e2e.Topology) int {
	empty := 0
	for seed := range int64(100) {
		rng := rand.New(rand.NewSource(seed))
		for kind := range faultKinds + abruptFaultKinds {
			for _, victim := range planFault(rng, topology, kind).victims {
				if victim == "" {
					empty++
				}
			}
		}
	}
	return empty
}

// redkey-operator#192: the soak plans a fault from the topology on which it found every shard redundant, because a
// scale-up gives its new primary slots before it has a replica, and a fault planned from such a topology can name a
// replica that does not exist.
func TestPlanFaultFromARedundantTopologyNamesEveryVictim(t *testing.T) {
	redundant := &e2e.Topology{}
	redundant.Pods = append(redundant.Pods, shard("c-0", "c-3", "p0", "0-8000", true)...)
	redundant.Pods = append(redundant.Pods, shard("c-1", "c-4", "p1", "8001-16383", true)...)
	if !framework.EveryShardRedundant(redundant) {
		t.Fatal("the topology is not redundant")
	}
	if got := emptyVictims(redundant); got != 0 {
		t.Errorf("%d faults planned from a redundant topology name no pod", got)
	}

	growing := &e2e.Topology{Pods: append([]e2e.RedisPodState{}, redundant.Pods...)}
	growing.Pods = append(growing.Pods, shard("c-2", "", "p2", "16000-16383", false)...)
	growing.Pods[0].Myself.Slots = []string{"0-7999"}
	if framework.EveryShardRedundant(growing) {
		t.Fatal("the topology of a scale-up is redundant")
	}
	if emptyVictims(growing) == 0 {
		t.Error("no fault named an empty victim in the topology of a scale-up: the readiness check would not be needed")
	}
}

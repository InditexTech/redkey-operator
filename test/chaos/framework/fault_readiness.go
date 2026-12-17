// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import e2e "github.com/inditextech/redkey-operator/test/e2e/framework"

// EveryShardRedundant reports whether every slot owner of the topology has at least one replica linked to it: the
// condition under which a pod may be deleted without taking the last valid copy of a shard.
func EveryShardRedundant(t *e2e.Topology) bool {
	owners := t.SlotOwners()
	if len(owners) == 0 {
		return false
	}
	for _, owner := range owners {
		linked := false
		for _, r := range t.ReplicasOf(owner.Myself.ID) {
			linked = linked || r.MasterLinkUp
		}
		if !linked {
			return false
		}
	}
	return true
}

// EveryShardServed reports whether, in the topology, every pod answers, every node sees the cluster as ok and the
// slot owners cover all the slots: the condition under which a primary may be lost in a cluster without replicas,
// where there is no second copy to wait for and the previous fault has to be over.
func EveryShardServed(t *e2e.Topology) bool {
	slots := 0
	for _, p := range t.Pods {
		if p.ClusterState != "ok" {
			return false
		}
		if p.Myself.IsPrimary() {
			slots += p.Myself.SlotCount()
		}
	}
	return slots == e2e.TotalSlots
}

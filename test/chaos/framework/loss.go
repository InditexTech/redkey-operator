// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"slices"
	"strings"

	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// SlotsOwnedBy returns the slots that any of the views lists for the node with the given ID, in order and
// once each. A cluster without replicas loses what a primary holds when the primary is lost, and the primary
// may have got slots in the last moments (a rebalance or a scale hands them over): the node that handed them
// over knows at once, the others learn it by gossip, so the slots are what the views of all the survivors say
// together and not what one of them says.
func SlotsOwnedBy(nodeID string, views [][]e2e.ClusterNode) []int {
	seen := map[int]bool{}
	for _, view := range views {
		for _, n := range view {
			if n.ID != nodeID {
				continue
			}
			for _, slot := range ExpandSlotRanges(n.OwnedSlots()) {
				seen[slot] = true
			}
		}
	}
	slots := make([]int, 0, len(seen))
	for slot := range seen {
		slots = append(slots, slot)
	}
	slices.Sort(slots)
	return slots
}

// NodeCannotReceiveSlots reports whether the views show that the node can get no more slots: one of them lists it
// as failing, or none of them lists it any more (it was forgotten). With no view at all it says no, because
// nothing is known.
func NodeCannotReceiveSlots(nodeID string, views [][]e2e.ClusterNode) bool {
	if len(views) == 0 {
		return false
	}
	listed := false
	for _, view := range views {
		for _, n := range view {
			if n.ID != nodeID {
				continue
			}
			listed = true
			if strings.Contains(n.Flags, "fail") {
				return true
			}
		}
	}
	return !listed
}

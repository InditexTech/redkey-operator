// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"fmt"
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

// rebalanceThresholdPct is the imbalance that Robin leaves alone: it calls a cluster balanced when every primary owns
// the share of the cluster within 2 %.
const rebalanceThresholdPct = 2

// SlotsBalanced returns an error that names the primaries whose slots are not within the threshold of Robin's
// rebalance of the share of the cluster, which is what a rebalance in progress looks like: Robin starts one when
// it has covered the slots of a lost primary, and the slots that it hands to the empty primary are lost with it if
// it is lost before they are all there. counts are the slots of each primary that owns some. It is the check of
// health.balanced in redkey-robin, so a cluster that Robin thinks balanced is one for the soak too.
func SlotsBalanced(counts []int) error {
	if len(counts) == 0 {
		return fmt.Errorf("no primary owns slots")
	}
	share := (e2e.TotalSlots + len(counts) - 1) / len(counts)
	maximum := share + share*rebalanceThresholdPct/100
	minimum := share - share*rebalanceThresholdPct/100
	var off []string
	for i, n := range counts {
		if n < minimum || n > maximum {
			off = append(off, fmt.Sprintf("primary %d owns %d", i, n))
		}
	}
	if len(off) > 0 {
		return fmt.Errorf("the slots are not balanced between %d primaries (%d to %d each): %s",
			len(counts), minimum, maximum, strings.Join(off, ", "))
	}
	return nil
}

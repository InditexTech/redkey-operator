// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"slices"
	"testing"

	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

func clusterNode(id, flags string, slots ...string) e2e.ClusterNode {
	return e2e.ClusterNode{ID: id, Flags: flags, Slots: slots}
}

// The node that handed slots to the victim knows at once, and the others have not heard yet (redkey-operator#172).
func TestSlotsOwnedByIsTheUnionOfWhatEveryViewSays(t *testing.T) {
	source := []e2e.ClusterNode{
		clusterNode("source", "myself,master", "0-2"),
		clusterNode("victim", "master", "5", "6400-6402", "[7->-x]"),
	}
	lagging := []e2e.ClusterNode{
		clusterNode("lagging", "myself,master", "3-4"),
		clusterNode("victim", "master", "5"),
		clusterNode("other", "master", "9000"),
	}

	got := SlotsOwnedBy("victim", [][]e2e.ClusterNode{lagging, source})

	if want := []int{5, 6400, 6401, 6402}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v: the slots of the lagging view and of the source, and no open slot", got, want)
	}
	if got := SlotsOwnedBy("nobody", [][]e2e.ClusterNode{lagging, source}); len(got) != 0 {
		t.Errorf("a node that no view lists owns no slots, got %v", got)
	}
}

func TestNodeCannotReceiveSlots(t *testing.T) {
	alive := []e2e.ClusterNode{clusterNode("victim", "master", "0-5")}
	flagged := []e2e.ClusterNode{clusterNode("victim", "master,fail", "0-5")}
	forgotten := []e2e.ClusterNode{clusterNode("other", "myself,master", "6-9")}

	if NodeCannotReceiveSlots("victim", [][]e2e.ClusterNode{alive, alive}) {
		t.Error("a node that every view lists as alive can still get slots")
	}
	if !NodeCannotReceiveSlots("victim", [][]e2e.ClusterNode{alive, flagged}) {
		t.Error("a node that one view lists as failing gets no more slots")
	}
	if !NodeCannotReceiveSlots("victim", [][]e2e.ClusterNode{forgotten, forgotten}) {
		t.Error("a node that no view lists any more is gone")
	}
	if NodeCannotReceiveSlots("victim", nil) {
		t.Error("with no view at all nothing is known")
	}
	// A victim that carries nofailover is not failing: it can still get slots (redkey-operator#282).
	kept := []e2e.ClusterNode{clusterNode("victim", "master,nofailover", "0-5")}
	if NodeCannotReceiveSlots("victim", [][]e2e.ClusterNode{kept, kept}) {
		t.Error("a node that carries nofailover is not a failing node")
	}
}

// The share of a primary is what Robin's health check calls balanced (2 % of the share), and a rebalance in progress is
// not: it is the state in which the next fault of a lossy soak would hit a primary that is being handed slots
// (redkey-operator#278, 4627 of 5461 slots in run 52095747618).
func TestSlotsBalanced(t *testing.T) {
	for name, tc := range map[string]struct {
		counts []int
		ok     bool
	}{
		"even split of three":             {[]int{5462, 5461, 5461}, true},
		"within the threshold":            {[]int{5500, 5440, 5444}, true},
		"a rebalance in progress":         {[]int{4627, 5461, 6296}, false},
		"a primary that has no slots yet": {[]int{8192, 8192, 0}, false},
		"even split of four":              {[]int{4096, 4096, 4096, 4096}, true},
		"no primary":                      {nil, false},
	} {
		if err := SlotsBalanced(tc.counts); (err == nil) != tc.ok {
			t.Errorf("%s: SlotsBalanced(%v) = %v, want ok=%v", name, tc.counts, err, tc.ok)
		}
	}
}

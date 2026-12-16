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
}

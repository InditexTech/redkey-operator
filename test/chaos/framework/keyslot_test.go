// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"slices"
	"testing"
)

func TestKeySlot(t *testing.T) {
	// The slots that CLUSTER KEYSLOT answers, from the Redis documentation.
	for key, want := range map[string]int{
		"foo":                  12182,
		"somekey":              11058,
		"{foo}bar":             12182,
		"bar{foo}":             12182,
		"{foo}":                12182,
		"{}foo":                KeySlot("{}foo"), // an empty tag hashes the whole key
		"{foo":                 KeySlot("{foo"),
		"{user1000}.following": KeySlot("{user1000}.followers"),
		"foo{{bar}}zap":        KeySlot("{bar"),
		"foo{bar}{zap}":        KeySlot("bar"),
		"ctl:0":                KeySlot("ctl:0"),
	} {
		if got := KeySlot(key); got != want {
			t.Errorf("KeySlot(%q) = %d, want %d", key, got, want)
		}
	}
	if KeySlot("{}foo") == KeySlot("foo") {
		t.Error("an empty tag must hash the whole key, not the part after it")
	}
}

func TestExpandSlotRanges(t *testing.T) {
	got := ExpandSlotRanges([]string{"0-2", "7", "[9->-abc]", "x-3", "10-11"})
	if want := []int{0, 1, 2, 7, 10, 11}; !slices.Equal(got, want) {
		t.Errorf("ExpandSlotRanges = %v, want %v", got, want)
	}
}

// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"strconv"
	"strings"

	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// crc16 is the CRC16 (XMODEM) that Redis Cluster uses to hash keys into slots.
func crc16(data []byte) uint16 {
	var crc uint16
	for _, b := range data {
		crc ^= uint16(b) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// KeySlot returns the hash slot of a key, as CLUSTER KEYSLOT does: only the part between the first
// "{" and the first "}" after it is hashed, when it is not empty.
func KeySlot(key string) int {
	if open := strings.IndexByte(key, '{'); open >= 0 {
		if end := strings.IndexByte(key[open+1:], '}'); end > 0 {
			key = key[open+1 : open+1+end]
		}
	}
	return int(crc16([]byte(key))) % e2e.TotalSlots
}

// ExpandSlotRanges returns the slots of the entries of a CLUSTER NODES line ("100" or "0-5460").
// An entry that is not a slot or a range is skipped.
func ExpandSlotRanges(ranges []string) []int {
	var slots []int
	for _, r := range ranges {
		start, end, isRange := strings.Cut(r, "-")
		first, err := strconv.Atoi(start)
		if err != nil {
			continue
		}
		last := first
		if isRange {
			if last, err = strconv.Atoi(end); err != nil {
				continue
			}
		}
		for s := first; s <= last; s++ {
			slots = append(slots, s)
		}
	}
	return slots
}

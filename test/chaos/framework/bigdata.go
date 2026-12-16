// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// The bigdata variant of the specs for clusters with replicas holds a dataset that is large enough for what
// depends on its size (the synchronization of a replica, the migration of slots, the fork, the time a shard
// stays without a second copy) to take long enough to be seen. The size is the data that each primary holds
// in a cluster of three primaries; it does not change with the number of primaries, so a cluster that grows
// to four holds less on each and one that shrinks back to three holds the same again.
const (
	// DefaultBallastKeys and DefaultBallastSize are the data without TTL of the regular specs: 60 000 keys
	// of 1 KiB, about 60 MB in all.
	DefaultBallastKeys = 60000
	DefaultBallastSize = 1024
	// DefaultBigdataMiB is the data per primary of the bigdata variant when EnvBigdataMiB is unset. Six pods
	// hold it (three primaries and a replica each) and a reserve of an upgrade two more, plus the copy on
	// write of the fork: it fits a hosted runner, and a larger one is for a bigger machine.
	DefaultBigdataMiB = 256
	// bigdataBaseMiB is the data per primary at which the recovery timeouts are the regular ones; with more,
	// they grow in proportion (BigdataTimeoutFactor).
	bigdataBaseMiB = 256
	// BigdataReferencePrimaries is the number of primaries that the size per primary refers to.
	BigdataReferencePrimaries = 3
	// bigdataLoadHeadroomMiB is what a node keeps free, besides the data, for the keys with TTL of the k6
	// load, which is what volatile-lru evicts.
	bigdataLoadHeadroomMiB = 140
)

// IntFromEnv returns the positive integer in the environment variable, or def when it is unset or is not one.
func IntFromEnv(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// BallastKeys returns how many keys without TTL the regular specs write before each spec.
func BallastKeys() int { return IntFromEnv(EnvBallastKeys, DefaultBallastKeys) }

// BallastSize returns the size in bytes of the value of each of those keys.
func BallastSize() int { return IntFromEnv(EnvBallastSize, DefaultBallastSize) }

// BigdataMiB returns the data that each primary holds in the bigdata variant, in MiB.
func BigdataMiB() int { return IntFromEnv(EnvBigdataMiB, DefaultBigdataMiB) }

// BigdataBallastKeys returns how many keys with values of valueSize bytes hold about perPrimaryMiB on each of
// BigdataReferencePrimaries primaries.
func BigdataBallastKeys(perPrimaryMiB, valueSize int) int {
	return perPrimaryMiB * BigdataReferencePrimaries * 1024 * 1024 / valueSize
}

// BigdataTimeoutFactor is what the recovery timeouts are multiplied by with perPrimaryMiB of data on each
// primary: 1 up to the base size, and in proportion above it.
func BigdataTimeoutFactor(perPrimaryMiB int) float64 {
	return max(1, float64(perPrimaryMiB)/bigdataBaseMiB)
}

// BigdataMaxmemoryMiB returns the maxmemory of a node that holds perPrimaryMiB of data: the keys and their
// overhead (about a tenth more) and the room for the load with TTL.
func BigdataMaxmemoryMiB(perPrimaryMiB int) int {
	return perPrimaryMiB*11/10 + bigdataLoadHeadroomMiB
}

// BigdataClusterOptions is ReplicatedClusterOptions for a cluster whose primaries hold perPrimaryMiB of data:
// the maxmemory of the nodes follows it, and their memory limit leaves the same again for the copy on write
// of the fork of a full synchronization under load.
func BigdataClusterOptions(
	name, namespace string, primaries, replicasPerPrimary int32, perPrimaryMiB int,
) ClusterOptions {
	opts := ReplicatedClusterOptions(name, namespace, primaries, replicasPerPrimary, false)
	maxmemory := BigdataMaxmemoryMiB(perPrimaryMiB)
	opts.Config = strings.Replace(opts.Config, "maxmemory 200mb", fmt.Sprintf("maxmemory %dmb", maxmemory), 1)
	opts.RedisResources.Limits[corev1.ResourceMemory] = resource.MustParse(fmt.Sprintf("%dMi", 2*maxmemory))
	opts.RedisResources.Requests[corev1.ResourceMemory] = resource.MustParse(fmt.Sprintf("%dMi", perPrimaryMiB))
	return opts
}

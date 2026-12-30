// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// ClientLimitsMode is what a spec does when the client probe saw more than its limits.
type ClientLimitsMode string

const (
	// LimitsEnforce fails the spec.
	LimitsEnforce ClientLimitsMode = "enforce"
	// LimitsWarn logs the excess and lets the spec pass, to calibrate new limits.
	LimitsWarn ClientLimitsMode = "warn"
	// LimitsOff skips the check.
	LimitsOff ClientLimitsMode = "off"
)

// DefaultNodeTimeout is the cluster-node-timeout Robin renders when the Redkey does not set one, used
// when the value cannot be read from a Redis node.
const DefaultNodeTimeout = 5 * time.Second

// ClientLimits bounds what a client may see during a window of a spec: the fault (or operation) and
// the recovery from it. They are relative to the cluster-node-timeout because that is what decides
// how long the slots of a lost primary stay unavailable, so they hold for any value of it.
type ClientLimits struct {
	// Gap is the longest time without an acknowledged write, in node timeouts.
	Gap float64
	// FailedBase and FailedPerFault bound the writes that did not reply OK: a fixed number, plus one
	// allowance for each fault injected in the window.
	FailedBase     int
	FailedPerFault int
	// Streak is the longest run of consecutive failed writes.
	Streak int
	// FailedRatio, when it is not zero, bounds the fraction of the writes that failed instead of their
	// number: it is meant for runs that last long and mix many faults.
	FailedRatio float64
	// Recovery bounds how long the window takes to recover, which the client limits do not say: a recovery
	// that takes minutes can fail few writes (#160).
	Recovery RecoveryBounds
}

// The failed writes in a row of a cluster without replicas. While a primary is lost the cluster refuses writes
// with CLUSTERDOWN, which a node answers at once, so the writes of the probe fail up to fifteen times a second
// and the number in a row is the length of the outage times that: 60 in the 14 s of a primary that was killed.
// The gap is what bounds the outage, so the limit is what the gap allows at that rate (15 s for a persistent
// cluster, 25 s for an ephemeral one); a lower one fails a run for how fast the writes fail and not for how
// long they did.
const (
	noReplicaStreak     = 225
	noReplicaLostStreak = 375
)

// The limits of the kinds of window the specs have. They were calibrated with what the probe saw on
// Kind in five runs of the whole group, and of the abrupt faults, and adjusted with the runs of the
// whole suite on a hosted runner (see docs/chaos-testing.md): no window used more than 70 % of its
// limit. The probe's writes block for up to 5 s when a node does not answer, so the gaps it reports come
// in steps of about 5 s: one step is a lost primary that is failed over, two are the worst case seen,
// and a third one is what the limits are there to catch.
var (
	// LimitsReplicaFault is for a window in which no primary is lost: a replica, Robin or the
	// operator is deleted, or an operation runs that moves no primary out of service. Clients should
	// hardly notice it.
	LimitsReplicaFault = ClientLimits{
		Gap: 0.5, FailedBase: 4, FailedPerFault: 2, Streak: 3,
		Recovery: RecoveryBounds{Back: 8, Waited: 6.5, Exposure: 8, PerFault: true},
	}
	// LimitsAbruptReplicaFault is for a window in which an abrupt fault hits a replica: the OOM kill
	// of a container is heavy for the node (it fills the memory of the pod first), and the probe may
	// be waiting on the node it hit, so the gap is longer than for a replica that is deleted.
	LimitsAbruptReplicaFault = ClientLimits{
		Gap: 1, FailedBase: 2, FailedPerFault: 2, Streak: 2,
		Recovery: RecoveryBounds{Back: 8, Waited: 6.5, Exposure: 8, PerFault: true},
	}
	// LimitsPrimaryFault is for a window in which a primary is lost: its slots are unavailable until
	// the cluster fails them over to a replica.
	LimitsPrimaryFault = ClientLimits{
		Gap: 3, FailedBase: 2, FailedPerFault: 26, Streak: 6,
		Recovery: RecoveryBounds{Back: 5.5, Waited: 4.5, Exposure: 5.5, PerFault: true},
	}
	// LimitsPlannedHandover is for a window in which pods are evicted from a cluster whose primaries hand their
	// shards over before they stop: clients are redirected, and at most the write that was on its way to the pod
	// that goes away fails.
	LimitsPlannedHandover = ClientLimits{
		Gap: 1, FailedBase: 1, FailedPerFault: 1, Streak: 2,
		Recovery: RecoveryBounds{Back: 5.5, Waited: 4.5, Exposure: 5.5, PerFault: true},
	}
	// LimitsOverlappingFaults is for a window in which a shard loses a replica and then its primary
	// before the replica is back: the election starts with fewer candidates and takes longer.
	LimitsOverlappingFaults = ClientLimits{
		Gap: 4, FailedBase: 2, FailedPerFault: 8, Streak: 6,
		Recovery: RecoveryBounds{Back: 5.5, Waited: 4.5, Exposure: 5.5, PerFault: true},
	}
	// LimitsRestartedPrimary is for a window in which the container of a primary crashes or is OOM-killed.
	// The restart guard of an ephemeral cluster keeps Redis from starting again in the same pod, so the
	// pod is recreated and the shard is failed over like one of a lost pod; a persistent node comes back
	// by itself, often before the cluster starts a failover. Clients fail many writes (those of the slots
	// of the shard) but the gap is bounded by the failover. The failed writes in a row are 10: the probe's writes
	// block for 5 s when a node does not answer and fail at once on CLUSTERDOWN, so they count attempts and not
	// time, and 6 was reached in run 50509558389 and 5 in run 50564347445 (#208).
	LimitsRestartedPrimary = ClientLimits{
		Gap: 3, FailedBase: 2, FailedPerFault: 77, Streak: 10,
		Recovery: RecoveryBounds{Back: 8, Waited: 5, Exposure: 8, PerFault: true},
	}
	// LimitsPartitionedPrimary is for a window in which a primary is cut off from the cluster while it
	// keeps serving clients, until the cluster fails it over and the partition is lifted.
	LimitsPartitionedPrimary = ClientLimits{
		Gap: 3, FailedBase: 2, FailedPerFault: 36, Streak: 6,
		Recovery: RecoveryBounds{Back: 5.5, Waited: 4.5, Exposure: 5.5, PerFault: true},
	}
	// LimitsHungPrimary is for a window in which the Redis of a primary hangs: clients wait for it like for a node
	// that is cut off, until the cluster fails it over, and the liveness probe restarts its container about a
	// minute later (redkey-robin#147). In an ephemeral cluster the restart guard keeps Redis down and Robin
	// recreates the pod, so the window lasts that minute more than the one of a crash.
	// A write to the hung node waits for the client's timeout (5 s), so the gap is two of them before the failover.
	LimitsHungPrimary = ClientLimits{
		Gap: 4, FailedBase: 2, FailedPerFault: 12, Streak: 6,
		Recovery: RecoveryBounds{Back: 10, Waited: 5, Exposure: 10, PerFault: true},
	}
	// LimitsReserveFault is for an upgrade in which an abrupt fault hits the reserve pod that is
	// synchronizing: the handover of the shard waits for it, so the window is longer than the one of
	// a graceful deletion, but no client is meant to notice more than a few writes.
	LimitsReserveFault = ClientLimits{
		Gap: 1.5, FailedBase: 2, FailedPerFault: 4, Streak: 2,
		Recovery: RecoveryBounds{Back: 13, Waited: 12, Exposure: 13},
	}
	// LimitsReserveDeleted is for an upgrade in which the reserve pod that is synchronizing is deleted: the limits of
	// a replica that is deleted, with the recovery of the upgrade and a gap of a node timeout instead of half of
	// one. The upgrade hands each shard over with a coordinated failover, in which the old primary holds its writes
	// until the new one announces its configuration, and the node that wins it can be slow once: 3.2 s in the third
	// of the three of run 52095747618, after 2.4 s in run 51006614300 (#279). The gap that the limit is there to
	// catch is a whole step of the probe, 5 s.
	LimitsReserveDeleted = ClientLimits{
		Gap: 1, FailedBase: 4, FailedPerFault: 2, Streak: 3,
		Recovery: RecoveryBounds{Back: 13, Waited: 12, Exposure: 13},
	}
	// LimitsOperation is for an operation (an upgrade or a change of the topology) with faults
	// injected while it runs.
	LimitsOperation = ClientLimits{
		Gap: 3, FailedBase: 8, FailedPerFault: 8, Streak: 6,
		Recovery: RecoveryBounds{Back: 13, Waited: 13, Exposure: 13},
	}
	// LimitsScaleWithUpgrade is for a window of a change of the topology and an upgrade in the same update: two
	// operations back to back, each with its own slot migrations and handovers, whose failed writes are isolated
	// ones (1 to 10 in 16 windows, never two in a row) that add up with the shards that they move, so it has a
	// base of its own and not the one of a single operation (#259, #261).
	LimitsScaleWithUpgrade = ClientLimits{
		Gap: 3, FailedBase: 20, FailedPerFault: 8, Streak: 6,
		Recovery: RecoveryBounds{Back: 13, Waited: 13, Exposure: 13},
	}
	// LimitsSoakOperation is for an operation of the soak, whose faults are drawn from every kind,
	// abrupt ones included: some of them (a primary restarted in its pod, a partition) fail many more
	// writes than a deletion does. The failed writes in a row are 36: a write to a node that does not
	// answer blocks for 5 s and one that is answered with CLUSTERDOWN fails at once, so a gap of two
	// steps of 5 s (two primaries lost close together) can be followed by a dozen or more fast failures
	// before a write succeeds, which makes the streak a count of attempts and not a measure of time
	// (#193, #259: 15 and then 18 were seen, with a gap of 10.2 s that the gap limit already bounds).
	LimitsSoakOperation = ClientLimits{
		Gap: 3, FailedBase: 24, FailedPerFault: 80, Streak: 36,
		Recovery: RecoveryBounds{Back: 21, Waited: 12, Exposure: 21},
	}
	// LimitsSoak is for a whole soak: many faults and operations, so what counts is the fraction. Its streak is
	// the longest of any operation of the soak, so it is the one of LimitsSoakOperation.
	LimitsSoak = ClientLimits{Gap: 3, FailedRatio: 0.022, Streak: 36}

	// A cluster without replicas has no failover: while a primary is lost (a pod that is deleted, killed,
	// restarted or cut off from the cluster) the shard has no node, and with the default
	// cluster-require-full-coverage the whole cluster refuses writes until the pod is back. Its pod
	// comes back on its volume in seconds, so clients see the writes that fail meanwhile rather than a
	// long gap, and which kind of fault it was matters: a pod that is deleted or killed fails a few
	// writes, a container that crashes or is OOM-killed (its memory is filled first) fails many more,
	// and a primary that is cut off keeps answering while the rest of the cluster refuses writes.

	// LimitsNoReplicaPrimaryFault is for a window in which a primary of a cluster without replicas is
	// deleted or killed without grace, alone or together with Robin or the operator. The writes that fail are of
	// two kinds. A client that blocks on the pod that is gone waits for its dial timeout, which is a gap of 5 s and
	// 1 to 3 failed writes: 166 of 175 windows of seven 4 h soaks. A client that fails fast has every write that
	// lands on the shard refused until the pod is back, about 3 s, which is one third of the writes of the probe
	// (17 per second) and has no gap: 7 to 19 failed writes in the other 9 windows (#276, run 51566447511). The
	// allowance is the worst of those, 19, with a margin of 1.5; how long the pod takes is bounded by the recovery.
	LimitsNoReplicaPrimaryFault = ClientLimits{
		Gap: 3, FailedBase: 2, FailedPerFault: 28, Streak: noReplicaStreak,
		Recovery: RecoveryBounds{Back: 4, Waited: 2.5, PerFault: true},
	}
	// LimitsNoReplicaRestartedPrimary is for a window in which the container of a primary of such a
	// cluster crashes or is OOM-killed.
	LimitsNoReplicaRestartedPrimary = ClientLimits{
		Gap: 3, FailedBase: 2, FailedPerFault: 290, Streak: noReplicaStreak,
		Recovery: RecoveryBounds{Back: 3.5, Waited: 2, PerFault: true},
	}
	// LimitsNoReplicaPartitionedPrimary is for a window in which a primary of such a cluster is cut off
	// from the rest of the cluster.
	LimitsNoReplicaPartitionedPrimary = ClientLimits{
		Gap: 3, FailedBase: 2, FailedPerFault: 200, Streak: noReplicaStreak,
		Recovery: RecoveryBounds{Back: 3, Waited: 1.5, PerFault: true},
	}
	// LimitsNoReplicaOperation is for an operation (a scale or an upgrade) of such a cluster with faults
	// injected while it runs. It is the allowance of the operation itself: the soak adds what the limits
	// of each fault it injected allow (a deletion or a kill about 30 writes, a partition about 100, an OOM kill up
	// to 150), so it is not multiplied by the number of faults.
	LimitsNoReplicaOperation = ClientLimits{
		Gap: 3, FailedBase: 40, Streak: noReplicaStreak,
		Recovery: RecoveryBounds{Back: 21, Waited: 12.5},
	}
	// LimitsNoReplicaSoak is for a whole soak of such a cluster, which fails a larger fraction of the
	// writes than one with replicas because each lost primary refuses writes until its pod is back.
	LimitsNoReplicaSoak = ClientLimits{Gap: 3, FailedRatio: 0.10, Streak: noReplicaStreak}

	// An ephemeral cluster without replicas loses the pod and the data of a primary that is lost: Robin
	// has to forget the lost node, give its slots to the replacement and let the cluster converge, which
	// takes tens of seconds and sometimes more than a minute, so a client waits longer and fails more
	// writes than with a persistent one, whose pod comes back with its data. The operations are bounded
	// by the fraction of the writes that fail, because how long they take varies much more.

	// LimitsNoReplicaLostPrimary is for a window in which a primary of an ephemeral cluster without
	// replicas is lost (a deletion, a kill without grace, a crash or an OOM kill of its container,
	// alone or together with Robin or the operator). A partition keeps its node and its data and has
	// LimitsNoReplicaPartitionedPrimary.
	LimitsNoReplicaLostPrimary = ClientLimits{
		Gap: 5, FailedBase: 2, FailedPerFault: 150, Streak: noReplicaLostStreak,
		Recovery: RecoveryBounds{Back: 4, Waited: 2.5, PerFault: true},
	}
	// LimitsNoReplicaLostOperation is for an operation of such a cluster with faults injected while it runs.
	LimitsNoReplicaLostOperation = ClientLimits{
		Gap: 5, FailedRatio: 0.5, Streak: noReplicaLostStreak,
		Recovery: RecoveryBounds{Back: 21, Waited: 12.5},
	}
	// LimitsNoReplicaLostSoak is for a whole soak of such a cluster.
	LimitsNoReplicaLostSoak = ClientLimits{Gap: 5, FailedRatio: 0.3, Streak: noReplicaLostStreak}
)

// ClientAllowance is what ClientLimits allow in one window, for a given node timeout and number of
// faults.
type ClientAllowance struct {
	Gap         time.Duration
	Failed      int
	Streak      int
	FailedRatio float64
}

// Allow computes what the limits allow in a window with the given number of faults, with a cluster
// whose cluster-node-timeout is nodeTimeout, multiplied by factor.
func (l ClientLimits) Allow(faults int, nodeTimeout time.Duration, factor float64) ClientAllowance {
	a := ClientAllowance{
		Gap:         time.Duration(l.Gap * factor * float64(nodeTimeout)),
		Streak:      int(math.Ceil(float64(l.Streak) * factor)),
		FailedRatio: l.FailedRatio * factor,
	}
	if l.FailedRatio == 0 {
		a.Failed = int(math.Ceil(float64(l.FailedBase+l.FailedPerFault*max(faults, 0)) * factor))
	}
	return a
}

// AllowWithFailovers is Allow for a window with the failovers that its Redis nodes logged: each election that expired
// delays the failover of its shard by twice the node timeout, and counts as one more fault for the writes that fail
// (#208). The gap is not raised.
func (l ClientLimits) AllowWithFailovers(
	faults int, f Failovers, nodeTimeout time.Duration, factor float64,
) ClientAllowance {
	return l.Allow(faults+f.Expired, nodeTimeout, factor)
}

// Violations returns what the client saw in the window beyond the allowance, one line each.
func (a ClientAllowance) Violations(w e2e.WriterWindow) []string {
	var v []string
	if w.Gap > a.Gap {
		v = append(v, fmt.Sprintf("the longest time without an acknowledged write was %s, above %s",
			w.Gap.Round(100*time.Millisecond), a.Gap.Round(100*time.Millisecond)))
	}
	if w.Streak > a.Streak {
		v = append(v, fmt.Sprintf("%d writes failed in a row, above %d", w.Streak, a.Streak))
	}
	if a.FailedRatio > 0 {
		if total := w.Acked + w.Failed; total > 0 && float64(w.Failed) > a.FailedRatio*float64(total) {
			v = append(v, fmt.Sprintf("%d of %d writes failed (%.2f %%), above %.2f %%",
				w.Failed, total, 100*float64(w.Failed)/float64(total), 100*a.FailedRatio))
		}
	} else if w.Failed > a.Failed {
		v = append(v, fmt.Sprintf("%d writes failed, above %d", w.Failed, a.Failed))
	}
	return v
}

// Usage describes how much of the allowance the window used, for the logs and for calibrating.
func (a ClientAllowance) Usage(w e2e.WriterWindow) string {
	failed := fmt.Sprintf("failed %d of %d", w.Failed, a.Failed)
	if a.FailedRatio > 0 {
		total := max(w.Acked+w.Failed, 1)
		failed = fmt.Sprintf("failed %.2f %% of %.2f %%", 100*float64(w.Failed)/float64(total), 100*a.FailedRatio)
	}
	return fmt.Sprintf("gap %s of %s, %s, streak %d of %d", w.Gap.Round(100*time.Millisecond),
		a.Gap.Round(100*time.Millisecond), failed, w.Streak, a.Streak)
}

// NodeTimeout returns the cluster-node-timeout of the Redis node in a pod, or DefaultNodeTimeout
// when it cannot be read.
func NodeTimeout(ctx context.Context, namespace, pod string) time.Duration {
	out, _, err := e2e.ExecInPodContext(ctx, namespace, pod, "", "redis-cli config get cluster-node-timeout | tail -n 1")
	if err != nil {
		return DefaultNodeTimeout
	}
	ms, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || ms <= 0 {
		return DefaultNodeTimeout
	}
	return time.Duration(ms) * time.Millisecond
}

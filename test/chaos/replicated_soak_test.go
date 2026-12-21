// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"fmt"
	"math/rand"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
	"github.com/inditextech/redkey-operator/test/chaos/framework"
)

// The soak specs keep a cluster under load for CHAOS_SOAK_DURATION while rounds of faults and
// operations follow one another, and require it to come out of each round with the roles, the control
// keys and a working client. A round is one of:
//
//   - faults: two or three faults in a row on a Ready cluster, each recovered before the next;
//   - scale: a scale-up to 4 primaries and a scale-down back to 3;
//   - replicas: one replica per primary to two, and back (clusters with replicas only);
//   - upgrade: a Rolling N+1 upgrade to the other of two Redis images.
//
// During every operation of a round faults are injected at a steady cadence until it completes. In a
// cluster with replicas a fault is injected only when every shard has a replica linked to its primary,
// so the faults never take the last valid copy of a shard: a pod is deleted, the shard recovers, and
// only then can the next one be. A cluster without replicas can only lose primaries, one at a time and
// only when the previous one is over; it is persistent, so the pod comes back on its volume with its
// data. The kinds of round follow a seeded random order in which each kind occurs once before any
// repeats, and a round in progress always finishes, so the spec can run past the duration.

const (
	// soakMinFaultInterval is the shortest cadence of faults during an operation.
	soakMinFaultInterval = 15 * time.Second
	// soakMaxFaultsPerOperation bounds the faults injected during one operation, so a slow operation
	// is not hammered until it can no longer converge.
	soakMaxFaultsPerOperation = maxActionsPerOperation
)

// The kinds of round, by number.
const (
	soakFaults = iota
	soakScale
	soakReplicas
	soakUpgrade
)

// soakRoundKinds returns the kinds of round of a cluster with the given replicas per primary.
func soakRoundKinds(replicas int32) []int {
	if replicas == 0 {
		return []int{soakFaults, soakScale, soakUpgrade}
	}
	return []int{soakFaults, soakScale, soakReplicas, soakUpgrade}
}

// soakStats counts what a soak did.
type soakStats struct {
	rounds   int
	faults   int
	upgrades int
}

var _ = Describe("Chaos soak with replicas: ephemeral cluster (3 primaries, 1 replica)",
	Label("chaos", "replicated", "soak"), func() {
		soakSpec("chaos-soak", false, 1)
	})

var _ = Describe("Chaos soak with replicas: persistent cluster (3 primaries, 1 replica)",
	Label("chaos", "replicated", "soak", "persistent"), func() {
		soakSpec("chaos-soak-p", true, 1)
	})

// A soak of a cluster without replicas has no `replicated` label, which means "with replicas": the
// workflow runs it in a job of its own.
var _ = Describe("Chaos soak without replicas: persistent cluster (3 primaries, no replica)",
	Label("chaos", "soak", "persistent"), func() {
		soakSpec("chaos-soak-np", true, 0)
	})

// An ephemeral cluster without replicas loses the data of a primary that is lost, by design: a node
// that comes back has no keys and another node covers its slots again. The spec requires the cluster to
// converge after every fault and every round, and the control keys that are gone to be only those of
// the slots of a lost primary (see expectSurvivors).
var _ = Describe("Chaos soak without replicas: ephemeral cluster (3 primaries, no replica)",
	Label("chaos", "soak"), func() {
		soakSpec("chaos-soak-ne", false, 0)
	})

func soakSpec(prefix string, persistent bool, replicas int32) {
	var fx *replicatedFixture

	BeforeEach(func() {
		opts := framework.ReplicatedClusterOptions(clusterName, "", 3, replicas, persistent)
		if replicas == 0 {
			opts = framework.NoReplicasClusterOptions(clusterName, "", 3, persistent)
		}
		fx = newReplicatedFixture(fmt.Sprintf("%s-%d", prefix, GinkgoParallelProcess()), opts)
	})

	AfterEach(func() { fx.teardown() })

	title := "stays healthy and keeps its data while faults and operations follow one another under load"
	if replicas == 0 && !persistent {
		title = "converges and keeps the data of the shards it does not lose while faults and operations " +
			"follow one another under load"
	}
	It(title, func() {
		fx.startLoad()
		// Find out now whether partitions are possible, so they are drawn or not from the start.
		fx.partitionPossible()
		fx.softPartitionCheck = true
		fx.skipVanishedVictims = true
		duration := framework.GetSoakDuration()
		seed := chaosSeed + 20
		if replicas == 0 {
			seed++
			if !persistent {
				seed++
			}
		}
		rng := rand.New(rand.NewSource(seed))
		GinkgoWriter.Printf("SOAK: duration=%s, seed=%d\n", duration, seed)

		stats := &soakStats{}
		started := time.Now()
		kinds := soakRoundKinds(replicas)
		var order []int
		for time.Now().Before(started.Add(duration)) {
			if stats.rounds%len(kinds) == 0 {
				order = rng.Perm(len(kinds))
			}
			kind := kinds[order[stats.rounds%len(kinds)]]
			stats.rounds++
			roundStart := time.Now()
			GinkgoWriter.Printf("=== SOAK round %d (%s elapsed of %s): %s ===\n", stats.rounds,
				time.Since(started).Round(time.Second), duration, soakRoundName(kind))
			switch kind {
			case soakFaults:
				fx.soakFaultsRound(rng, stats)
			case soakScale:
				fx.soakScaleRound(rng, stats)
			case soakReplicas:
				fx.soakReplicasRound(rng, stats)
			default:
				fx.soakUpgradeRound(rng, stats)
			}
			GinkgoWriter.Printf("SOAK round %d done in %s: %d faults so far\n", stats.rounds,
				time.Since(roundStart).Round(time.Second), stats.faults)
		}

		GinkgoWriter.Printf("SOAK summary: %d rounds, %d faults injected, %d upgrades, in %s\n", stats.rounds,
			stats.faults, stats.upgrades, time.Since(started).Round(time.Second))
		GinkgoWriter.Printf("SOAK partitions: %d injected, %d that nothing flagged\n", fx.partitions,
			fx.unprovenPartitions)
		GinkgoWriter.Printf("SOAK faults skipped: %d (the victim was being replaced)\n", fx.skippedFaults)
		if fx.partitions >= 4 {
			Expect(fx.unprovenPartitions*2).To(BeNumerically("<=", fx.partitions),
				"most of the %d partitions had no visible effect: the fault is not being injected", fx.partitions)
		}
		Expect(stats.faults-fx.skippedFaults).To(BeNumerically(">=", minTotalDisruptions),
			"the soak injected only %d faults (%d skipped); expected continuous disruption",
			stats.faults-fx.skippedFaults, fx.skippedFaults)
		fx.checkProbe("the whole soak", started, time.Now(), fx.soakLimits(), stats.faults)
		if replicas == 0 && persistent {
			fx.expectAckedWrites()
		}
		fx.finish()
	})
}

func soakRoundName(kind int) string {
	switch kind {
	case soakFaults:
		return "faults"
	case soakScale:
		return "scale up and down"
	case soakReplicas:
		return "replicas up and down"
	default:
		return "upgrade"
	}
}

// operationLimits are the limits of a window in which an operation runs with the faults of the given
// plans injected, and soakLimits those of a whole soak. A cluster without replicas has no failover, so
// a client sees a primary that is lost until its pod is back, and how many writes fail depends on how
// it was lost: the allowance is the one of the operation plus what the limits of each fault allow, and
// not a fixed amount per fault. It also returns the number of faults to log and to count in the window.
func (fx *replicatedFixture) operationLimits(plans []faultPlan) (framework.ClientLimits, int) {
	if fx.replicas != 0 {
		return framework.LimitsSoakOperation, len(plans)
	}
	if fx.lossy {
		return framework.LimitsNoReplicaLostOperation, len(plans)
	}
	limits := framework.LimitsNoReplicaOperation
	for _, plan := range plans {
		limits.FailedBase += plan.limits.FailedBase + plan.limits.FailedPerFault
	}
	return limits, len(plans)
}

func (fx *replicatedFixture) soakLimits() framework.ClientLimits {
	switch {
	case fx.replicas != 0:
		return framework.LimitsSoak
	case fx.lossy:
		return framework.LimitsNoReplicaLostSoak
	default:
		return framework.LimitsNoReplicaSoak
	}
}

// soakFaultsRound injects two or three faults in a row, each recovered before the next.
func (fx *replicatedFixture) soakFaultsRound(rng *rand.Rand, stats *soakStats) {
	for range 2 + rng.Intn(2) {
		fx.beginWindow()
		plan := fx.planSoakFault(rng, fx.topology())
		GinkgoWriter.Printf("SOAK fault: %s %v\n", plan.desc, plan.victims)
		start := time.Now()
		injected := fx.inject(plan)
		fx.noteLoss(plan)
		fx.awaitFaults(injected)
		stats.faults++
		fx.waitRecovered(plan.desc)
		fx.checkProbe(plan.desc, start, time.Now(), plan.limits, len(plan.victims))
	}
}

// soakScaleRound scales up to 4 primaries and back down to 3 with faults during each.
func (fx *replicatedFixture) soakScaleRound(rng *rand.Rand, stats *soakStats) {
	fx.operateUnderFaults("a scale-up to 4 primaries", rng, stats, func() {
		Expect(framework.ScaleCluster(ctx, k8sClient, fx.ns(), clusterName, 4)).To(Succeed())
		fx.primaries = 4
		fx.ranges = nil
	})
	fx.operateUnderFaults("a scale-down to 3 primaries", rng, stats, func() {
		Expect(framework.ScaleCluster(ctx, k8sClient, fx.ns(), clusterName, 3)).To(Succeed())
		fx.primaries = 3
	})
	// The rebalances moved slots: the slot ranges of this topology are the new baseline. A lossy
	// cluster does not keep them anyway.
	if !fx.lossy {
		fx.ranges = fx.topology().SlotRanges()
	}
}

// soakReplicasRound goes from one replica per primary to two and back, with faults during each.
func (fx *replicatedFixture) soakReplicasRound(rng *rand.Rand, stats *soakStats) {
	for _, replicas := range []int32{2, 1} {
		fx.operateUnderFaults(fmt.Sprintf("%d replicas per primary", replicas), rng, stats, func() {
			Expect(framework.UpdateRedkey(ctx, k8sClient, fx.ns(), clusterName, func(c *redkeyv1beta1.Redkey) {
				c.Spec.ReplicasPerPrimary = replicas
			})).To(Succeed())
			fx.replicas = int(replicas)
		})
	}
}

// soakUpgradeRound moves the cluster to the other of two Redis images with faults during the upgrade.
func (fx *replicatedFixture) soakUpgradeRound(rng *rand.Rand, stats *soakStats) {
	image := upgradeImage()
	if stats.upgrades%2 == 1 {
		image = framework.GetRedisImage()
	}
	stats.upgrades++
	fx.operateUnderFaults("an upgrade to "+image, rng, stats, func() {
		Expect(framework.UpdateRedkey(ctx, k8sClient, fx.ns(), clusterName, func(c *redkeyv1beta1.Redkey) {
			c.Spec.Image = image
		})).To(Succeed())
	})
	fx.expectUpgradeDone()
}

// operateUnderFaults applies an operation, injects faults until it completes, and requires the
// cluster to recover from the operation and from every fault.
func (fx *replicatedFixture) operateUnderFaults(what string, rng *rand.Rand, stats *soakStats, apply func()) {
	By(fmt.Sprintf("%s under faults", what))
	start := time.Now()
	fx.beginWindow()
	apply()
	converged := func() bool {
		return framework.IsChaosConverged(ctx, k8sClient, k8sClientset, fx.ns(), clusterName)
	}
	plans := fx.injectUntil(rng, what, converged)
	stats.faults += len(plans)
	fx.waitRecovered(what)
	GinkgoWriter.Printf("SOAK %s: %d faults during it, done in %s\n", what, len(plans),
		time.Since(start).Round(time.Second))
	limits, faults := fx.operationLimits(plans)
	fx.checkProbe(what, start, time.Now(), limits, faults)
}

// injectUntil injects a random fault at a steady, jittered cadence until done reports true, at most
// soakMaxFaultsPerOperation times. A fault waits until the cluster is ready for one (see
// readyForFault). It returns the plans of the faults it injected.
func (fx *replicatedFixture) injectUntil(rng *rand.Rand, what string, done func() bool) []faultPlan {
	interval := max(soakMinFaultInterval, framework.GetDisruptionInterval()/3)
	jittered := func() time.Duration { return interval*3/4 + time.Duration(rng.Int63n(int64(interval)/2+1)) }
	// The first fault waits a little so the operation is under way when it lands.
	next := time.Now().Add(5*time.Second + time.Duration(rng.Int63n(int64(10*time.Second))))
	deadline := time.Now().Add(disruptBudgetTimeout)
	var plans []faultPlan
	for len(plans) < soakMaxFaultsPerOperation && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return plans
		case <-time.After(2 * time.Second):
		}
		if done() {
			break
		}
		if time.Now().Before(next) {
			continue
		}
		t, ready := fx.readyForFault()
		if !ready {
			continue
		}
		plan := fx.planSoakFault(rng, t)
		GinkgoWriter.Printf("SOAK fault during %s: %s %v\n", what, plan.desc, plan.victims)
		fx.inject(plan)
		fx.noteLoss(plan)
		plans = append(plans, plan)
		next = time.Now().Add(jittered())
	}
	return plans
}

// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"fmt"
	"math/rand"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/inditextech/redkey-operator/test/chaos/framework"
)

// Abrupt faults: the Redis node gets no chance to shut down in an orderly way, unlike the deletion of
// a pod with its grace period, which is what a node drain does. The faults are
//
//   - a crash (SIGSEGV): the kubelet restarts the container in the same pod, with the same IP; an
//     ephemeral node comes back with a new node ID and no data, a persistent one reloads its AOF and
//     nodes.conf;
//   - a pod killed without grace (SIGKILL): the StatefulSet creates it again with a new IP;
//   - an OOM kill: the container exceeds its memory limit and the kernel kills it;
//   - a network partition: the pod keeps running and serving clients, but the cluster cannot reach it
//     until the partition is lifted.
//
// The specs cannot require every write acknowledged during the fault to survive: Redis replicates
// asynchronously, a persistent node fsyncs its AOF once a second, and a primary on the wrong side of a
// partition accepts writes until it notices. They require what must hold whatever was lost: the
// cluster converges to the expected roles with every replica linked and the same slot ranges, every
// control key (written before the fault and replicated) is served and held by every replica, so
// nothing the fault touched resurrects or diverges, a client can write and read, and the client saw no
// more than the limits allow. Each spec also proves the fault was injected the way it says: the
// container ended by a signal or by the OOM killer, the pod has a new UID, or the rest of the cluster
// flagged the isolated node as failing.

// labelNoOverride marks the specs that create their cluster without the default override.
const labelNoOverride = "no-override"

func noOverrideIf(noOverride bool) Labels {
	if noOverride {
		return Label(labelNoOverride)
	}
	return Label()
}

// abruptKinds are the abrupt faults, in the order the specs run them.
var abruptKinds = []framework.AbruptKind{
	framework.AbruptCrash, framework.AbruptKill, framework.AbruptOOM, framework.AbruptPartition,
}

// recoverFromAbrupt hits a replica or the primary of a shard with an abrupt fault under load and
// requires the cluster to recover. For a primary on an ephemeral cluster the node comes back with a
// new identity, so its replica must have taken the shard over.
func (fx *replicatedFixture) recoverFromAbrupt(kind framework.AbruptKind, primary bool) {
	if kind == framework.AbruptPartition && !fx.partitionPossible() {
		Skip("the pods cannot be partitioned in this cluster (see the PARTITION line of the output)")
	}
	fx.startLoad()
	t := fx.topology()
	owner := t.SlotOwners()[0]
	shard := owner.SlotRange()
	replica := linkedReplica(t, owner)
	plan := abruptPlan(kind, owner, replica, primary)

	By(fmt.Sprintf("%s: %s", plan.desc, plan.victims[0]))
	start := time.Now()
	fx.awaitFaults(fx.inject(plan))
	if kind == framework.AbruptHang {
		Expect(framework.LivenessFailed(ctx, k8sClientset, fx.ns(), plan.victims[0], start)).To(BeTrue(),
			"the hung Redis of %s came back without a failed liveness probe", plan.victims[0])
	}
	fx.waitRecovered(plan.desc)
	fx.checkProbe(plan.desc, start, time.Now(), plan.limits, 1)

	taken, found := fx.topology().OwnerOf(shard)
	Expect(found).To(BeTrue(), "no node serves slots [%s]", shard)
	switch {
	case !primary:
		Expect(taken.Pod).To(Equal(owner.Pod), "a fault on a replica must not move the shard")
	case !fx.persistent:
		Expect(taken.Pod).To(Equal(replica), "the replica must take over the shard of an ephemeral primary "+
			"that was lost: it comes back with a new node ID")
	}
	fx.finish()
}

var _ = Describe("Chaos with replicas: abrupt faults on a Ready ephemeral cluster (3 primaries, 1 replica)",
	Label("chaos", "replicated", "abrupt"), func() {
		var fx *replicatedFixture

		BeforeEach(func() {
			opts := framework.ReplicatedClusterOptions(clusterName, "", 3, 1, false)
			opts.NoOverride = slices.Contains(CurrentSpecReport().Labels(), labelNoOverride)
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-ab-%d", GinkgoParallelProcess()), opts)
		})

		AfterEach(func() { fx.teardown() })

		for _, kind := range abruptKinds {
			// The crash of a replica is the one without the default override, so that the pods of a cluster without any
			// override are crashed too.
			It(fmt.Sprintf("recovers from %s", abruptDesc(kind, false)), noOverrideIf(kind == framework.AbruptCrash),
				func() { fx.recoverFromAbrupt(kind, false) })
			It(fmt.Sprintf("recovers from %s", abruptDesc(kind, true)), smokeIf(kind == framework.AbruptCrash),
				func() { fx.recoverFromAbrupt(kind, true) })
		}

		// The pod of a hung Redis stays Running and Ready: only its liveness probe gets it out (redkey-robin#147).
		It("recovers from a hang of a primary", Label("hang"), func() { fx.recoverFromAbrupt(framework.AbruptHang, true) })

		// Every kind once, in a seeded random order, each recovered before the next, like the mixed
		// faults of the graceful ones.
		It("recovers from every kind of abrupt fault, in a random order, under load", func() {
			fx.startLoad()
			seed := chaosSeed + 30
			rng := rand.New(rand.NewSource(seed))
			order := rng.Perm(abruptFaultKinds)
			GinkgoWriter.Printf("Abrupt faults: seed=%d, order of kinds=%v\n", seed, order)

			for i, k := range order {
				if abruptFaults[k].kind == framework.AbruptPartition && !fx.partitionPossible() {
					continue
				}

				plan := planFault(rng, fx.topology(), faultKinds+k)
				GinkgoWriter.Printf("=== Abrupt faults %d/%d: %s %v ===\n", i+1, len(order), plan.desc, plan.victims)
				start := time.Now()
				fx.awaitFaults(fx.inject(plan))
				fx.waitRecovered(plan.desc)
				fx.checkProbe(plan.desc, start, time.Now(), plan.limits, len(plan.victims))
			}
			fx.finish()
		})
	})

// A persistent node keeps its identity and its volume through a crash, a kill or an OOM kill, so it
// can come back before the cluster starts a failover and keep its shard: the specs do not require a
// promotion, they require the data and the roles to be right afterwards.
var _ = Describe("Chaos with replicas: abrupt faults on a Ready persistent cluster (3 primaries, 1 replica)",
	Label("chaos", "replicated", "abrupt", "persistent"), func() {
		var fx *replicatedFixture

		BeforeEach(func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-abp-%d", GinkgoParallelProcess()),
				framework.ReplicatedClusterOptions(clusterName, "", 3, 1, true))
		})

		AfterEach(func() { fx.teardown() })

		for _, kind := range abruptKinds {
			It(fmt.Sprintf("recovers from %s", abruptDesc(kind, true)), func() { fx.recoverFromAbrupt(kind, true) })
		}
		It("recovers from a hang of a primary", Label("hang"), func() { fx.recoverFromAbrupt(framework.AbruptHang, true) })
		for _, kind := range []framework.AbruptKind{framework.AbruptCrash, framework.AbruptKill} {
			It(fmt.Sprintf("recovers from %s", abruptDesc(kind, false)), func() { fx.recoverFromAbrupt(kind, false) })
		}
	})

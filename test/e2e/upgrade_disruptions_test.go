// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
	"github.com/inditextech/redkey-operator/test/e2e/framework"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The shard-by-shard Rolling N+1 upgrade moves each shard to pods running the new template by
// replication and a coordinated CLUSTER FAILOVER, and persists the step in progress in the
// <cluster>-upgrade-state ConfigMap. These specs disrupt it where it is most fragile and require
// every key, every shard's slot range and the role topology to survive:
//   - the shard's primary is deleted while the reserve pods are still syncing from it, and the new
//     primary of a later shard is deleted right after its failover;
//   - Robin is restarted while the reserve syncs and while the previous pods are recycled: the
//     upgrade must resume the recorded step, never go back, and delete the record at the end;
//   - a client writes continuously during the upgrade: every acknowledged write must survive, and
//     no slot owner may go down (flagged failing, or its pod terminating or gone).
//
// They need a Robin with the shard-by-shard upgrade (redkey-robin#92).

var _ = Describe("Rolling N+1 upgrade with primaries deleted during a shard transfer (ephemeral, with replicas)",
	Ordered, Label("upgrade", "upgrade-disruptions"), func() {
		transferDisruptionSpecs("upgrade-transfer-ephemeral")
	})

var _ = Describe("Rolling N+1 upgrade resumed after Robin restarts (persistent, with replicas)",
	Ordered, Label("upgrade", "upgrade-disruptions"), func() {
		robinRestartUpgradeSpecs("upgrade-robin-restart")
	})

var _ = Describe("Rolling N+1 upgrade with continuous writes (ephemeral, with replicas)",
	Ordered, Label("upgrade", "upgrade-disruptions"), func() {
		writesDuringUpgradeSpecs("upgrade-writes-ephemeral")
	})

// podByNodeID returns the pod whose Redis node has the given ID.
func podByNodeID(t *framework.Topology, id string) (framework.RedisPodState, bool) {
	for _, s := range t.Pods {
		if s.Myself.ID == id {
			return s, true
		}
	}
	return framework.RedisPodState{}, false
}

// transferDisruptionSpecs registers specs that delete, as a node drain would, the source primary
// of the first shard while the extra pods are still syncing from it, and the new primary of the
// second shard right after its failover, on a 3x1 ephemeral cluster.
func transferDisruptionSpecs(clusterName string) {
	const regularTotal = 6
	var ranges []string

	sc := setupUpgradeSpecContext(clusterName)

	It("creates the cluster and inserts data", func() {
		createReplicatedCluster(sc.ctx, clusterName, sc.clusterNs, false, 1)
		ranges = shardTopology(sc.ctx, clusterName, sc.clusterNs, 3, 1).SlotRanges()
	})

	It("upgrades the Redis image with primaries deleted during shard transfers, preserving all data", func() {
		triggerImageUpgrade(sc.ctx, sc.key(clusterName), getRedisUpgradeImage())

		By("waiting for an extra pod to start syncing from the primary of the first shard")
		var source, sourceRange, syncing string
		Eventually(func(g Gomega) {
			t, err := framework.GetTopology(sc.ctx, k8sClient, sc.clusterNs, clusterName)
			g.Expect(err).NotTo(HaveOccurred())
			for _, s := range t.Pods {
				if s.Ordinal < regularTotal || !s.Myself.IsReplica() || s.MasterLinkUp {
					continue
				}
				if owner, ok := podByNodeID(t, s.Myself.MasterID); ok && owner.IsSlotOwner() && owner.Ordinal < regularTotal {
					source, sourceRange, syncing = owner.Pod, owner.SlotRange(), s.Pod
				}
			}
			g.Expect(source).NotTo(BeEmpty(), "no extra pod is syncing from a regular primary yet: %s", t)
		}, framework.UpgradeTimeout, 200*time.Millisecond).Should(Succeed())

		By(fmt.Sprintf("deleting the source primary %s [%s] while %s is still syncing", source, sourceRange, syncing))
		Expect(k8sClient.Delete(sc.ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: source, Namespace: sc.clusterNs},
		})).To(Succeed())
		Eventually(func(g Gomega) {
			t, err := framework.GetTopology(sc.ctx, k8sClient, sc.clusterNs, clusterName)
			g.Expect(err).NotTo(HaveOccurred())
			owner, ok := t.OwnerOf(sourceRange)
			g.Expect(ok).To(BeTrue(), "no node serves [%s]: %s", sourceRange, t)
			g.Expect(owner.Pod).NotTo(Equal(source), "%s still serves [%s]", source, sourceRange)
		}, framework.HealthTimeout, time.Second).Should(Succeed())

		By("waiting for the second shard to be failed over to its new pods")
		waitForUpgradeStep(sc.ctx, clusterName, sc.clusterNs, func(substatus string, partition int) bool {
			return substatus == redkeyv1beta1.SubstatusUpgradeRollingUpdate && partition == 1
		})
		var newPrimary, replica string
		Eventually(func(g Gomega) {
			t, err := framework.GetTopology(sc.ctx, k8sClient, sc.clusterNs, clusterName)
			g.Expect(err).NotTo(HaveOccurred())
			var upgraded []framework.RedisPodState
			for _, owner := range t.SlotOwners() {
				if owner.Ordinal < regularTotal && owner.Revision == t.UpdateRevision {
					upgraded = append(upgraded, owner)
				}
			}
			g.Expect(upgraded).To(HaveLen(1), "one regular primary on the new revision expected: %s", t)
			replicas := t.ReplicasOf(upgraded[0].Myself.ID)
			g.Expect(replicas).NotTo(BeEmpty(), "the new primary has no replica: %s", t)
			newPrimary, replica = upgraded[0].Pod, replicas[0].Pod
		}, framework.HealthTimeout, time.Second).Should(Succeed())
		deletePrimaryPod(sc.ctx, sc.clusterNs, newPrimary, replica)

		expectUpgradeKeepsData(sc.ctx, clusterName, sc.clusterNs, 3, 1, ranges)
	})
}

// expectUpgradeMovesForward checks the steps recorded for the config of the given sequence: no
// partition goes back up between shard steps, and the extra pods are added only before the first
// shard step, so the upgrade never starts again.
func expectUpgradeMovesForward(steps []framework.UpgradeStep, sequence int) {
	lastPartition := -1
	shardStarted := false
	for _, s := range steps {
		if s.Sequence != sequence || s.Status != redkeyv1beta1.ClusterStatusUpgrading {
			continue
		}
		if s.Substatus == redkeyv1beta1.SubstatusUpgradeScalingUp {
			Expect(shardStarted).To(BeFalse(), "the upgrade added the extra pods again at %s", s)
		}
		if !isShardStep(s.Substatus) {
			continue
		}
		shardStarted = true
		if lastPartition >= 0 {
			Expect(s.Partition).To(BeNumerically("<=", lastPartition), "the upgrade went back at %s", s)
		}
		lastPartition = s.Partition
	}
	Expect(shardStarted).To(BeTrue(), "no shard step was recorded")
}

// robinRestartUpgradeSpecs registers specs that restart Robin twice during the upgrade of a 3x1
// persistent cluster: while the reserve syncs and while the previous pods are recycled.
func robinRestartUpgradeSpecs(clusterName string) {
	var ranges []string

	sc := setupUpgradeSpecContext(clusterName)

	It("creates the cluster and inserts data", func() {
		createReplicatedCluster(sc.ctx, clusterName, sc.clusterNs, true, 1)
		ranges = shardTopology(sc.ctx, clusterName, sc.clusterNs, 3, 1).SlotRanges()
	})

	It("upgrades the Redis image while Robin restarts, resuming the recorded step", func() {
		recorder := framework.StartUpgradeRecorder(k8sClient, sc.clusterNs, clusterName, 500*time.Millisecond)
		triggerImageUpgrade(sc.ctx, sc.key(clusterName), getRedisUpgradeImage())
		sequence := maxConfigSequence(sc.ctx, clusterName, sc.clusterNs)

		restartDuring := func(substatus string) {
			By(fmt.Sprintf("restarting Robin during %s", substatus))
			waitForUpgradeStep(sc.ctx, clusterName, sc.clusterNs, func(s string, partition int) bool {
				return s == substatus && partition >= 1
			})
			var before *framework.UpgradeRecord
			Eventually(func(g Gomega) {
				var err error
				before, err = framework.GetUpgradeRecord(sc.ctx, k8sClient, sc.clusterNs, clusterName)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(before).NotTo(BeNil(), "Robin has not recorded the step yet")
			}, framework.HealthTimeout, 500*time.Millisecond).Should(Succeed())

			robinPod, err := framework.RestartRobin(sc.ctx, k8sClient, sc.clusterNs, clusterName, framework.HealthTimeout)
			Expect(err).NotTo(HaveOccurred())
			after, err := framework.GetUpgradeRecord(sc.ctx, k8sClient, sc.clusterNs, clusterName)
			Expect(err).NotTo(HaveOccurred())
			_, _ = fmt.Fprintf(GinkgoWriter, "Robin restarted (%s): record before %v, after %v\n", robinPod, before, after)
			Expect(after).NotTo(BeNil(), "the upgrade record must survive a Robin restart")
			Expect(after.ConfigUID).To(Equal(before.ConfigUID))
			Expect(after.Step).To(BeNumerically("<=", before.Step), "the restarted Robin must not go back a step")
		}
		restartDuring(redkeyv1beta1.SubstatusUpgradeSyncingReplicas)
		restartDuring(redkeyv1beta1.SubstatusUpgradeRollingUpdate)

		expectUpgradeKeepsData(sc.ctx, clusterName, sc.clusterNs, 3, 1, ranges)
		steps := recorder.Stop()
		for _, s := range steps {
			_, _ = fmt.Fprintf(GinkgoWriter, "Upgrade step: %s\n", s)
		}
		expectUpgradeMovesForward(steps, sequence)

		By("verifying Robin deleted the upgrade record")
		Eventually(func(g Gomega) {
			rec, err := framework.GetUpgradeRecord(sc.ctx, k8sClient, sc.clusterNs, clusterName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(rec).To(BeNil())
		}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
	})
}

// writesDuringUpgradeSpecs registers specs that upgrade a 3x1 ephemeral cluster while a client
// pod writes keys continuously. Every acknowledged write must survive. The failed writes (the
// coordinated failovers pause writes and move slots) are only logged.
func writesDuringUpgradeSpecs(clusterName string) {
	const writerPrefix = "w"
	var ranges []string

	sc := setupUpgradeSpecContext(clusterName)

	It("creates the cluster and inserts data", func() {
		createReplicatedCluster(sc.ctx, clusterName, sc.clusterNs, false, 1)
		ranges = shardTopology(sc.ctx, clusterName, sc.clusterNs, 3, 1).SlotRanges()
	})

	It("upgrades the Redis image while a client writes, keeping every acknowledged write", func() {
		writer, err := framework.StartWriterPod(sc.ctx, k8sClient, sc.clusterNs, "writer", clusterName, writerPrefix)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx context.Context) { _ = writer.Delete(ctx, k8sClient) })
		Eventually(func(g Gomega) {
			res, err := writer.Result(sc.ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(len(res.Acked)).To(BeNumerically(">=", 20), "the writer is not writing yet")
		}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())

		probe := framework.StartFailProbe(k8sClient, sc.clusterNs, clusterName, time.Second)
		triggerImageUpgrade(sc.ctx, sc.key(clusterName), getRedisUpgradeImage())
		expectUpgradeKeepsData(sc.ctx, clusterName, sc.clusterNs, 3, 1, ranges)
		events := probe.Stop()
		Expect(events).To(BeEmpty(), "the upgrade must never delete a pod that serves slots: %s",
			framework.SummarizeFailEvents(events))

		res, err := writer.Stop(sc.ctx)
		Expect(err).NotTo(HaveOccurred())
		_, _ = fmt.Fprintf(GinkgoWriter, "Writer: %d acknowledged writes, %d failed, longest failure streak %d, "+
			"first failures %v\n", len(res.Acked), res.Errors, res.LongestErrorStreak, res.SampleErrors)
		Expect(res.Acked).NotTo(BeEmpty())

		values := readClusterKeys(sc.ctx, clusterName, sc.clusterNs, writerPrefix+":*")
		Expect(framework.MissingKeys(values, writerPrefix, res.Acked)).To(BeEmpty(),
			"every acknowledged write must survive the upgrade")
	})
}

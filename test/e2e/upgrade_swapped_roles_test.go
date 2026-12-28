// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
	"github.com/inditextech/redkey-operator/test/e2e/framework"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Robin creates a cluster with the primaries on ordinals 0..P-1 and the replicas of primary p on
// P+p*R+r, but any failover (node drain, eviction, a preStop failover hook...) moves a shard to
// another pod, and scaling up primaries adds shards on the highest ordinals. Robin 0.2.2 and
// earlier picked the pods of each Rolling N+1 step by ordinal, so after a failover it recycled the
// pod serving a shard and lost its data. These specs build such layouts and require the upgrade to
// keep every key, every shard's slot range, and P primaries with R linked replicas each, whatever
// the ordinals they end on:
//   - a coordinated CLUSTER FAILOVER swaps the roles of a shard before the upgrade (ephemeral and
//     persistent, then a second upgrade on the persistent cluster);
//   - a scale-up from 3 to 4 primaries before the upgrade;
//   - two replicas per primary, failing over to the first replica of one shard and the second
//     replica of another;
//   - disruptions during the upgrade, on a shard not processed yet and on one already upgraded.
//
// See https://github.com/InditexTech/redkey-robin/issues/92.
//
// Each variant has its own ordered container, so a failure does not skip the other variants or
// the rest of the upgrade suite.

var _ = Describe("Rolling N+1 upgrade after a failover swapped the roles (ephemeral, with replicas)",
	Ordered, Label("upgrade", "upgrade-swapped-roles"), func() {
		swappedRolesUpgradeSpecs("upgrade-swapped-ephemeral", false)
	})

var _ = Describe("Rolling N+1 upgrades after failovers swapped the roles (persistent, with replicas)",
	Ordered, Label("upgrade", "upgrade-swapped-roles"), func() {
		swappedRolesUpgradeSpecs("upgrade-swapped-persistent", true)
	})

var _ = Describe("Rolling N+1 upgrade after scaling up primaries (ephemeral, with replicas)",
	Ordered, Label("upgrade", "upgrade-swapped-roles"), func() {
		scaledUpUpgradeSpecs("upgrade-scaled-ephemeral")
	})

var _ = Describe("Rolling N+1 upgrade after failovers with two replicas per primary (ephemeral)",
	Ordered, Label("upgrade", "upgrade-swapped-roles"), func() {
		twoReplicasFailoverUpgradeSpecs("upgrade-swapped-r2-ephemeral")
	})

var _ = Describe("Rolling N+1 upgrade with a pod deletion and a failover during the upgrade "+
	"(persistent, with replicas)", Ordered, Label("upgrade", "upgrade-swapped-roles"), func() {
	midUpgradeFailoverSpecs("upgrade-midfailover-persistent", true)
})

var _ = Describe("Rolling N+1 upgrade with primary pods deleted during the upgrade (ephemeral, with replicas)",
	Ordered, Label("upgrade", "upgrade-swapped-roles"), func() {
		midUpgradeFailoverSpecs("upgrade-midfailover-ephemeral", false)
	})

const (
	// upgradeKeyPrefix prefixes the keys the upgrade specs insert and check: upg:0, upg:1, ...
	upgradeKeyPrefix = "upg"
	// upgradeKeyCount is how many upg:* keys the specs insert.
	upgradeKeyCount = 60
)

// isShardStep returns true for the substatus of a Rolling N+1 step working on a shard: the
// shard-by-shard values, and DrainingNode of the slot-migration upgrade of Robin 0.2.x.
func isShardStep(substatus string) bool {
	switch substatus {
	case redkeyv1beta1.SubstatusUpgradeSyncingReplicas, redkeyv1beta1.SubstatusFailingOver,
		redkeyv1beta1.SubstatusUpgradeRollingUpdate, redkeyv1beta1.SubstatusUpgradeReleasingExtraNodes,
		redkeyv1beta1.SubstatusUpgradeResharding:
		return true
	}
	return false
}

// keyIndexes returns 0..count-1.
func keyIndexes(count int) []int {
	indexes := make([]int, count)
	for i := range indexes {
		indexes[i] = i
	}
	return indexes
}

// readClusterKeys returns the keys matching pattern served by the slot owners of the cluster,
// including the extra pods of an upgrade that has not finished.
func readClusterKeys(ctx context.Context, clusterName, namespace, pattern string) map[string]string {
	var values map[string]string
	Eventually(func() error {
		var err error
		values, err = framework.ReadClusterKeys(ctx, k8sClient, namespace, clusterName, pattern)
		return err
	}, 2*time.Minute, framework.DefaultPollInterval).Should(Succeed())
	return values
}

// missingUpgradeKeys returns the keys upg:0..upg:upgradeKeyCount-1 that the cluster does not serve
// with their value.
func missingUpgradeKeys(ctx context.Context, clusterName, namespace string) []string {
	values := readClusterKeys(ctx, clusterName, namespace, upgradeKeyPrefix+":*")
	return framework.MissingKeys(values, upgradeKeyPrefix, keyIndexes(upgradeKeyCount))
}

// expectRedisRoles asserts that each pod reports the given role ("master" or "slave").
func expectRedisRoles(g Gomega, namespace string, roles map[string]string) {
	for pod, want := range roles {
		out, _, err := framework.ExecInPod(namespace, pod, "redis-cli role")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])).To(Equal(want), "role of %s", pod)
	}
}

// shardTopology waits until the cluster has primaries slot owners with replicasPerPrimary linked
// replicas each, and returns its topology.
func shardTopology(
	ctx context.Context, clusterName, namespace string, primaries, replicasPerPrimary int,
) *framework.Topology {
	var t *framework.Topology
	Eventually(func(g Gomega) {
		var err error
		t, err = framework.GetTopology(ctx, k8sClient, namespace, clusterName)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(t.Verify(primaries, replicasPerPrimary)).To(Succeed())
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
	_, _ = fmt.Fprintf(GinkgoWriter, "Topology of %s: %s\n", clusterName, t)
	return t
}

// expectRoleTopology waits until the cluster has primaries slot owners with replicasPerPrimary
// linked replicas each, all on the StatefulSet's update revision, and, when ranges is not nil,
// with exactly those slot ranges per shard.
func expectRoleTopology(
	ctx context.Context, clusterName, namespace string, primaries, replicasPerPrimary int, ranges []string,
) {
	By("verifying the role topology and the slot range of each shard")
	Eventually(func(g Gomega) {
		t, err := framework.GetTopology(ctx, k8sClient, namespace, clusterName)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(t.Verify(primaries, replicasPerPrimary)).To(Succeed(), "topology: %s", t)
		if ranges != nil {
			g.Expect(t.SlotRanges()).To(Equal(ranges), "the slot range of each shard must not change: %s", t)
		}
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
}

// createReplicatedCluster creates a 3-primary cluster, optionally persistent, and inserts the keys
// upg:0..upg:upgradeKeyCount-1.
func createReplicatedCluster(
	ctx context.Context, clusterName, namespace string, persistent bool, replicasPerPrimary int,
) {
	createReplicatedClusterOf(ctx, clusterName, namespace, persistent, 3, replicasPerPrimary)
}

// createReplicatedClusterOf is createReplicatedCluster with the given number of primaries.
func createReplicatedClusterOf(
	ctx context.Context, clusterName, namespace string, persistent bool, primaries, replicasPerPrimary int,
) {
	opts := framework.DefaultClusterOptions(clusterName, namespace)
	if persistent {
		opts = opts.WithPVC("100Mi").WithPersistence()
	}
	opts.Primaries = int32(primaries)
	opts.ReplicasPerPrimary = int32(replicasPerPrimary)
	opts.PurgeKeysOnRebalance = new(false)

	_, err := framework.CreateRedkey(ctx, k8sClient, opts)
	Expect(err).NotTo(HaveOccurred())
	waitForScaledCluster(ctx, clusterName, namespace, primaries*(1+replicasPerPrimary))

	By("inserting keys that must survive the upgrade")
	Expect(framework.InsertKeysBulk(namespace, clusterName+"-0", upgradeKeyPrefix, upgradeKeyCount)).To(Succeed())
	Expect(missingUpgradeKeys(ctx, clusterName, namespace)).To(BeEmpty())
}

// triggerImageUpgrade changes the Redis image and waits for the operator to create the new config.
func triggerImageUpgrade(ctx context.Context, key types.NamespacedName, image string) {
	prevMaxSeq := maxConfigSequence(ctx, key.Name, key.Namespace)

	By(fmt.Sprintf("updating cluster image to %s", image))
	updateClusterTopology(ctx, key, func(c *redkeyv1beta1.Redkey) {
		c.Spec.Image = image
	})
	Eventually(func() int { return maxConfigSequence(ctx, key.Name, key.Namespace) },
		30*time.Second, time.Second).Should(BeNumerically(">", prevMaxSeq),
		"a new config should be created after the image update")
}

// waitForUpgradeStep waits until the active config is upgrading and match accepts its substatus
// and partition.
func waitForUpgradeStep(
	ctx context.Context, clusterName, namespace string, match func(substatus string, partition int) bool,
) {
	Eventually(func(g Gomega) {
		configs, err := framework.ListConfigs(ctx, k8sClient, clusterName, namespace)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(configs).NotTo(BeEmpty())
		active := configs[len(configs)-1].Status
		g.Expect(active.Status).To(Equal(redkeyv1beta1.ClusterStatusUpgrading))
		g.Expect(match(active.Substatus.Status, active.Substatus.UpgradingPartition)).To(BeTrue(),
			"substatus %q, partition %d", active.Substatus.Status, active.Substatus.UpgradingPartition)
	}, framework.UpgradeTimeout, time.Second).Should(Succeed())
}

// waitForHealthy waits until the Redkey reports the Healthy condition.
func waitForHealthy(ctx context.Context, clusterName, namespace string) {
	By("waiting for the Redkey to report Healthy")
	Eventually(func(g Gomega) {
		rk := &redkeyv1beta1.Redkey{}
		g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: namespace}, rk)).To(Succeed())
		g.Expect(meta.IsStatusConditionTrue(rk.Status.Conditions, redkeyv1beta1.ConditionHealthy)).To(BeTrue())
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
}

// failoverReplica runs a coordinated CLUSTER FAILOVER on a replica, as a planned failover would,
// and waits until it is a primary.
func failoverReplica(namespace, podName string) {
	By(fmt.Sprintf("running CLUSTER FAILOVER on %s", podName))
	Eventually(func(g Gomega) {
		out, _, err := framework.ExecInPod(namespace, podName, "redis-cli cluster failover")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(out)).To(Equal("OK"))
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
	Eventually(func(g Gomega) { expectRedisRoles(g, namespace, map[string]string{podName: "master"}) },
		30*time.Second, time.Second).Should(Succeed())
}

// maxConfigSequence returns the highest RedkeyConfig sequence of the cluster.
func maxConfigSequence(ctx context.Context, clusterName, namespace string) int {
	configs, err := framework.ListConfigs(ctx, k8sClient, clusterName, namespace)
	Expect(err).NotTo(HaveOccurred())
	maxSeq := 0
	for i := range configs {
		maxSeq = max(maxSeq, configs[i].Spec.Sequence)
	}
	return maxSeq
}

// upgradeSpecContext holds the namespace and contexts shared by the specs of an Ordered container.
type upgradeSpecContext struct {
	suiteCtx  context.Context
	ctx       context.Context
	ns        *corev1.Namespace
	clusterNs string
}

// key returns the namespaced name of the cluster.
func (sc *upgradeSpecContext) key(clusterName string) types.NamespacedName {
	return types.NamespacedName{Name: clusterName, Namespace: sc.clusterNs}
}

// setupUpgradeSpecContext registers the namespace lifecycle of an Ordered container.
func setupUpgradeSpecContext(clusterName string) *upgradeSpecContext {
	sc := &upgradeSpecContext{}
	framework.SetupSpecContexts(&sc.suiteCtx, &sc.ctx, 30*time.Minute)

	BeforeAll(func() {
		var err error
		sc.ns, err = framework.CreateNamespace(sc.suiteCtx, k8sClient, "e2e-upgrade-swapped")
		Expect(err).NotTo(HaveOccurred())
		sc.clusterNs = sc.ns.Name
	})

	AfterAll(func() {
		if sc.ns != nil {
			_ = framework.DeleteRedkey(sc.suiteCtx, k8sClient, clusterName, sc.clusterNs)
			_ = framework.DeleteNamespace(sc.suiteCtx, k8sClient, sc.ns)
		}
	})

	AfterEach(func() {
		framework.CollectDebugInfoOnFailure(k8sClient, sc.clusterNs)
	})
	return sc
}

// expectUpgradeKeepsData waits for the upgrade to finish and checks that no key was lost and that
// the cluster ends with primaries slot owners, replicasPerPrimary linked replicas each, and the
// given slot ranges per shard.
func expectUpgradeKeepsData(
	ctx context.Context, clusterName, namespace string, primaries, replicasPerPrimary int, ranges []string,
) {
	By("waiting for the rolling upgrade to finish")
	_, upgradeErr := framework.WaitForActiveConfigApplied(ctx, k8sClient, clusterName, namespace,
		framework.UpgradeTimeout)

	// Check the keys even if the upgrade did not finish, so a stalled upgrade still reports
	// whether data was lost.
	missing := missingUpgradeKeys(ctx, clusterName, namespace)
	_, _ = fmt.Fprintf(GinkgoWriter, "Keys after rolling upgrade (%s): %d of %d missing %v, upgrade error: %v\n",
		clusterName, len(missing), upgradeKeyCount, missing, upgradeErr)
	Expect(missing).To(BeEmpty(), "the Rolling N+1 upgrade must preserve every key")
	Expect(upgradeErr).NotTo(HaveOccurred(), "the rolling upgrade did not finish")
	waitForScaledCluster(ctx, clusterName, namespace, primaries*(1+replicasPerPrimary))
	expectRoleTopology(ctx, clusterName, namespace, primaries, replicasPerPrimary, ranges)
}

// swappedRolesUpgradeSpecs registers the specs of one variant inside an Ordered container: a
// coordinated failover swaps the roles of the shard of ordinal 0 before the upgrade. The persistent
// variant then swaps the roles of another shard and upgrades back to the previous image.
func swappedRolesUpgradeSpecs(clusterName string, persistent bool) {
	ordinal0 := clusterName + "-0"
	replicaOfOrdinal0 := clusterName + "-3" // P + 0*R + 0
	swapped := map[string]string{replicaOfOrdinal0: "master", ordinal0: "slave"}
	var ranges []string

	sc := setupUpgradeSpecContext(clusterName)

	It("creates the cluster and inserts data", func() {
		createReplicatedCluster(sc.ctx, clusterName, sc.clusterNs, persistent, 1)
	})

	It("swaps the roles of the shard of ordinal 0 with a coordinated failover", func() {
		By(fmt.Sprintf("verifying the creation layout: %s replicates %s", replicaOfOrdinal0, ordinal0))
		Eventually(func(g Gomega) {
			expectRedisRoles(g, sc.clusterNs, map[string]string{ordinal0: "master", replicaOfOrdinal0: "slave"})
		}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
		t := shardTopology(sc.ctx, clusterName, sc.clusterNs, 3, 1)
		owner, _ := t.Pod(ordinal0)
		Expect(t.ReplicasOf(owner.Myself.ID)).To(ConsistOf(HaveField("Pod", replicaOfOrdinal0)))

		failoverReplica(sc.clusterNs, replicaOfOrdinal0)
		Eventually(func(g Gomega) { expectRedisRoles(g, sc.clusterNs, swapped) },
			framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
		waitForHealthy(sc.ctx, clusterName, sc.clusterNs)

		By("verifying the roles stay swapped over several Robin reconcile cycles")
		Consistently(func(g Gomega) { expectRedisRoles(g, sc.clusterNs, swapped) },
			30*time.Second, 5*time.Second).Should(Succeed())
		ranges = shardTopology(sc.ctx, clusterName, sc.clusterNs, 3, 1).SlotRanges()
	})

	It("upgrades the Redis image preserving all data and the shards", func() {
		triggerImageUpgrade(sc.ctx, sc.key(clusterName), getRedisUpgradeImage())
		expectUpgradeKeepsData(sc.ctx, clusterName, sc.clusterNs, 3, 1, ranges)
	})

	if !persistent {
		return
	}

	It("swaps the roles of another shard and upgrades back to the previous image", func() {
		t := shardTopology(sc.ctx, clusterName, sc.clusterNs, 3, 1)
		owners := t.SlotOwners()
		replica := t.ReplicasOf(owners[len(owners)-1].Myself.ID)[0]
		failoverReplica(sc.clusterNs, replica.Pod)
		waitForHealthy(sc.ctx, clusterName, sc.clusterNs)
		ranges = shardTopology(sc.ctx, clusterName, sc.clusterNs, 3, 1).SlotRanges()

		triggerImageUpgrade(sc.ctx, sc.key(clusterName), framework.GetRedisImage())
		expectUpgradeKeepsData(sc.ctx, clusterName, sc.clusterNs, 3, 1, ranges)
	})
}

// scaledUpUpgradeSpecs registers specs that scale a 3x1 cluster up to 4 primaries, which adds the
// new shard on the highest ordinals, and then upgrade it.
func scaledUpUpgradeSpecs(clusterName string) {
	var ranges []string

	sc := setupUpgradeSpecContext(clusterName)

	It("creates the cluster and inserts data", func() {
		createReplicatedCluster(sc.ctx, clusterName, sc.clusterNs, false, 1)
	})

	It("scales up from 3 to 4 primaries preserving data", func() {
		updateClusterTopology(sc.ctx, sc.key(clusterName), func(c *redkeyv1beta1.Redkey) {
			c.Spec.Primaries = 4
		})
		waitForScaledCluster(sc.ctx, clusterName, sc.clusterNs, 8)
		ranges = shardTopology(sc.ctx, clusterName, sc.clusterNs, 4, 1).SlotRanges()
		Expect(missingUpgradeKeys(sc.ctx, clusterName, sc.clusterNs)).To(BeEmpty())
	})

	It("upgrades the Redis image preserving all data and the shards", func() {
		triggerImageUpgrade(sc.ctx, sc.key(clusterName), getRedisUpgradeImage())
		expectUpgradeKeepsData(sc.ctx, clusterName, sc.clusterNs, 4, 1, ranges)
	})
}

// twoReplicasFailoverUpgradeSpecs registers specs that fail over to the first replica of one shard
// and to the second replica of another on a 3x2 cluster, and then upgrade it.
func twoReplicasFailoverUpgradeSpecs(clusterName string) {
	var ranges []string

	sc := setupUpgradeSpecContext(clusterName)

	It("creates the cluster and inserts data", func() {
		createReplicatedCluster(sc.ctx, clusterName, sc.clusterNs, false, 2)
	})

	It("fails over to the first replica of a shard and to the second replica of another", func() {
		t := shardTopology(sc.ctx, clusterName, sc.clusterNs, 3, 2)
		owners := t.SlotOwners()
		first := t.ReplicasOf(owners[0].Myself.ID)[0]
		second := t.ReplicasOf(owners[1].Myself.ID)[1]
		failoverReplica(sc.clusterNs, first.Pod)
		failoverReplica(sc.clusterNs, second.Pod)
		waitForHealthy(sc.ctx, clusterName, sc.clusterNs)
		ranges = shardTopology(sc.ctx, clusterName, sc.clusterNs, 3, 2).SlotRanges()
	})

	It("upgrades the Redis image preserving all data and the shards", func() {
		triggerImageUpgrade(sc.ctx, sc.key(clusterName), getRedisUpgradeImage())
		expectUpgradeKeepsData(sc.ctx, clusterName, sc.clusterNs, 3, 2, ranges)
	})
}

// deletePrimaryPod deletes a primary pod, as a node drain would, and waits until its replica took
// over the shard.
func deletePrimaryPod(ctx context.Context, namespace, podName, replicaPod string) {
	By(fmt.Sprintf("deleting the primary pod %s", podName))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace}}
	Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
	Eventually(func(g Gomega) { expectRedisRoles(g, namespace, map[string]string{replicaPod: "master"}) },
		framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
}

// recreatePod deletes a pod, as a node drain would, and waits until the StatefulSet recreated it and
// it is Ready. It does not wait for a failover: a persistent pod that comes back before
// cluster-node-timeout keeps its role.
func recreatePod(ctx context.Context, namespace, podName string) {
	By(fmt.Sprintf("deleting the pod %s", podName))
	key := types.NamespacedName{Name: podName, Namespace: namespace}
	old := &corev1.Pod{}
	Expect(k8sClient.Get(ctx, key, old)).To(Succeed())
	Expect(k8sClient.Delete(ctx, old)).To(Succeed())
	Eventually(func(g Gomega) {
		pod := &corev1.Pod{}
		g.Expect(k8sClient.Get(ctx, key, pod)).To(Succeed())
		g.Expect(pod.UID).NotTo(Equal(old.UID), "%s not recreated yet", podName)
		g.Expect(framework.IsPodReady(pod)).To(BeTrue(), "%s not Ready yet", podName)
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
}

// midUpgradeFailoverSpecs registers the specs of a variant that disrupts shards during the upgrade,
// on a 3x1 cluster created with the primaries on ordinals 0..2. The upgrade walks partitions 2, 1
// and 0, starting with the shard on the highest ordinals:
//   - while it works on partition 2 or 1, the shard of ordinal 0 (not processed yet) is disrupted:
//     its primary pod is deleted, so it comes back with the new template;
//   - once it works on partition 0, the shard on ordinals 2 and 5 (already upgraded, with its
//     primary on ordinal 2) is disrupted: ordinal 5 takes it over.
//
// On the ephemeral cluster both disruptions delete the primary pod, which rejoins empty with a new
// node ID after its replica took over. On the persistent one the first recreates the pod (it may
// keep its role) and the second is a coordinated CLUSTER FAILOVER (the old primary stays a replica).
func midUpgradeFailoverSpecs(clusterName string, persistent bool) {
	var ranges []string

	sc := setupUpgradeSpecContext(clusterName)

	disruptShard0 := func() {
		if persistent {
			recreatePod(sc.ctx, sc.clusterNs, clusterName+"-0")
		} else {
			deletePrimaryPod(sc.ctx, sc.clusterNs, clusterName+"-0", clusterName+"-3")
		}
	}
	disruptShard2 := func() {
		if persistent {
			failoverReplica(sc.clusterNs, clusterName+"-5")
		} else {
			deletePrimaryPod(sc.ctx, sc.clusterNs, clusterName+"-2", clusterName+"-5")
		}
	}

	It("creates the cluster and inserts data", func() {
		createReplicatedCluster(sc.ctx, clusterName, sc.clusterNs, persistent, 1)
		ranges = shardTopology(sc.ctx, clusterName, sc.clusterNs, 3, 1).SlotRanges()
	})

	It("upgrades the Redis image with disruptions during the upgrade, preserving all data", func() {
		triggerImageUpgrade(sc.ctx, sc.key(clusterName), getRedisUpgradeImage())

		By("disrupting the shard of ordinal 0 before the upgrade reaches it")
		waitForUpgradeStep(sc.ctx, clusterName, sc.clusterNs, func(substatus string, partition int) bool {
			return isShardStep(substatus) && partition >= 1
		})
		disruptShard0()

		By("disrupting the shard on ordinals 2 and 5 after the upgrade processed it")
		waitForUpgradeStep(sc.ctx, clusterName, sc.clusterNs, func(substatus string, partition int) bool {
			return isShardStep(substatus) && partition == 0
		})
		Eventually(func(g Gomega) {
			expectRedisRoles(g, sc.clusterNs, map[string]string{clusterName + "-2": "master", clusterName + "-5": "slave"})
		}, framework.HealthTimeout, time.Second).Should(Succeed())
		disruptShard2()

		expectUpgradeKeepsData(sc.ctx, clusterName, sc.clusterNs, 3, 1, ranges)
	})
}

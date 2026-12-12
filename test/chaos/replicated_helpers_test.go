// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/inditextech/redkey-operator/test/chaos/framework"
	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// The specs for clusters with replicas (label "replicated") share a fixture that builds the cluster,
// writes control data, drives load and verifies the recovery from the live topology. They never
// identify a primary or a replica by its StatefulSet ordinal: faults target the roles the Redis
// nodes report, and the ordinal is used only to know which pods a scale-down removes.

const (
	// ballastKeys and ballastSize are the data without TTL written before each spec, so
	// synchronizations and slot migrations move real data. They fit the memory of the nodes together
	// with the k6 load, which has a TTL and is what volatile-lru evicts.
	ballastKeys = 60000
	ballastSize = 1024

	// replicatedK6VUs are the virtual users of the k6 load on clusters with replicas; the persistent
	// ones use fewer because every write also goes to the AOF.
	replicatedK6VUs  = 4
	persistentK6VUs  = 2
	probeName        = "probe"
	recoveryPoll     = 3 * time.Second
	recoveryTimeout  = 10 * time.Minute
	podReplaceBudget = 5 * time.Minute
)

// replicatedFixture is a cluster with replicas under test.
type replicatedFixture struct {
	namespace  *corev1.Namespace
	primaries  int
	replicas   int
	persistent bool
	// ranges are the slot ranges of the shards, sorted: they must not change while the cluster keeps
	// its number of primaries. nil skips the check.
	ranges []string
	k6     string
	probe  *e2e.WriterPod
	// nodeTimeout is the cluster-node-timeout of the cluster, which the client limits are relative to.
	nodeTimeout time.Duration
}

// newReplicatedFixture creates the cluster, waits until it is Ready with the expected roles, writes
// the control keys and the ballast, and waits until every replica holds the control keys.
func newReplicatedFixture(prefix string, opts framework.ClusterOptions) *replicatedFixture {
	fx := &replicatedFixture{
		primaries:  int(opts.Primaries),
		replicas:   int(opts.ReplicasPerPrimary),
		persistent: opts.Persistent,
	}
	fx.namespace = setupChaosNamespaceWith(prefix, opts)

	By("verifying the roles of the new cluster")
	Eventually(func(g Gomega) {
		t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(t.Verify(fx.primaries, fx.replicas)).To(Succeed(), "topology: %s", t)
	}, recoveryTimeout, recoveryPoll).Should(Succeed())

	By("writing control keys and ballast")
	pod := clusterName + "-0"
	Expect(framework.SeedControlKeys(fx.ns(), pod, framework.ControlKeyCount)).To(Succeed())
	Expect(framework.SeedBallast(ctx, fx.ns(), pod, ballastKeys, ballastSize)).To(Succeed())
	fx.ranges = fx.topology().SlotRanges()
	fx.nodeTimeout = framework.NodeTimeout(ctx, fx.ns(), pod)
	fx.expectControlData()
	return fx
}

func (fx *replicatedFixture) ns() string { return fx.namespace.Name }

// teardown stops the load and deletes the namespace.
func (fx *replicatedFixture) teardown() {
	if fx == nil {
		return
	}
	teardownChaosNamespace(fx.namespace, fx.k6)
}

// startLoad starts the k6 load generator and the client probe.
func (fx *replicatedFixture) startLoad() {
	vus := replicatedK6VUs
	if fx.persistent {
		vus = persistentK6VUs
	}
	By(fmt.Sprintf("starting k6 load (%d VUs) and the client probe", vus))
	fx.k6 = startK6WithVUs(fx.ns(), clusterName, vus)
	probe, err := e2e.StartWriterPod(ctx, k8sClient, fx.ns(), probeName, clusterName, framework.ProbeKeyPrefix)
	Expect(err).NotTo(HaveOccurred(), "failed to start the client probe")
	fx.probe = probe
}

// topology reads the live topology, retrying while a pod does not answer.
func (fx *replicatedFixture) topology() *e2e.Topology {
	var t *e2e.Topology
	Eventually(func() error {
		var err error
		t, err = e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
		return err
	}, 2*time.Minute, time.Second).Should(Succeed())
	return t
}

// expectControlData requires every control key on the slot-owning primaries and a complete copy of
// them on every replica.
func (fx *replicatedFixture) expectControlData() {
	By("verifying the control keys on the primaries and on every replica")
	Eventually(func(g Gomega) {
		missing, err := framework.MissingControlKeys(ctx, k8sClient, fx.ns(), clusterName)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(missing).To(BeEmpty(), "control keys lost")
		gaps, err := framework.ReplicaControlKeyGaps(ctx, k8sClient, fx.ns(), clusterName)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(gaps).To(BeEmpty(), "replicas without a complete copy")
	}, recoveryTimeout, recoveryPoll).Should(Succeed())
}

// waitRecovered waits until the cluster is back to the state a fault must leave it in: the Redkey is
// Ready and Healthy, the roles are the expected ones with every replica linked, the shards keep their
// slot ranges, every control key is served and replicated, and a client can write and read.
func (fx *replicatedFixture) waitRecovered(what string) {
	By(fmt.Sprintf("waiting for the cluster to recover from %s", what))
	Expect(framework.WaitForChaosReady(
		ctx, k8sClient, k8sClientset, fx.ns(), clusterName, chaosReadyTimeout,
	)).To(Succeed(), "the Redkey did not become Ready after %s", what)

	Eventually(func(g Gomega) {
		t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(t.Verify(fx.primaries, fx.replicas)).To(Succeed(), "topology: %s", t)
		if fx.ranges != nil {
			g.Expect(t.SlotRanges()).To(Equal(fx.ranges), "the slot range of each shard must not change: %s", t)
		}
	}, recoveryTimeout, recoveryPoll).Should(Succeed(), "the roles did not recover after %s", what)

	fx.expectControlData()
	fx.expectClient(what)
}

// expectClient requires a client inside the cluster's network to write and read a key now.
func (fx *replicatedFixture) expectClient(label string) {
	if fx.probe == nil {
		return
	}
	By("verifying a client can write and read")
	key := fmt.Sprintf("%s:rt:%d", framework.ProbeKeyPrefix, time.Now().UnixNano())
	Eventually(func() error { return fx.probe.RoundTrip(ctx, clusterName, key) }, 2*time.Minute, 2*time.Second).
		Should(Succeed(), "no client could write and read after %s", label)
}

// checkProbe logs what the client probe saw in [from, to], a window with the given number of faults:
// how many writes were acknowledged and how many failed, the longest time without an acknowledged
// write and the longest run of failures. It then compares it with the limits and fails the spec when
// the client saw more (see CHAOS_CLIENT_LIMITS and CHAOS_CLIENT_LIMITS_FACTOR).
func (fx *replicatedFixture) checkProbe(what string, from, to time.Time, limits framework.ClientLimits, faults int) {
	GinkgoHelper()
	if fx.probe == nil {
		return
	}
	res, err := fx.probe.Result(ctx)
	if err != nil {
		GinkgoWriter.Printf("PROBE %s: cannot read the probe log: %v\n", what, err)
		return
	}
	w := res.Window(from, to)
	GinkgoWriter.Printf("PROBE %s: window %s, %d writes acknowledged, %d failed, longest time without an "+
		"acknowledged write %s, longest failure streak %d\n", what, to.Sub(from).Round(time.Second), w.Acked,
		w.Failed, w.Gap.Round(100*time.Millisecond), w.Streak)

	mode := framework.GetClientLimitsMode()
	if mode == framework.LimitsOff {
		return
	}
	allowance := limits.Allow(faults, fx.nodeTimeout, framework.GetClientLimitsFactor())
	GinkgoWriter.Printf("LIMITS %s: %s\n", what, allowance.Usage(w))
	violations := allowance.Violations(w)
	if len(violations) == 0 {
		return
	}
	msg := fmt.Sprintf("the client probe saw too much during %s (%d faults): %s", what, faults,
		strings.Join(violations, "; "))
	if mode == framework.LimitsWarn {
		GinkgoWriter.Printf("LIMITS WARNING: %s\n", msg)
		return
	}
	Fail(msg)
}

// deleteAndRecover deletes a pod, waits for its replacement and for the cluster to recover, and
// checks what the client saw meanwhile against limits. It fails if the pod was not actually replaced.
func (fx *replicatedFixture) deleteAndRecover(pod, what string, limits framework.ClientLimits) {
	By(fmt.Sprintf("deleting %s (%s)", pod, what))
	start := time.Now()
	uid, err := framework.DeletePodNamed(ctx, k8sClientset, fx.ns(), pod)
	Expect(err).NotTo(HaveOccurred())
	Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), pod, uid, podReplaceBudget)).To(Succeed())
	fx.waitRecovered(what)
	fx.checkProbe(what, start, time.Now(), limits, 1)
}

// podUID returns the current UID of a pod.
func (fx *replicatedFixture) podUID(pod string) string {
	uid, err := framework.PodUID(ctx, k8sClientset, fx.ns(), pod)
	Expect(err).NotTo(HaveOccurred())
	return string(uid)
}

// finish stops the probe, logs its totals and requires the k6 load to be alive.
func (fx *replicatedFixture) finish() {
	if fx.probe != nil {
		res, err := fx.probe.Stop(ctx)
		Expect(err).NotTo(HaveOccurred())
		GinkgoWriter.Printf("PROBE total: %d writes acknowledged, %d failed, longest failure streak %d, "+
			"first failures %v\n", len(res.Acked), res.Errors, res.LongestErrorStreak, res.SampleErrors)
	}
	if fx.k6 != "" {
		verifyK6Healthy(fx.ns())
	}
}

// failover runs a coordinated CLUSTER FAILOVER on a replica, as a planned failover would, and waits
// until it is a primary.
func (fx *replicatedFixture) failover(pod string) {
	By(fmt.Sprintf("running CLUSTER FAILOVER on %s", pod))
	Eventually(func(g Gomega) {
		out, _, err := e2e.ExecInPodContext(ctx, fx.ns(), pod, "", "redis-cli cluster failover")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(out)).To(Equal("OK"))
	}, 2*time.Minute, 2*time.Second).Should(Succeed())
	Eventually(func(g Gomega) {
		p, ok := fx.topology().Pod(pod)
		g.Expect(ok).To(BeTrue())
		g.Expect(p.Myself.IsPrimary()).To(BeTrue(), "%s is still a replica", pod)
	}, time.Minute, time.Second).Should(Succeed())
}

// stallMigrations makes the Redis nodes hold every atomic slot migration they are the source of at
// the point just before the handoff (stall) or lets them continue (!stall), so a migration stays in
// progress for as long as a spec needs to cut Robin off in the middle of it. Pods that cannot be
// reached are skipped.
func (fx *replicatedFixture) stallMigrations(stall bool) {
	arguments := "'' ''"
	if stall {
		arguments = "migrate-main-channel handoff-prep"
	}
	pods, err := k8sClientset.CoreV1().Pods(fx.ns()).List(ctx, metav1.ListOptions{
		LabelSelector: framework.RedisPodsSelector(clusterName),
	})
	Expect(err).NotTo(HaveOccurred())
	By(fmt.Sprintf("setting the atomic slot migration stall to %t on %d pods", stall, len(pods.Items)))
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil || !framework.IsPodReady(pod) {
			continue
		}
		execCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, stderr, err := e2e.ExecInPodContext(execCtx, fx.ns(), pod.Name, "", "redis-cli DEBUG ASM-FAILPOINT "+arguments)
		cancel()
		if err != nil {
			GinkgoWriter.Printf("ASM stall=%t on %s ignored: %v (%s)\n", stall, pod.Name, err, stderr)
		}
	}
}

// activeSubstatus returns the substatus of the active RedkeyConfig ("" if there is none).
func (fx *replicatedFixture) activeSubstatus() string {
	configs, err := e2e.ListConfigs(ctx, k8sClient, clusterName, fx.ns())
	if err != nil || len(configs) == 0 {
		return ""
	}
	return configs[len(configs)-1].Status.Substatus.Status
}

// waitForSubstatus polls the active config's substatus until match accepts it and returns it.
func (fx *replicatedFixture) waitForSubstatus(
	what string, interval time.Duration, match func(substatus string) bool,
) string {
	By(fmt.Sprintf("waiting for %s", what))
	var seen string
	Eventually(func() bool {
		seen = fx.activeSubstatus()
		return match(seen)
	}, 10*time.Minute, interval).Should(BeTrue(), "%s was not observed", what)
	return seen
}

// restartRobin deletes the Robin pod and waits until a new one is Ready.
func (fx *replicatedFixture) restartRobin() {
	By("restarting Robin")
	pod, err := e2e.RestartRobin(ctx, k8sClient, fx.ns(), clusterName, 3*time.Minute)
	Expect(err).NotTo(HaveOccurred())
	GinkgoWriter.Printf("Robin restarted: %s is the new pod\n", pod)
}

// startFailProbe starts the probe that records every slot owner that is flagged failing, or whose
// pod terminates or disappears, so planned operations can be required never to take one down.
func (fx *replicatedFixture) startFailProbe() *e2e.FailProbe {
	return e2e.StartFailProbe(k8sClient, fx.ns(), clusterName, time.Second)
}

// expectNoSlotOwnerDown stops the probe and requires that no slot owner went down.
func expectNoSlotOwnerDown(probe *e2e.FailProbe, operation string) {
	events := probe.Stop()
	Expect(events).To(BeEmpty(), "%s must never take down a node that serves slots: %s", operation,
		e2e.SummarizeFailEvents(events))
}

// faultKinds is the number of kinds of fault planFault knows.
const faultKinds = 6

// faultPlan is a fault on a cluster with replicas: the Redis pods to delete and whether Robin or the
// operator are deleted with them, and the limits of what a client may see meanwhile.
type faultPlan struct {
	desc     string
	victims  []string
	robin    bool
	operator bool
	limits   framework.ClientLimits
}

// linkedReplica returns a replica of the shard that is linked to its primary, preferring it over one
// that is not, or the empty string when the shard has none.
func linkedReplica(t *e2e.Topology, owner e2e.RedisPodState) string {
	replicas := t.ReplicasOf(owner.Myself.ID)
	for _, r := range replicas {
		if r.MasterLinkUp {
			return r.Pod
		}
	}
	if len(replicas) > 0 {
		return replicas[0].Pod
	}
	return ""
}

// planFault plans one fault of the given kind on random shards of the topology: 0 a replica, 1 a
// primary, 2 Robin and a replica, 3 Robin and a primary, 4 the operator and a primary, 5 a replica
// and the primary of another shard. A fault never takes two copies of the same shard.
func planFault(rng *rand.Rand, t *e2e.Topology, kind int) faultPlan {
	owners := t.SlotOwners()
	a := owners[rng.Intn(len(owners))]
	replica := linkedReplica(t, a)
	if len(owners) < 2 {
		kind = min(kind, 4)
	}
	other := a
	if len(owners) > 1 {
		other = owners[(indexOfPod(owners, a.Pod)+1+rng.Intn(len(owners)-1))%len(owners)]
	}
	switch kind {
	case 0:
		return faultPlan{desc: "a replica", victims: []string{replica}, limits: framework.LimitsReplicaFault}
	case 1:
		return faultPlan{desc: "a primary", victims: []string{a.Pod}, limits: framework.LimitsPrimaryFault}
	case 2:
		return faultPlan{desc: "Robin and a replica", victims: []string{replica}, robin: true,
			limits: framework.LimitsReplicaFault}
	case 3:
		return faultPlan{desc: "Robin and a primary", victims: []string{a.Pod}, robin: true,
			limits: framework.LimitsPrimaryFault}
	case 4:
		return faultPlan{desc: "the operator and a primary", victims: []string{a.Pod}, operator: true,
			limits: framework.LimitsPrimaryFault}
	default:
		return faultPlan{desc: "a replica and the primary of another shard", victims: []string{replica, other.Pod},
			limits: framework.LimitsPrimaryFault}
	}
}

// inject deletes the pods of the plan, with their normal grace period, and returns the UID each
// Redis pod had so awaitReplaced can tell its replacement apart.
func (fx *replicatedFixture) inject(plan faultPlan) map[string]types.UID {
	if plan.robin {
		Expect(framework.DeleteRobinPods(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())
	}
	if plan.operator {
		Expect(framework.DeleteOperatorPods(ctx, k8sClientset, fx.ns())).To(Succeed())
	}
	uids := map[string]types.UID{}
	for _, pod := range plan.victims {
		uid, err := framework.DeletePodNamed(ctx, k8sClientset, fx.ns(), pod)
		Expect(err).NotTo(HaveOccurred())
		uids[pod] = uid
	}
	return uids
}

// awaitReplaced waits until every deleted pod has a Ready replacement.
func (fx *replicatedFixture) awaitReplaced(uids map[string]types.UID) {
	for pod, uid := range uids {
		Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), pod, uid, podReplaceBudget)).To(Succeed())
	}
}

// everyShardRedundant reports whether every slot owner has at least one replica linked to it: the
// condition under which a pod may be deleted without taking the last valid copy of a shard.
func (fx *replicatedFixture) everyShardRedundant() bool {
	t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
	if err != nil {
		return false
	}
	owners := t.SlotOwners()
	if len(owners) == 0 {
		return false
	}
	for _, owner := range owners {
		linked := false
		for _, r := range t.ReplicasOf(owner.Myself.ID) {
			linked = linked || r.MasterLinkUp
		}
		if !linked {
			return false
		}
	}
	return true
}

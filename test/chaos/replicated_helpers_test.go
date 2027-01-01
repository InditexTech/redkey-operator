// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	// replicatedK6VUs are the virtual users of the k6 load on clusters with replicas; the persistent
	// ones use fewer because every write also goes to the AOF.
	replicatedK6VUs = 4
	persistentK6VUs = 2
	probeName       = "probe"
	recoveryPoll    = 3 * time.Second
)

// The recovery timeouts are variables because the bigdata variant scales them with its dataset (see
// scaleTimeoutsForDataset).
var (
	recoveryTimeout  = 10 * time.Minute
	podReplaceBudget = 5 * time.Minute
)

// ballastKeys and ballastSize are the data without TTL written before each spec, so synchronizations and
// slot migrations move real data. They fit the memory of the nodes together with the k6 load, which has a
// TTL and is what volatile-lru evicts. CHAOS_BALLAST_KEYS and CHAOS_BALLAST_SIZE change them.
var (
	ballastKeys = framework.BallastKeys()
	ballastSize = framework.BallastSize()
)

// smokeIf labels a spec generated in a loop as part of the smoke level only when it is the
// representative one of the loop.
func smokeIf(smoke bool) Labels {
	if smoke {
		return Label("smoke")
	}
	return Label()
}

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
	// recoveryUnit is what the bounds of a recovery are counted in: the node timeout plus the time a pod took to
	// be Ready when the cluster was created (see framework.RecoveryUnit). recovered is what the last recovery
	// took, until checkProbe compares it with the bounds.
	recoveryUnit time.Duration
	recovered    *framework.RecoveryMeasure
	// logOnly makes checkProbe log what the client probe saw without comparing it with the client limits,
	// which were calibrated with the regular dataset (see the bigdata variant).
	logOnly bool
	// partitionChecked and partitionOK record whether the pods can be partitioned (partitionPossible).
	partitionChecked bool
	partitionOK      bool
	// lossy is a cluster whose lost primaries lose their data by design: an ephemeral one without
	// replicas. Its slots are covered again by an empty node, so the shards do not keep their slot
	// ranges and the control keys of a lost primary are gone; allowedLoss are the slots whose control
	// keys may be gone after the window in progress (see expectSurvivors).
	lossy       bool
	allowedLoss map[int]bool
	// faultAt is when the first fault of the window in progress was injected, or zero when none was: the
	// recovery is timed from it (see markFault and waitRecovered).
	faultAt time.Time
	// softPartitionCheck makes a partition that nothing flagged a note instead of a failure (the soak
	// injects hundreds, on a loaded runner); partitions and unprovenPartitions count them for its summary.
	softPartitionCheck             bool
	partitions, unprovenPartitions int
	// skipVanishedVictims makes inject skip a victim that is not a running pod when its turn comes, and count it in
	// skippedFaults. The soak needs it: an operation that runs meanwhile replaces pods on its own (an upgrade recycles
	// the sources of its step, a scale removes pods), between the topology that the fault is planned from and the
	// moment it is injected (redkey-operator#265). A spec that chooses its victim on purpose fails instead.
	skipVanishedVictims bool
	skippedFaults       int
}

// newReplicatedFixture creates the cluster, waits until it is Ready with the expected roles, writes
// the control keys and the ballast, and waits until every replica holds the control keys.
func newReplicatedFixture(prefix string, opts framework.ClusterOptions) *replicatedFixture {
	return newReplicatedFixtureWithBallast(prefix, opts, ballastKeys, ballastSize)
}

// newReplicatedFixtureWithBallast is newReplicatedFixture with the given ballast: how many keys and the size
// in bytes of each value.
func newReplicatedFixtureWithBallast(prefix string, opts framework.ClusterOptions, keys, size int) *replicatedFixture {
	fx := &replicatedFixture{
		primaries:   int(opts.Primaries),
		replicas:    int(opts.ReplicasPerPrimary),
		persistent:  opts.Persistent,
		lossy:       !opts.Persistent && opts.ReplicasPerPrimary == 0,
		allowedLoss: map[int]bool{},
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
	Expect(framework.SeedBallast(ctx, fx.ns(), pod, keys, size)).To(Succeed())
	fx.ranges = fx.topology().SlotRanges()
	fx.nodeTimeout = framework.NodeTimeout(ctx, fx.ns(), pod)
	podReady := framework.PodReadyTime(ctx, k8sClient, fx.ns(), clusterName)
	fx.recoveryUnit = framework.RecoveryUnit(fx.nodeTimeout, podReady)
	GinkgoWriter.Printf("BOUNDS UNIT: node timeout %s + pod Ready %s = %s\n", fx.nodeTimeout, podReady, fx.recoveryUnit)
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
	began := time.Now()
	rec := framework.StartRecovery(began)
	Expect(framework.WaitForChaosReady(
		ctx, k8sClient, k8sClientset, fx.ns(), clusterName, chaosReadyTimeout,
	)).To(Succeed(), "the Redkey did not become Ready after %s", what)
	rec.Mark("Ready", time.Now())

	Eventually(func(g Gomega) {
		t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(t.Verify(fx.primaries, fx.replicas)).To(Succeed(), "topology: %s", t)
		// The slots of a lost primary of a lossy cluster are covered again by another node.
		if fx.ranges != nil && !fx.lossy {
			g.Expect(t.SlotRanges()).To(Equal(fx.ranges), "the slot range of each shard must not change: %s", t)
		}
	}, recoveryTimeout, recoveryPoll).Should(Succeed(), "the roles did not recover after %s", what)
	rolesAt := time.Now()
	rec.Mark("roles", rolesAt)

	if fx.lossy {
		fx.expectSurvivors(what)
	} else {
		fx.expectControlData()
	}
	rec.Mark("control keys", time.Now())
	fx.expectClient(what)
	rec.Mark("client", time.Now())
	fx.expectControlPlane("the recovery from " + what)
	rec.Mark("control plane", time.Now())
	fx.logRecovery(what, began, rolesAt, rec)
	fx.waitBalanced(what)
}

// waitBalanced waits, in a cluster that loses its data, until every primary owns its share of the slots, and logs how
// long it took after the recovery (BALANCE). Robin rebalances after it has covered the slots of a lost primary, and the
// next fault must not hit the primary that is receiving them: the slots that it was handed in the meantime are lost
// with it and are not in the ones that the fault was planned with (redkey-operator#278). It is not part of the
// recovery, which is bounded and logged before it: the cluster is usable while the rebalance runs, and the bounds were
// calibrated without it (redkey-operator#283).
func (fx *replicatedFixture) waitBalanced(what string) {
	if !fx.lossy {
		return
	}
	began := time.Now()
	Eventually(func(g Gomega) {
		t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
		g.Expect(err).NotTo(HaveOccurred())
		counts := make([]int, 0, len(t.SlotOwners()))
		for _, owner := range t.SlotOwners() {
			counts = append(counts, len(framework.ExpandSlotRanges(owner.Myself.OwnedSlots())))
		}
		g.Expect(framework.SlotsBalanced(counts)).To(Succeed(), "a rebalance is still handing slots over: %s", t)
	}, recoveryTimeout, recoveryPoll).Should(Succeed(), "the slots were not balanced after %s", what)
	GinkgoWriter.Printf("BALANCE %s: balanced %s after the recovery\n", what, framework.RoundDuration(time.Since(began)))
}

// markFault records the time of a fault that is about to be injected, if it is the first of the window in
// progress, so that the recovery is timed from it.
func (fx *replicatedFixture) markFault() {
	if fx.faultAt.IsZero() {
		fx.faultAt = time.Now()
	}
}

// logRecovery logs how long the window took to recover (see framework.RecoveryLine) and starts a new one.
// The redundancy is only said for a cluster with replicas, and it is an upper bound: the roles are only
// verified once every replica is linked, so a shard cannot have been without one for longer.
func (fx *replicatedFixture) logRecovery(what string, began, rolesAt time.Time, rec *framework.Recovery) {
	var sinceFault, redundancy time.Duration
	if !fx.faultAt.IsZero() {
		sinceFault = time.Since(fx.faultAt)
		if fx.replicas > 0 {
			redundancy = rolesAt.Sub(fx.faultAt)
		}
	}
	waited := time.Since(began)
	GinkgoWriter.Println(framework.RecoveryLine(what, sinceFault, waited, redundancy, rec))
	fx.recovered = &framework.RecoveryMeasure{Back: sinceFault, Waited: waited, Exposure: redundancy}
	fx.faultAt = time.Time{}
}

// expectControlPlane requires that neither the operator nor Robin misbehaved: no container of either was
// restarted by itself, and Robin recovered no panic. The cluster converging does not say so, because Robin
// goes on after a panic and a container that is killed comes back; a spec that deletes them on purpose has
// checked them first (see framework.RequireControlPlaneHealthy).
func (fx *replicatedFixture) expectControlPlane(what string) {
	GinkgoHelper()
	expectControlPlaneHealthy(fx.ns(), clusterName, what)
}

// beginWindow starts the accounting of what a fault or an operation may lose in a lossy cluster.
func (fx *replicatedFixture) beginWindow() {
	fx.allowedLoss = map[int]bool{}
}

// lossObserveWindow is how long noteLoss keeps reading the views of the survivors after a fault: the victim is
// flagged failing a node timeout after it was lost, and until then it may still be handed slots.
const lossObserveWindow = 12 * time.Second

// noteLoss records, right after a fault is injected, the slots that its victim may take with it: those it owned
// when the fault was planned and those that the survivors say it owns, which covers a slot handed to it between
// the plan and the loss, by a rebalance or a scale. A migration that completes as the pod is deleted is known at
// once by the node that handed the slots over and a moment later by the others, so it reads the views of every
// survivor, not of one, and goes on until the victim is flagged failing or is gone, which is when it can get no
// more (redkey-operator#172). It does nothing in a cluster that does not lose its data.
func (fx *replicatedFixture) noteLoss(plan faultPlan) {
	if !fx.lossy || plan.loss == nil {
		return
	}
	planned := map[int]bool{}
	for _, slot := range framework.ExpandSlotRanges(plan.loss.slots) {
		planned[slot] = true
		fx.allowedLoss[slot] = true
	}
	victim := ""
	if len(plan.victims) > 0 {
		victim = plan.victims[0]
	}
	start := time.Now()
	late := map[int]bool{}
	defer func() {
		// How often a slot is handed to a victim after the fault was planned, which is what the survivors add.
		GinkgoWriter.Printf("LOSS %s: %d slots owned when planned, %d more handed to it before it was lost (read for %s)\n",
			plan.victims, len(planned), len(late), time.Since(start).Round(100*time.Millisecond))
	}()
	deadline := start.Add(lossObserveWindow)
	for {
		views := fx.survivorViews(victim)
		if len(views) == 0 {
			GinkgoWriter.Printf("NOTE: cannot read the view of any node to find the slots of %s\n", plan.victims)
		}
		for _, slot := range framework.SlotsOwnedBy(plan.loss.id, views) {
			if !planned[slot] {
				late[slot] = true
			}
			fx.allowedLoss[slot] = true
		}
		if framework.NodeCannotReceiveSlots(plan.loss.id, views) || !time.Now().Before(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// survivorViews reads CLUSTER NODES from every Redis pod except one, and returns the views of the ones that
// answered.
func (fx *replicatedFixture) survivorViews(except string) [][]e2e.ClusterNode {
	var views [][]e2e.ClusterNode
	for _, pod := range fx.otherRedisPods(except) {
		execCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, _, err := e2e.ExecInPodContext(execCtx, fx.ns(), pod, "", e2e.RedisCliClusterNodes)
		cancel()
		if err == nil {
			views = append(views, e2e.ParseClusterNodes(out))
		}
	}
	return views
}

// expectSurvivors requires, in a lossy cluster, that the only control keys gone are those of the
// slots of a primary that was lost in the window, and writes the missing ones again so that the next
// window starts from all of them. A primary that is lost takes its keys with it by design, but no
// key of a shard that was not hit may disappear.
func (fx *replicatedFixture) expectSurvivors(what string) {
	By("verifying that the only control keys gone are those of a lost primary")
	var missing []string
	Eventually(func(g Gomega) {
		var err error
		missing, err = framework.MissingControlKeys(ctx, k8sClient, fx.ns(), clusterName)
		g.Expect(err).NotTo(HaveOccurred())
		var collateral []string
		for _, key := range missing {
			if !fx.allowedLoss[framework.KeySlot(key)] {
				collateral = append(collateral, key)
			}
		}
		g.Expect(collateral).To(BeEmpty(), "control keys gone from slots that no lost primary owned")
	}, recoveryTimeout, recoveryPoll).Should(Succeed(), "keys of a shard that was not hit were lost after %s", what)
	GinkgoWriter.Printf("LOST after %s: %d of %d control keys, all in the slots of a lost primary\n", what,
		len(missing), framework.ControlKeyCount)
	if len(missing) > 0 {
		Eventually(func() error {
			return framework.SeedControlKeys(fx.ns(), clusterName+"-0", framework.ControlKeyCount)
		}, recoveryTimeout, recoveryPoll).Should(Succeed(), "the control keys could not be written again")
	}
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

// maxDiagnosedWindow is the longest window for which a breach of the client limits prints the diagnostics of
// the window (see framework.WindowDiagnostics): the operations and faults of a soak last minutes, the soak itself
// an hour.
const maxDiagnosedWindow = 30 * time.Minute

// checkProbe logs what the client probe saw in [from, to], a window with the given number of faults:
// how many writes were acknowledged and how many failed, the longest time without an acknowledged
// write and the longest run of failures. It then compares it with the limits and fails the spec when
// the client saw more (see CHAOS_CLIENT_LIMITS and CHAOS_CLIENT_LIMITS_FACTOR), and does the same with
// the time that the recovery of the window took (see checkRecovery).
func (fx *replicatedFixture) checkProbe(what string, from, to time.Time, limits framework.ClientLimits, faults int) {
	GinkgoHelper()
	fx.checkClient(what, from, to, limits, faults)
	fx.checkRecovery(what, limits, faults)
}

// checkRecovery compares how long the recovery that waitRecovered timed last took with the bounds of the limits
// of the window, in recovery units (see framework.RecoveryUnit), and fails the spec when it took more. It is the
// measure that a window with a probe that retries would not show: a recovery of minutes can fail few writes (#160).
// It takes the mode and the factor of the client limits, and a window that was not timed, or whose limits have
// no bounds, is left alone.
func (fx *replicatedFixture) checkRecovery(what string, limits framework.ClientLimits, faults int) {
	GinkgoHelper()
	measure := fx.recovered
	fx.recovered = nil
	mode := framework.GetClientLimitsMode()
	if measure == nil || mode == framework.LimitsOff || fx.logOnly || fx.recoveryUnit == 0 {
		return
	}
	allowance := limits.Recovery.Allow(fx.recoveryUnit, framework.GetClientLimitsFactor(), faults)
	usage := allowance.Usage(*measure)
	if usage == "" {
		return
	}
	GinkgoWriter.Printf("BOUNDS %s: %s\n", what, usage)
	violations := allowance.Violations(*measure)
	if len(violations) == 0 {
		return
	}
	msg := fmt.Sprintf("the recovery from %s took too long, in units of %s: %s", what, fx.recoveryUnit,
		strings.Join(violations, "; "))
	if mode == framework.LimitsWarn {
		GinkgoWriter.Printf("LIMITS WARNING: %s\n", msg)
		return
	}
	Fail(msg)
}

// checkClient is the part of checkProbe that reads the client probe.
func (fx *replicatedFixture) checkClient(what string, from, to time.Time, limits framework.ClientLimits, faults int) {
	GinkgoHelper()
	if fx.probe == nil {
		return
	}
	res, err := fx.probe.Result(ctx)
	if errors.Is(err, e2e.ErrWriterHistoryIncomplete) {
		Fail(fmt.Sprintf("PROBE %s: %v", what, err))
	}
	if err != nil {
		GinkgoWriter.Printf("PROBE %s: cannot read the probe log: %v\n", what, err)
		return
	}
	w := res.Window(from, to)
	GinkgoWriter.Printf("PROBE %s: window %s, %d writes acknowledged, %d failed, longest time without an "+
		"acknowledged write %s, longest failure streak %d\n", what, to.Sub(from).Round(time.Second), w.Acked,
		w.Failed, w.Gap.Round(100*time.Millisecond), w.Streak)

	mode := framework.GetClientLimitsMode()
	if mode == framework.LimitsOff || fx.logOnly {
		return
	}
	// The failovers of the window say whether a long gap had a reason, and an election that expired is allowed the
	// failed writes of one more fault (#208).
	failovers := framework.FailoversSince(ctx, k8sClientset, fx.ns(), clusterName, from)
	if failovers.Any() {
		GinkgoWriter.Printf("FAILOVERS %s: %s\n", what, failovers)
	}
	allowance := limits.AllowWithFailovers(faults, failovers, fx.nodeTimeout, framework.GetClientLimitsFactor())
	GinkgoWriter.Printf("LIMITS %s: %s\n", what, allowance.Usage(w))
	violations := allowance.Violations(w)
	if len(violations) == 0 {
		return
	}
	msg := fmt.Sprintf("the client probe saw too much during %s (%d faults, %s): %s", what, faults, failovers,
		strings.Join(violations, "; "))
	// A passing job leaves no logs, and the pods that were lost took theirs with them: what is left is printed
	// now, while the survivors still hold it. Not for a whole soak, whose logs are those of an hour.
	if to.Sub(from) <= maxDiagnosedWindow {
		GinkgoWriter.Print(framework.WindowDiagnostics(ctx, k8sClientset, fx.ns(), clusterName, from))
	}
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
	fx.markFault()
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
	fx.expectControlPlane("the run")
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
		if pod.DeletionTimestamp != nil {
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

// waitForSubstatus polls the active config's substatus until match accepts it.
func (fx *replicatedFixture) waitForSubstatus(what string, interval time.Duration, match func(substatus string) bool) {
	By(fmt.Sprintf("waiting for %s", what))
	Eventually(func() bool {
		return match(fx.activeSubstatus())
	}, 10*time.Minute, interval).Should(BeTrue(), "%s was not observed", what)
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

// faultKinds is the number of kinds of graceful fault planFault knows (the pods are deleted with
// their grace period), and abruptFaultKinds the number of abrupt ones, which planFault numbers after
// them: see abruptFaults.
const (
	faultKinds       = 6
	abruptFaultKinds = 8
)

// abruptFaults are the abrupt faults planFault knows, in the order of their kind numbers (after
// faultKinds): each fault on a replica and on a primary.
var abruptFaults = [abruptFaultKinds]struct {
	kind    framework.AbruptKind
	primary bool
}{
	{framework.AbruptCrash, false}, {framework.AbruptCrash, true},
	{framework.AbruptKill, false}, {framework.AbruptKill, true},
	{framework.AbruptOOM, false}, {framework.AbruptOOM, true},
	{framework.AbruptPartition, false}, {framework.AbruptPartition, true},
}

// abruptDesc names an abrupt fault on a replica or on a primary.
func abruptDesc(kind framework.AbruptKind, primary bool) string {
	role := "a replica"
	if primary {
		role = "a primary"
	}
	switch kind {
	case framework.AbruptCrash:
		return "a crash of " + role
	case framework.AbruptKill:
		return role + " killed without grace"
	case framework.AbruptOOM:
		return "an OOM kill of " + role
	case framework.AbruptHang:
		return "a hang of " + role
	default:
		return "a partition of " + role
	}
}

// faultPlan is a fault on a cluster with replicas: the Redis pods it hits, how (abrupt is empty for a
// deletion with the grace period), whether Robin or the operator are deleted with them, and the
// limits of what a client may see meanwhile.
type faultPlan struct {
	desc     string
	victims  []string
	abrupt   framework.AbruptKind
	robin    bool
	operator bool
	limits   framework.ClientLimits
	// loss says what the victim may take with it in a lossy cluster (see noteLoss); nil otherwise.
	loss *lossInfo
}

// lossInfo identifies the victim of a fault in a lossy cluster: its node ID and the slots it owned when the fault
// was planned. What it owned by the time it was lost is read from the survivors (see noteLoss).
type lossInfo struct {
	id    string
	slots []string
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

// abruptLimits are the limits of a window in which an abrupt fault hits a replica or a primary: a
// primary that is killed is replaced and failed over like one that is deleted, but one that is
// restarted in place or cut off from the cluster is seen by clients in other ways.
func abruptLimits(kind framework.AbruptKind, primary bool) framework.ClientLimits {
	switch {
	case !primary:
		return framework.LimitsAbruptReplicaFault
	case kind == framework.AbruptPartition:
		return framework.LimitsPartitionedPrimary
	case kind == framework.AbruptHang:
		return framework.LimitsHungPrimary
	case kind == framework.AbruptCrash || kind == framework.AbruptOOM:
		return framework.LimitsRestartedPrimary
	default:
		return framework.LimitsPrimaryFault
	}
}

// abruptPlan plans an abrupt fault on a replica or on the primary of a shard.
func abruptPlan(kind framework.AbruptKind, owner e2e.RedisPodState, replica string, primary bool) faultPlan {
	victim := replica
	if primary {
		victim = owner.Pod
	}
	return faultPlan{desc: abruptDesc(kind, primary), victims: []string{victim}, abrupt: kind,
		limits: abruptLimits(kind, primary)}
}

// planFault plans one fault of the given kind on random shards of the topology. The graceful kinds
// are 0 a replica, 1 a primary, 2 Robin and a replica, 3 Robin and a primary, 4 the operator and a
// primary, 5 a replica and the primary of another shard; the abrupt ones, numbered from faultKinds,
// are in abruptFaults. A fault never takes two copies of the same shard.
func planFault(rng *rand.Rand, t *e2e.Topology, kind int) faultPlan {
	owners := t.SlotOwners()
	a := owners[rng.Intn(len(owners))]
	replica := linkedReplica(t, a)
	if kind >= faultKinds {
		f := abruptFaults[kind-faultKinds]
		return abruptPlan(f.kind, a, replica, f.primary)
	}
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

// randomFaultKind draws the kind of a fault for the soak: half of them graceful and half abrupt. A
// partition is only drawn when partitions are possible.
func (fx *replicatedFixture) randomFaultKind(rng *rand.Rand) int {
	if rng.Intn(2) == 0 {
		return rng.Intn(faultKinds)
	}
	for {
		kind := faultKinds + rng.Intn(abruptFaultKinds)
		if abruptFaults[kind-faultKinds].kind != framework.AbruptPartition || fx.partitionPossible() {
			return kind
		}
	}
}

// planSoakFault draws a fault for the soak from the topology, one that fits the cluster: a cluster without
// replicas can only lose primaries. A crash or an OOM kill of a pod whose container restarted recently becomes a
// kill without grace (see avoidRestartBackoff).
func (fx *replicatedFixture) planSoakFault(rng *rand.Rand, t *e2e.Topology) faultPlan {
	if fx.replicas == 0 {
		return fx.planFaultNoReplicas(rng, t)
	}
	plan := planFault(rng, t, fx.randomFaultKind(rng))
	if len(plan.victims) != 1 {
		return plan
	}
	kind := fx.avoidRestartBackoff(plan.abrupt, plan.victims[0])
	victim, ok := t.Pod(plan.victims[0])
	if kind == plan.abrupt || !ok {
		return plan
	}
	return abruptPlan(kind, victim, victim.Pod, victim.Myself.IsPrimary())
}

// avoidRestartBackoff returns kind, unless it restarts the Redis container of the pod in place (a crash or an OOM
// kill) and that container restarted less than framework.RestartBackoffReset ago: then it returns a kill without
// grace. The kubelet doubles the delay of every restart of a container, from 10 s to 5 min, and forgets it after ten
// minutes without a crash (redkey-operator#199). A persistent primary that was crashed four times in a few minutes
// takes more than a minute to be back, and so does the outage of a primary without replicas: it is the history of the
// pod, not what the system under test does. A kill recreates the pod, which starts with no back-off.
func (fx *replicatedFixture) avoidRestartBackoff(kind framework.AbruptKind, pod string) framework.AbruptKind {
	if kind != framework.AbruptCrash && kind != framework.AbruptOOM {
		return kind
	}
	st, err := framework.RedisContainerStatus(ctx, k8sClientset, fx.ns(), pod)
	if err != nil {
		return kind
	}
	avoided := framework.AvoidRestartBackoff(kind, st, time.Now())
	if avoided != kind {
		GinkgoWriter.Printf("SOAK: the Redis container of %s restarted less than %s ago and the kubelet delays its next "+
			"restart, so %s becomes a kill without grace\n", pod, framework.RestartBackoffReset, abruptName(kind))
	}
	return avoided
}

// planFaultNoReplicas plans a fault on a cluster without replicas, which only has primaries to lose:
// half of them graceful (a primary deleted, alone or together with Robin or with the operator) and
// half abrupt (a crash, a kill without grace, an OOM kill or a partition of a primary). Without a
// failover the shard is out of service until its pod is back, and what clients see depends on how
// the primary was lost (see the LimitsNoReplica limits).
func (fx *replicatedFixture) planFaultNoReplicas(rng *rand.Rand, t *e2e.Topology) faultPlan {
	owners := t.SlotOwners()
	victim := owners[rng.Intn(len(owners))]
	plan := fx.drawFaultNoReplicas(rng, victim)
	if fx.lossy {
		plan.loss = &lossInfo{id: victim.Myself.ID, slots: victim.Myself.OwnedSlots()}
	}
	return plan
}

// drawFaultNoReplicas draws the kind of fault that hits the given primary.
func (fx *replicatedFixture) drawFaultNoReplicas(rng *rand.Rand, victim e2e.RedisPodState) faultPlan {
	limits, restarted := framework.LimitsNoReplicaPrimaryFault, framework.LimitsNoReplicaRestartedPrimary
	if fx.lossy {
		// An ephemeral primary that is lost takes its pod and its data, however it was lost.
		limits, restarted = framework.LimitsNoReplicaLostPrimary, framework.LimitsNoReplicaLostPrimary
	}
	if rng.Intn(2) == 0 {
		switch rng.Intn(3) {
		case 0:
			return faultPlan{desc: "a primary", victims: []string{victim.Pod}, limits: limits}
		case 1:
			return faultPlan{desc: "Robin and a primary", victims: []string{victim.Pod}, robin: true, limits: limits}
		default:
			return faultPlan{desc: "the operator and a primary", victims: []string{victim.Pod}, operator: true,
				limits: limits}
		}
	}
	kind := abruptKinds[rng.Intn(len(abruptKinds))]
	if kind == framework.AbruptPartition && !fx.partitionPossible() {
		kind = framework.AbruptKill
	}
	kind = fx.avoidRestartBackoff(kind, victim.Pod)
	plan := abruptPlan(kind, victim, "", true)
	switch kind {
	case framework.AbruptCrash, framework.AbruptOOM:
		plan.limits = restarted
	case framework.AbruptPartition:
		plan.limits = framework.LimitsNoReplicaPartitionedPrimary
	default:
		plan.limits = limits
	}
	return plan
}

// injected is a fault in progress on a Redis pod.
type injected struct {
	pod       string
	abrupt    framework.AbruptKind
	uid       types.UID // UID of the pod before it was deleted or killed
	restarts  int32     // restarts of the Redis container before a crash or an OOM kill
	guarded   bool      // the pod does not start Redis again after a crash: it is recreated
	partition *framework.PartitionHandle
	skipped   bool // the victim was not a running pod when the fault came, so nothing was injected
}

// partitionDuration is how long a partition lasts: long enough for the rest of the cluster to fail
// the isolated node over and for the node to notice.
func (fx *replicatedFixture) partitionDuration() time.Duration {
	return max(4*fx.nodeTimeout, 20*time.Second)
}

// partitionPossible reports whether the pods of the cluster can be partitioned, which it finds out
// once with a short partition of a replica. It logs why when they cannot.
func (fx *replicatedFixture) partitionPossible() bool {
	if fx.partitionChecked {
		return fx.partitionOK
	}
	fx.partitionChecked = true
	t := fx.topology()
	owner := t.SlotOwners()[0]
	replica := linkedReplica(t, owner)
	if replica == "" {
		// A cluster without replicas: a short partition of a primary proves the same thing.
		replica = owner.Pod
	}
	peers, err := framework.RedisPeerIPs(ctx, k8sClientset, fx.ns(), clusterName, replica)
	Expect(err).NotTo(HaveOccurred())
	h, err := framework.PartitionPod(ctx, k8sClientset, fx.ns(), replica, framework.GetK6Image(), peers, 2*time.Second)
	if err != nil {
		GinkgoWriter.Printf("PARTITION not possible, the specs that need it are skipped: %v\n", err)
		Expect(errors.Is(err, framework.ErrPartitionUnsupported)).To(BeTrue(),
			"the partition failed for a reason other than not being supported: %v", err)
		return false
	}
	Expect(h.Wait(ctx, time.Minute)).To(Succeed())
	fx.partitionOK = true
	return true
}

// inject applies the plan: it deletes Robin and the operator when the plan says so, and hits each
// victim, with the grace period or abruptly. It returns what awaitFaults needs to wait for the
// faults to be over.
func (fx *replicatedFixture) inject(plan faultPlan) []injected {
	fx.markFault()
	if plan.robin {
		Expect(framework.DeleteRobinPods(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())
	}
	if plan.operator {
		Expect(framework.DeleteOperatorPods(ctx, k8sClientset, fx.ns())).To(Succeed())
	}
	faults := make([]injected, 0, len(plan.victims))
	for _, pod := range plan.victims {
		faults = append(faults, fx.injectOne(pod, plan.abrupt))
	}
	return faults
}

// victimVanished reports whether the victim of a fault is not a running pod, in a fixture that skips those.
func (fx *replicatedFixture) victimVanished(pod string) bool {
	if !fx.skipVanishedVictims {
		return false
	}
	serving, err := framework.PodServing(ctx, k8sClientset, fx.ns(), pod)
	return err == nil && !serving
}

// skipFault notes a fault that was not injected because its victim is being replaced, which is a fault already.
func (fx *replicatedFixture) skipFault(pod string, abrupt framework.AbruptKind) injected {
	fx.skippedFaults++
	GinkgoWriter.Printf("SOAK: %s is being replaced, %s is skipped\n", pod, abruptName(abrupt))
	return injected{pod: pod, abrupt: abrupt, skipped: true}
}

func (fx *replicatedFixture) injectOne(pod string, abrupt framework.AbruptKind) injected {
	GinkgoHelper()
	if fx.victimVanished(pod) {
		return fx.skipFault(pod, abrupt)
	}
	f := injected{pod: pod, abrupt: abrupt}
	var err error
	switch abrupt {
	case framework.AbruptKill:
		f.uid, err = framework.KillPod(ctx, k8sClientset, fx.ns(), pod)
	case framework.AbruptCrash, framework.AbruptOOM, framework.AbruptHang:
		f.restarts, err = framework.RedisRestarts(ctx, k8sClientset, fx.ns(), pod)
		if err == nil {
			f.uid, err = framework.PodUID(ctx, k8sClientset, fx.ns(), pod)
		}
		if err == nil {
			f.guarded, err = framework.RestartGuarded(ctx, k8sClientset, fx.ns(), pod)
		}
		switch {
		case err != nil:
		case abrupt == framework.AbruptCrash:
			err = framework.CrashRedis(ctx, fx.ns(), pod)
		case abrupt == framework.AbruptHang:
			err = framework.HangRedis(ctx, fx.ns(), pod)
		default:
			err = framework.OOMKillRedis(ctx, k8sClientset, fx.ns(), pod)
		}
	case framework.AbruptPartition:
		if f.partition = fx.partition(pod); f.partition == nil {
			return fx.skipFault(pod, abrupt)
		}
	default:
		f.uid, err = framework.DeletePodNamed(ctx, k8sClientset, fx.ns(), pod)
	}
	if err != nil && fx.victimVanished(pod) {
		return fx.skipFault(pod, abrupt)
	}
	Expect(err).NotTo(HaveOccurred(), "injecting %s on %s", abruptName(abrupt), pod)
	return f
}

func abruptName(kind framework.AbruptKind) string {
	if kind == "" {
		return "a deletion"
	}
	return string(kind)
}

// partition cuts a pod off from the other Redis pods and requires the rest of the cluster to notice:
// some other node must flag it as failing while the partition lasts, which proves the fault was
// really injected. It returns nil, with nothing injected, when the pod is not part of the topology and the
// fixture skips the victims that are being replaced (see skipVanishedVictims).
func (fx *replicatedFixture) partition(pod string) *framework.PartitionHandle {
	GinkgoHelper()
	Expect(fx.partitionPossible()).To(BeTrue(), "the partition is not possible: the spec must check it first")
	victim, ok := fx.topology().Pod(pod)
	if !ok && fx.skipVanishedVictims {
		return nil
	}
	Expect(ok).To(BeTrue(), "%s is not part of the topology", pod)
	peers, err := framework.RedisPeerIPs(ctx, k8sClientset, fx.ns(), clusterName, pod)
	Expect(err).NotTo(HaveOccurred())
	uid, err := framework.PodUID(ctx, k8sClientset, fx.ns(), pod)
	Expect(err).NotTo(HaveOccurred())
	since := time.Now()
	h, err := framework.PartitionPod(ctx, k8sClientset, fx.ns(), pod, framework.GetK6Image(), peers,
		fx.partitionDuration())
	if fx.skipVanishedVictims && (errors.Is(err, framework.ErrPodReplaced) || apierrors.IsNotFound(err)) {
		return nil
	}
	Expect(err).NotTo(HaveOccurred(), "partitioning %s", pod)

	fx.partitions++
	shownAt := time.Now()
	evidence := fx.partitionShown(pod, victim.Myself.ID, uid, since, shownAt.Add(fx.partitionDuration()+partitionGrace))
	if evidence == "" {
		fx.unprovenPartitions++
		msg := fmt.Sprintf("no node flagged %s as failing, nor did it flag any, during the partition: "+
			"it may have had no effect", pod)
		if !fx.softPartitionCheck {
			Fail(msg)
		}
		GinkgoWriter.Printf("NOTE: %s\n", msg)
	} else {
		GinkgoWriter.Printf("PARTITION %s: the effect showed %s after it was applied (%s)\n", pod,
			time.Since(shownAt).Round(time.Second), evidence)
	}
	return h
}

// partitionGrace is how long past the end of a partition partitionShown keeps looking: what the nodes logged
// stays in their log, and a detection that is slow because the runner is busy is not a partition without effect.
const partitionGrace = 10 * time.Second

// partitionShown waits until the partition of a pod shows, or until the deadline, and returns what showed it,
// or "" when nothing did. It shows when one of the other nodes lists the pod as failing, when the pod lists one
// of them as failing (see framework.PartitionShown), or when a node logged that the pod is failing. It also
// returns a reason when there is nothing to prove: when the pod is replaced, being deleted or reset meanwhile
// (an upgrade recycles and frees its pods) the partition goes with it, or the node has another identity than
// the one the others would flag.
//
// It reads the view of each node with a single exec instead of the whole topology, which takes seconds on a
// busy runner and left the check a handful of chances to see a flag that lives as long as the partition.
func (fx *replicatedFixture) partitionShown(
	pod, nodeID string, uid types.UID, since, deadline time.Time,
) string {
	view := func(name string) ([]e2e.ClusterNode, bool) {
		execCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		out, _, err := e2e.ExecInPodContext(execCtx, fx.ns(), name, "", e2e.RedisCliClusterNodes)
		if err != nil {
			return nil, false
		}
		return e2e.ParseClusterNodes(out), true
	}
	for {
		current, err := k8sClientset.CoreV1().Pods(fx.ns()).Get(ctx, pod, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || (err == nil && (current.UID != uid || current.DeletionTimestamp != nil)) {
			return "the pod was replaced: nothing to prove"
		}
		peers := fx.otherRedisPods(pod)
		if victimView, ok := view(pod); ok {
			for _, n := range victimView {
				if strings.Contains(n.Flags, "myself") && n.ID != nodeID {
					return "Robin reset the node: it has a new identity and nothing to prove"
				}
			}
			var others [][]e2e.ClusterNode
			for _, p := range peers {
				if v, ok := view(p); ok {
					others = append(others, v)
				}
			}
			if evidence := framework.PartitionShown(nodeID, others, victimView); evidence != "" {
				return evidence
			}
			if framework.NodeMarkedFailing(ctx, k8sClientset, fx.ns(), peers, since, nodeID) {
				return "a node logged the pod as failing"
			}
		}
		if !time.Now().Before(deadline) {
			return ""
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(time.Second):
		}
	}
}

// otherRedisPods returns the names of the Redis pods of the cluster except one.
func (fx *replicatedFixture) otherRedisPods(except string) []string {
	GinkgoHelper()
	pods, err := k8sClientset.CoreV1().Pods(fx.ns()).List(ctx, metav1.ListOptions{
		LabelSelector: framework.RedisPodsSelector(clusterName),
	})
	Expect(err).NotTo(HaveOccurred())
	var names []string
	for i := range pods.Items {
		if pods.Items[i].Name != except {
			names = append(names, pods.Items[i].Name)
		}
	}
	return names
}

// awaitFaults waits until the faults are over: a deleted or killed pod has a Ready replacement, a
// crashed or OOM killed container was restarted (and died the way the fault says it did), and a
// partition was lifted.
func (fx *replicatedFixture) awaitFaults(faults []injected) {
	GinkgoHelper()
	for _, f := range faults {
		if f.skipped {
			continue
		}
		switch f.abrupt {
		case framework.AbruptCrash, framework.AbruptOOM:
			if f.guarded {
				// The container is not started again: Robin recreates the pod.
				GinkgoWriter.Printf("NOTE: %s has the restart guard, it must be recreated\n", f.pod)
				Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), f.pod, f.uid, podReplaceBudget)).To(Succeed())
				continue
			}
			end, err := framework.WaitRedisRestarted(ctx, k8sClientset, fx.ns(), f.pod, f.restarts, podReplaceBudget)
			Expect(err).NotTo(HaveOccurred())
			switch {
			case !end.Known:
				GinkgoWriter.Printf("NOTE: the kubelet restarted the redis container of %s without reporting how it ended\n",
					f.pod)
			case f.abrupt == framework.AbruptOOM:
				Expect(end.Reason).To(Equal("OOMKilled"), "%s was not killed by the kernel for its memory", f.pod)
			default:
				Expect(end.ExitCode).NotTo(BeZero(), "%s ended cleanly: it did not crash", f.pod)
			}
		case framework.AbruptHang:
			// The liveness probe restarts the container; an ephemeral one stays down (the restart guard) and Robin
			// recreates the pod, or recycles it before that when it is the old primary of an upgrade step.
			if f.guarded {
				Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), f.pod, f.uid, podReplaceBudget)).To(Succeed())
				continue
			}
			_, err := framework.WaitRedisRestarted(ctx, k8sClientset, fx.ns(), f.pod, f.restarts, podReplaceBudget)
			Expect(err).NotTo(HaveOccurred())
		case framework.AbruptPartition:
			Expect(f.partition.Wait(ctx, fx.partitionDuration()+2*time.Minute)).To(Succeed())
		default:
			Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), f.pod, f.uid, podReplaceBudget)).To(Succeed())
		}
	}
}

// readyForFault reports whether a fault may be injected now without taking the last copy of a shard:
// every shard has a linked replica, or, in a cluster without replicas, every shard is served. It returns
// the topology that it checked, which the fault has to be planned from: the topology changes while an
// operation runs (a scale-up gives its new primary slots before it has a replica), and a plan drawn from
// a later read can name a replica that the shard does not have (redkey-operator#192).
func (fx *replicatedFixture) readyForFault() (*e2e.Topology, bool) {
	t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
	if err != nil {
		return nil, false
	}
	if fx.replicas == 0 {
		return t, framework.EveryShardServed(t)
	}
	return t, framework.EveryShardRedundant(t)
}

// expectAckedWrites stops the client probe and requires every write that it saw acknowledged to be
// in the cluster with its value. The cluster must persist every write before it replies for this to
// hold across crashes (see noReplicasPersistentRedisConfig), and have no replica that takes a shard over
// by itself, which the reserve pod of an upgrade is unless Robin keeps it from doing so (redkey-robin#130,
// redkey-operator#177): the primary that Redis replaces drops the writes that it acknowledged meanwhile.
func (fx *replicatedFixture) expectAckedWrites() {
	By("verifying that every write the client saw acknowledged is still in the cluster")
	res, err := fx.probe.Stop(ctx)
	Expect(err).NotTo(HaveOccurred())
	values, err := e2e.ReadClusterKeys(ctx, k8sClient, fx.ns(), clusterName, framework.ProbeKeyPrefix+":*")
	Expect(err).NotTo(HaveOccurred())
	lost := e2e.MissingIndexes(values, framework.ProbeKeyPrefix, res.Acked)
	GinkgoWriter.Printf("ACKED: %d writes acknowledged, %d missing\n", len(res.Acked), len(lost))
	Expect(lost).To(BeEmpty(), "%d of the %d acknowledged writes are not in the cluster:\n%s", len(lost), len(res.Acked),
		framework.DescribeLostWrites(framework.ProbeKeyPrefix, lost, res.AckTimes()))
}

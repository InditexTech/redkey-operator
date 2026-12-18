// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
	"github.com/inditextech/redkey-operator/test/chaos/framework"
	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// An upgrade to an image that cannot be pulled never completes: the extra pods of the Rolling N+1 never become Ready,
// and Robin does not abandon an operation because it takes long, so the Redkey stays in Upgrading and holds back the
// configurations behind it (redkey-robin#42). The owner recovers it by forcing the next change: the annotation
// redkey.inditex.dev/config-force-apply on the Redkey, in the same update as the correction (redkey-operator#186).
// The operator marks the RedkeyConfig it creates and removes the annotation, and Robin replaces the configuration in
// progress when abandoning it is safe (a Rolling N+1 that has not met its extra pods into the cluster), undoing what it
// left, or waits when it is not. These specs run each case with the cluster serving under load: the old pods are never
// touched, so what a client sees is what an operation without faults shows, and no control key or acknowledged write
// may be lost.

// unpullableImage is a Redis image that the registry does not have.
func unpullableImage() string {
	return framework.GetRedisImage() + "-doesnotexist"
}

// servingPods are the pods of the cluster that serve: the ones that exist before an upgrade adds its extra pods.
func (fx *replicatedFixture) servingPods() []string {
	pods := make([]string, 0, fx.primaries*(1+fx.replicas))
	for i := range fx.primaries * (1 + fx.replicas) {
		pods = append(pods, fmt.Sprintf("%s-%d", clusterName, i))
	}
	return pods
}

// extraPods are the pods that a Rolling N+1 upgrade adds: a shard more.
func (fx *replicatedFixture) extraPods() []string {
	first := fx.primaries * (1 + fx.replicas)
	pods := make([]string, 0, 1+fx.replicas)
	for i := range 1 + fx.replicas {
		pods = append(pods, fmt.Sprintf("%s-%d", clusterName, first+i))
	}
	return pods
}

// activeConfig is the RedkeyConfig with the highest sequence, or nil.
func (fx *replicatedFixture) activeConfig() *redkeyv1beta1.RedkeyConfig {
	configs, err := e2e.ListConfigs(ctx, k8sClient, clusterName, fx.ns())
	if err != nil || len(configs) == 0 {
		return nil
	}
	return &configs[len(configs)-1]
}

// imagePullFails reports whether a container of the pod waits because it cannot pull its image.
func imagePullFails(pod *corev1.Pod) bool {
	for _, st := range pod.Status.ContainerStatuses {
		if w := st.State.Waiting; w != nil && (w.Reason == "ErrImagePull" || w.Reason == "ImagePullBackOff") {
			return true
		}
	}
	return false
}

// noProgressThreshold is the threshold that the specs that wait for the report give to the Redkey, in the same update
// as the upgrade (spec.robin.config.reconciler.noProgressThresholdSeconds, redkey-operator#196): the default is one
// hour, which no spec can wait for.
const noProgressThreshold = 60 * time.Second

// stuckUpgrade is an upgrade to an image that cannot be pulled, at the point where it cannot go on.
type stuckUpgrade struct {
	// sequence is the config of the upgrade.
	sequence int
	recorder *e2e.UpgradeRecorder
	// updatedAt is when the update that started the upgrade was made, and threshold the no-progress threshold that
	// it carried, or zero when it carried none.
	updatedAt time.Time
	threshold time.Duration
	// servingUIDs are the UIDs of the pods that serve, which a recovery must not restart.
	servingUIDs map[string]string
	// extraPVCs are the PVCs of the extra pods of a persistent cluster, which never started.
	extraPVCs map[string]types.UID
}

// startStuckUpgrade changes the Redis image to one that cannot be pulled, together with the no-progress threshold of
// the Redkey when it is not zero, and waits until the upgrade is in AddingExtraNode with its extra pods in
// ImagePullBackOff.
func (fx *replicatedFixture) startStuckUpgrade(threshold time.Duration) *stuckUpgrade {
	su := &stuckUpgrade{servingUIDs: map[string]string{}, extraPVCs: map[string]types.UID{}, threshold: threshold}
	for _, pod := range fx.servingPods() {
		su.servingUIDs[pod] = fx.podUID(pod)
	}
	su.updatedAt = time.Now()
	su.sequence, su.recorder = fx.startUpgradeWith(unpullableImage(), func(c *redkeyv1beta1.Redkey) {
		if threshold > 0 {
			seconds := int(threshold.Seconds())
			c.Spec.Robin.Config.Reconciler.NoProgressThresholdSeconds = &seconds
		}
	})

	By("waiting for the upgrade to be stuck: its extra pods cannot pull the image")
	Eventually(func(g Gomega) {
		active := fx.activeConfig()
		g.Expect(active).NotTo(BeNil())
		g.Expect(active.Spec.Sequence).To(Equal(su.sequence))
		g.Expect(active.Status.ConfigPhase).To(Equal(redkeyv1beta1.ConfigPhaseInProgress))
		g.Expect(active.Status.Status).To(Equal(redkeyv1beta1.ClusterStatusUpgrading))
		g.Expect(active.Status.Substatus.Status).To(Equal(redkeyv1beta1.SubstatusUpgradeScalingUp))
		for _, name := range fx.extraPods() {
			pod, err := k8sClientset.CoreV1().Pods(fx.ns()).Get(ctx, name, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(imagePullFails(pod)).To(BeTrue(), "%s does not fail to pull its image yet", name)
		}
	}, 5*time.Minute, 2*time.Second).Should(Succeed())
	if fx.persistent {
		for _, name := range fx.extraPods() {
			uid, err := framework.PVCUID(ctx, k8sClientset, fx.ns(), name)
			Expect(err).NotTo(HaveOccurred(), "the extra pod %s has no PVC", name)
			su.extraPVCs[name] = uid
		}
	}
	GinkgoWriter.Printf("FORCED: config %d is stuck in Upgrading/%s, with %v in ImagePullBackOff\n", su.sequence,
		redkeyv1beta1.SubstatusUpgradeScalingUp, fx.extraPods())
	return su
}

// progressing returns the Progressing condition of the Redkey, or nil.
func (fx *replicatedFixture) progressing() *metav1.Condition {
	redkey, err := framework.GetRedkey(ctx, k8sClient, fx.ns(), clusterName)
	Expect(err).NotTo(HaveOccurred())
	return meta.FindStatusCondition(redkey.Status.Conditions, redkeyv1beta1.ConditionProgressing)
}

// expectNoProgress requires that the Redkey reports that its upgrade makes no progress, with the threshold that the
// update gave it: not before the threshold has passed since the update (Robin counts from the last change of the
// upgrade, which is after it), and soon after it. The message says what the upgrade was doing and which pods are not
// Ready and why.
func (fx *replicatedFixture) expectNoProgress(su *stuckUpgrade) {
	By(fmt.Sprintf("waiting for Progressing=False/%s: the threshold of the Redkey is %s", redkeyv1beta1.ReasonNoProgress,
		su.threshold))
	var reported *metav1.Condition
	var after time.Duration
	Eventually(func(g Gomega) {
		condition := fx.progressing()
		g.Expect(condition).NotTo(BeNil(), "the Redkey has no Progressing condition")
		if condition.Status == metav1.ConditionFalse {
			reported, after = condition, time.Since(su.updatedAt)
			return
		}
		g.Expect(condition.Status).To(Equal(metav1.ConditionFalse), "Progressing is %s/%s", condition.Status,
			condition.Reason)
	}, su.threshold+2*time.Minute, time.Second).Should(Succeed())

	GinkgoWriter.Printf("FORCED: Progressing=False/%s %s after the update: %s\n", reported.Reason,
		after.Round(time.Second), reported.Message)
	Expect(reported.Reason).To(Equal(redkeyv1beta1.ReasonNoProgress))
	Expect(after).To(BeNumerically(">=", su.threshold), "it was reported before the threshold of the Redkey")
	Expect(reported.Message).To(ContainSubstring("Upgrading/" + redkeyv1beta1.SubstatusUpgradeScalingUp))
	for _, pod := range fx.extraPods() {
		Expect(reported.Message).To(ContainSubstring(pod+" (ImagePullBackOff)"), "the message does not name the pod")
	}
}

// expectProgressingIdle requires that the Redkey says that nothing is being applied: Progressing is True with the
// reason Idle once the cluster has recovered, including after a report of no progress.
func (fx *replicatedFixture) expectProgressingIdle() {
	By("verifying that Progressing is True/Idle")
	Eventually(func(g Gomega) {
		condition := fx.progressing()
		g.Expect(condition).NotTo(BeNil(), "the Redkey has no Progressing condition")
		g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(condition.Reason).To(Equal("Idle"))
	}, 2*time.Minute, 2*time.Second).Should(Succeed())
}

// forceChange applies a change to the Redkey in the same update as the force annotation, and returns the config that
// the operator creates for it, which has to carry the mark.
func (fx *replicatedFixture) forceChange(
	what string, after int, mutate func(*redkeyv1beta1.Redkey),
) redkeyv1beta1.RedkeyConfig {
	By(fmt.Sprintf("forcing %s in a single update", what))
	Expect(framework.UpdateRedkey(ctx, k8sClient, fx.ns(), clusterName, func(c *redkeyv1beta1.Redkey) {
		if c.Annotations == nil {
			c.Annotations = map[string]string{}
		}
		c.Annotations[redkeyv1beta1.ConfigForceApplyAnnotation] = redkeyv1beta1.ConfigMarkValue
		mutate(c)
	})).To(Succeed())

	var forced redkeyv1beta1.RedkeyConfig
	Eventually(func(g Gomega) {
		active := fx.activeConfig()
		g.Expect(active).NotTo(BeNil())
		g.Expect(active.Spec.Sequence).To(BeNumerically(">", after), "the operator did not create the config of the change")
		forced = *active
	}, time.Minute, time.Second).Should(Succeed())
	Expect(forced.Annotations).To(HaveKeyWithValue(redkeyv1beta1.ConfigForcedAnnotation, redkeyv1beta1.ConfigMarkValue),
		"config %d was created for a forced change and is not marked", forced.Spec.Sequence)
	return forced
}

// expectForceConsumed requires that the operator removed the force annotation from the Redkey: it forces one change.
func (fx *replicatedFixture) expectForceConsumed() {
	By("verifying that the operator removed the force annotation from the Redkey")
	Eventually(func() bool {
		redkey, err := framework.GetRedkey(ctx, k8sClient, fx.ns(), clusterName)
		return err == nil && redkey.Annotations[redkeyv1beta1.ConfigForceApplyAnnotation] == ""
	}, time.Minute, time.Second).Should(BeTrue(), "the force annotation is still on the Redkey")
}

// expectReplaced requires that the config was replaced by the forced one: it is Superseded or already deleted.
func (fx *replicatedFixture) expectReplaced(sequence int) {
	By(fmt.Sprintf("verifying that config %d was replaced", sequence))
	Eventually(func(g Gomega) {
		configs, err := e2e.ListConfigs(ctx, k8sClient, clusterName, fx.ns())
		g.Expect(err).NotTo(HaveOccurred())
		for i := range configs {
			if configs[i].Spec.Sequence == sequence {
				g.Expect(configs[i].Status.ConfigPhase).To(Equal(redkeyv1beta1.ConfigPhaseSuperseded),
					"config %d was not replaced", sequence)
			}
		}
	}, 2*time.Minute, time.Second).Should(Succeed())
}

// expectForcedApplied requires that the forced config is the one that was applied, and that it keeps its mark.
func (fx *replicatedFixture) expectForcedApplied(sequence int) {
	By(fmt.Sprintf("verifying that the forced config %d was applied", sequence))
	configs, err := e2e.ListConfigs(ctx, k8sClient, clusterName, fx.ns())
	Expect(err).NotTo(HaveOccurred())
	for i := range configs {
		if configs[i].Spec.Sequence != sequence {
			continue
		}
		Expect(configs[i].Status.ConfigPhase).To(Equal(redkeyv1beta1.ConfigPhaseApplied))
		Expect(configs[i].Annotations).To(
			HaveKeyWithValue(redkeyv1beta1.ConfigForcedAnnotation, redkeyv1beta1.ConfigMarkValue))
		return
	}
	Fail(fmt.Sprintf("the forced config %d does not exist", sequence))
}

// expectRedisPods requires that exactly the pods that serve exist, all running the image, and the StatefulSet back to
// their number.
func (fx *replicatedFixture) expectRedisPods(image string) {
	total := fx.primaries * (1 + fx.replicas)
	By(fmt.Sprintf("verifying that the %d Redis pods run %s and no extra pod is left", total, image))
	Eventually(func(g Gomega) {
		pods, err := k8sClientset.CoreV1().Pods(fx.ns()).List(ctx,
			metav1.ListOptions{LabelSelector: framework.RedisPodsSelector(clusterName)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(pods.Items).To(HaveLen(total))
		for i := range pods.Items {
			g.Expect(pods.Items[i].Spec.Containers).NotTo(BeEmpty())
			g.Expect(pods.Items[i].Spec.Containers[0].Image).To(Equal(image), "pod %s", pods.Items[i].Name)
		}
		replicas, err := framework.GetStatefulSetReplicas(ctx, k8sClient, fx.ns(), clusterName)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(int(replicas)).To(Equal(total))
	}, 2*time.Minute, 2*time.Second).Should(Succeed())
}

// expectServingPodsUntouched requires that no pod that served was restarted.
func (su *stuckUpgrade) expectServingPodsUntouched(fx *replicatedFixture) {
	By("verifying that no pod that served was restarted")
	for pod, uid := range su.servingUIDs {
		Expect(fx.podUID(pod)).To(Equal(uid), "%s was replaced by the recovery", pod)
	}
}

// expectExtraPVCs requires that the PVCs of the extra pods, which never started, are the ones that were there when
// the upgrade got stuck: the undo retains them (the default of the product) and a later upgrade reuses them.
func (su *stuckUpgrade) expectExtraPVCs(fx *replicatedFixture, when string) {
	By("verifying the PVCs of the extra pods " + when)
	for pod, uid := range su.extraPVCs {
		got, err := framework.PVCUID(ctx, k8sClientset, fx.ns(), pod)
		Expect(err).NotTo(HaveOccurred(), "the PVC of %s is gone", pod)
		Expect(got).To(Equal(uid), "the PVC of %s was replaced", pod)
	}
}

// expectForcedWaits watches the configurations while an upgrade that has moved shards is in progress and a forced
// change is behind it. The upgrade must never be replaced: it stays InProgress and the forced configuration stays
// Pending, until the upgrade ends and the forced one starts in its turn.
func (fx *replicatedFixture) expectForcedWaits(upgrade, forced int) {
	By(fmt.Sprintf("verifying that the forced config %d waits for the upgrade in progress, config %d", forced, upgrade))
	waited := 0
	Eventually(func(g Gomega) {
		configs, err := e2e.ListConfigs(ctx, k8sClient, clusterName, fx.ns())
		g.Expect(err).NotTo(HaveOccurred())
		var up, fc *redkeyv1beta1.RedkeyConfig
		for i := range configs {
			switch configs[i].Spec.Sequence {
			case upgrade:
				up = &configs[i]
			case forced:
				fc = &configs[i]
			}
		}
		if up != nil {
			Expect(up.Status.ConfigPhase).NotTo(Equal(redkeyv1beta1.ConfigPhaseSuperseded),
				"the forced config replaced an upgrade that had moved shards")
			if up.Status.ConfigPhase == redkeyv1beta1.ConfigPhaseInProgress && fc != nil {
				// Robin sets Pending when it first reads a config, which it does between the steps of the upgrade: until
				// then the phase of the new one is empty.
				Expect(fc.Status.ConfigPhase).To(BeElementOf("", redkeyv1beta1.ConfigPhasePending),
					"the forced config started while the upgrade was in progress")
				waited++
			}
		}
		g.Expect(fc).NotTo(BeNil())
		g.Expect(fc.Status.ConfigPhase).To(BeElementOf(redkeyv1beta1.ConfigPhaseInProgress, redkeyv1beta1.ConfigPhaseApplied),
			"the forced config has not started yet")
		// It starts when the upgrade is over, and not before.
		if up != nil {
			Expect(up.Status.ConfigPhase).To(Equal(redkeyv1beta1.ConfigPhaseApplied),
				"the forced config started while the upgrade was not applied")
		}
	}, 10*time.Minute, 500*time.Millisecond).Should(Succeed())
	GinkgoWriter.Printf("FORCED: the config waited behind the upgrade in %d of the samples\n", waited)
	Expect(waited).To(BeNumerically(">", 0), "the forced config was never seen waiting for the upgrade in progress")
}

var _ = Describe("Chaos with replicas: a forced configuration recovers an upgrade that cannot start (3x1)",
	Label("chaos", "replicated", "upgrade", "forced"), func() {
		var fx *replicatedFixture

		AfterEach(func() { fx.teardown() })

		// newCluster creates the cluster and starts the load. A persistent one keeps the PVCs of the nodes that are
		// removed, which is what the product does by default and what the undo of the upgrade leaves behind.
		newCluster := func(prefix string, persistent bool) {
			opts := framework.ReplicatedClusterOptions(clusterName, "", 3, 1, persistent)
			opts.RetainPVCs = persistent
			fx = newReplicatedFixture(fmt.Sprintf("%s-%d", prefix, GinkgoParallelProcess()), opts)
			fx.startLoad()
		}

		// forceOriginalImage corrects the image back to the one the cluster runs. Robin undoes the upgrade: the
		// extra pods go, the pods that serve are not touched. With a threshold the Redkey carries its own from the update
		// that starts the upgrade, the correction waits for the report of no progress, as the owner of the cluster would
		// see it; without one it is forced at once.
		forceOriginalImage := func(prefix string, persistent bool, threshold time.Duration) {
			newCluster(prefix, persistent)
			start := time.Now()
			stuck := fx.startStuckUpgrade(threshold)
			if threshold > 0 {
				fx.expectNoProgress(stuck)
			}

			fx.markFault()
			fx.podsKeepRevision = true
			forced := fx.forceChange("the original image", stuck.sequence, func(c *redkeyv1beta1.Redkey) {
				c.Spec.Image = framework.GetRedisImage()
			})
			fx.waitRecovered("an upgrade that cannot start, replaced by a forced configuration")
			for _, step := range stuck.recorder.Stop() {
				GinkgoWriter.Printf("Upgrade step: %s\n", step)
			}

			fx.expectReplaced(stuck.sequence)
			fx.expectForcedApplied(forced.Spec.Sequence)
			fx.expectForceConsumed()
			fx.expectProgressingIdle()
			fx.expectRedisPods(framework.GetRedisImage())
			stuck.expectServingPodsUntouched(fx)
			fx.expectUpgradeDone()
			if persistent {
				stuck.expectExtraPVCs(fx, "after the undo (retained)")
			}
			fx.checkProbe("the recovery of an upgrade that cannot start", start, time.Now(), framework.LimitsReplicaFault, 1)
			fx.expectAckedWrites()
			fx.finish()
		}

		// forceOtherImage corrects it to another image that can be pulled: the undo is followed by an upgrade of
		// the forced configuration, which runs to the end as any other. A threshold is as in forceOriginalImage.
		forceOtherImage := func(prefix string, persistent bool, threshold time.Duration) {
			newCluster(prefix, persistent)
			start := time.Now()
			stuck := fx.startStuckUpgrade(threshold)
			if threshold > 0 {
				fx.expectNoProgress(stuck)
			}

			forced := fx.forceChange("another image that can be pulled", stuck.sequence, func(c *redkeyv1beta1.Redkey) {
				c.Spec.Image = upgradeImage()
			})
			fx.waitRecovered("an upgrade that cannot start, replaced by a forced upgrade")
			steps := stuck.recorder.Stop()

			expectUpgradeNeverWentBack(steps, forced.Spec.Sequence)
			fx.expectUpgradeDone()
			fx.expectReplaced(stuck.sequence)
			fx.expectForcedApplied(forced.Spec.Sequence)
			fx.expectForceConsumed()
			fx.expectProgressingIdle()
			fx.expectRedisPods(upgradeImage())
			if persistent {
				stuck.expectExtraPVCs(fx, "after the forced upgrade (reused)")
			}
			// The undo of the upgrade that could not start and the upgrade that follows it are two operations: the
			// window has the allowance of one operation more.
			fx.checkProbe("the forced upgrade after an upgrade that cannot start", start, time.Now(),
				framework.LimitsOperation, 1)
			fx.finish()
		}

		It("replaces an upgrade that cannot start with the original image (ephemeral)", func() {
			forceOriginalImage("chaos-rep-fo", false, 0)
		})

		It("replaces an upgrade that cannot start with the original image, once it reports no progress (persistent)",
			func() { forceOriginalImage("chaos-rep-fop", true, noProgressThreshold) })

		It("replaces an upgrade that cannot start with an upgrade to another image, once it reports no progress (ephemeral)",
			func() { forceOtherImage("chaos-rep-fu", false, noProgressThreshold) })

		It("replaces an upgrade that cannot start with an upgrade to another image (persistent)", func() {
			forceOtherImage("chaos-rep-fup", true, 0)
		})

		// Abandoning an upgrade that has moved shards would leave a cluster with some of them on the new image and
		// the rest on the old one, so Robin waits for it and applies the forced configuration in its turn.
		It("does not abandon an upgrade that has moved shards (ephemeral)", func() {
			newCluster("chaos-rep-fw", false)
			start := time.Now()
			sequence, recorder := fx.startUpgrade()
			fx.waitForSubstatus("a shard to synchronize", 300*time.Millisecond, func(s string) bool {
				return s == redkeyv1beta1.SubstatusUpgradeSyncingReplicas
			})

			forced := fx.forceChange("the original image", sequence, func(c *redkeyv1beta1.Redkey) {
				c.Spec.Image = framework.GetRedisImage()
			})
			fx.expectForcedWaits(sequence, forced.Spec.Sequence)
			fx.waitRecovered("a forced configuration that waited for the upgrade in progress")
			steps := recorder.Stop()

			// The recorder follows the config with the highest sequence, which is the forced one once it exists:
			// what it records of the first upgrade ends where the forced config begins, and the shard steps are
			// those of the forced one, which runs after it.
			expectUpgradeNeverWentBack(steps, forced.Spec.Sequence)
			fx.expectUpgradeDone()
			fx.expectForcedApplied(forced.Spec.Sequence)
			fx.expectForceConsumed()
			fx.expectProgressingIdle()
			fx.expectRedisPods(framework.GetRedisImage())
			// Two upgrades in a row: the window has the allowance of one operation more.
			fx.checkProbe("an upgrade and the forced change that waited for it", start, time.Now(), framework.LimitsOperation, 1)
			fx.finish()
		})
	})

// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	redisv1 "github.com/inditextech/redkey-operator/api/v1beta1"
	"github.com/inditextech/redkey-operator/internal/controller"
	"github.com/inditextech/redkey-operator/test/e2e/framework"
)

func policyUpdate(ctx context.Context, key client.ObjectKey, change func(*redisv1.Redkey)) int64 {
	var generation int64
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cluster redisv1.Redkey
		if err := k8sClient.Get(ctx, key, &cluster); err != nil {
			return err
		}
		change(&cluster)
		if err := k8sClient.Update(ctx, &cluster); err != nil {
			return err
		}
		generation = cluster.Generation
		return nil
	})).To(Succeed())
	return generation
}

func policyWaitReady(ctx context.Context, key client.ObjectKey, generation int64) {
	Eventually(func(g Gomega) {
		var cluster redisv1.Redkey
		g.Expect(k8sClient.Get(ctx, key, &cluster)).To(Succeed())
		g.Expect(cluster.Status.ObservedGeneration).To(BeNumerically(">=", generation))
		g.Expect(cluster.Status.Phase).To(Equal(redisv1.PhaseReady))
		if cluster.Spec.Primaries == 0 {
			g.Expect(cluster.Status.Replicas).To(BeZero())
			return
		}
		var configs redisv1.RedkeyConfigList
		g.Expect(k8sClient.List(ctx, &configs, client.InNamespace(key.Namespace),
			client.MatchingLabels{controller.ClusterLabel: key.Name})).To(Succeed())
		applied := false
		for _, config := range configs.Items {
			if config.Annotations["redkey.inditex.dev/cluster-generation"] == strconv.FormatInt(generation, 10) &&
				config.Status.ConfigPhase == redisv1.ConfigPhaseApplied {
				applied = true
			}
		}
		g.Expect(applied).To(BeTrue(), "the expected policy revision must be applied, not an earlier Ready revision")
	}, framework.CreationTimeout, framework.DefaultPollInterval).Should(Succeed())
}

func policyExpectPVCCount(ctx context.Context, key client.ObjectKey, count int) {
	Eventually(func(g Gomega) {
		var claims corev1.PersistentVolumeClaimList
		g.Expect(k8sClient.List(ctx, &claims, client.InNamespace(key.Namespace),
			client.MatchingLabels(framework.RedisPodLabels(key.Name)))).To(Succeed())
		g.Expect(claims.Items).To(HaveLen(count))
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
}

func policyClaimUIDs(ctx context.Context, key client.ObjectKey) map[string]types.UID {
	var claims corev1.PersistentVolumeClaimList
	Expect(k8sClient.List(ctx, &claims, client.InNamespace(key.Namespace),
		client.MatchingLabels(framework.RedisPodLabels(key.Name)))).To(Succeed())
	result := make(map[string]types.UID, len(claims.Items))
	for _, claim := range claims.Items {
		result[claim.Name] = claim.UID
	}
	return result
}

func policyPodStates(ctx context.Context, key client.ObjectKey) map[string]string {
	var pods corev1.PodList
	Expect(k8sClient.List(ctx, &pods, client.InNamespace(key.Namespace),
		client.MatchingLabels(framework.RedisPodLabels(key.Name)))).To(Succeed())
	result := make(map[string]string, len(pods.Items))
	for _, pod := range pods.Items {
		var restarts int32
		for _, container := range pod.Status.ContainerStatuses {
			restarts += container.RestartCount
		}
		result[pod.Name] = fmt.Sprintf("%s/restarts:%d", pod.UID, restarts)
	}
	return result
}

func policyWaitDeleted(ctx context.Context, key client.ObjectKey) {
	Eventually(func(g Gomega) {
		err := k8sClient.Get(ctx, key, &redisv1.Redkey{})
		g.Expect(client.IgnoreNotFound(err)).To(Succeed())
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
}

func policyHolder(ctx context.Context, namespace, claim string) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-holder", Namespace: namespace},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "holder", Image: framework.GetRedisImage(), Command: []string{"sh", "-c", "sleep 3600"},
				VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}},
			}},
			Volumes: []corev1.Volume{{
				Name: "data", VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
				},
			}},
		},
	}
	Expect(k8sClient.Create(ctx, pod)).To(Succeed())
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
		g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning))
	}, framework.CreationTimeout, framework.DefaultPollInterval).Should(Succeed())
	return pod
}

func policyExpectBlocked(ctx context.Context, key client.ObjectKey, claim string) {
	Eventually(func(g Gomega) {
		var cluster redisv1.Redkey
		g.Expect(k8sClient.Get(ctx, key, &cluster)).To(Succeed())
		g.Expect(cluster.DeletionTimestamp.IsZero()).To(BeFalse())
		g.Expect(cluster.Finalizers).To(ContainElement(controller.PVCFinalizer))
		var pvc corev1.PersistentVolumeClaim
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: claim, Namespace: key.Namespace}, &pvc)).To(Succeed())
		g.Expect(pvc.DeletionTimestamp.IsZero()).To(BeFalse())
		g.Expect(pvc.Finalizers).To(ContainElement("kubernetes.io/pvc-protection"))
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
}

var _ = Describe("PVC cleanup policies", Ordered, Label("pvc-policy"), func() {
	var (
		suiteCtx context.Context
		ctx      context.Context
		ns       *corev1.Namespace
		holder   *corev1.Pod
	)
	framework.SetupSpecContexts(&suiteCtx, &ctx, 20*time.Minute)
	BeforeEach(func() {
		var err error
		ns, err = framework.CreateNamespace(ctx, k8sClient, "e2e-pvc-policy")
		Expect(err).NotTo(HaveOccurred())
		holder = nil
	})
	AfterEach(func() {
		framework.CollectDebugInfoOnFailure(k8sClient, ns.Name)
		if holder != nil {
			Expect(client.IgnoreNotFound(k8sClient.Delete(suiteCtx, holder))).To(Succeed())
		}
		Expect(framework.DeleteNamespace(suiteCtx, k8sClient, ns)).To(Succeed())
	})

	DescribeTable("independent scale-down and CR deletion",
		func(scale, deletion bool, propagation metav1.DeletionPropagation) {
			const name = "policy-matrix"
			key := client.ObjectKey{Name: name, Namespace: ns.Name}
			opts := framework.DefaultClusterOptions(name, ns.Name).WithPVC("100Mi").WithDeletePVC(false).WithPersistence()
			opts.DeletePVCOnScaleDown = new(scale)
			opts.DeletePVCOnDeletion = new(deletion)
			cluster, err := framework.CreateRedkey(ctx, k8sClient, opts)
			Expect(err).NotTo(HaveOccurred())
			policyWaitReady(ctx, key, cluster.Generation)
			policyExpectPVCCount(ctx, key, 3)
			claims := policyClaimUIDs(ctx, key)
			pods := policyPodStates(ctx, key)
			Expect(pods).To(HaveLen(3))

			By("reconciling deletion-only changes both ways without restarting Redis")
			for _, value := range []bool{!deletion, deletion} {
				generation := policyUpdate(ctx, key, func(c *redisv1.Redkey) { c.Spec.DeletePVCOnDeletion = new(value) })
				policyWaitReady(ctx, key, generation)
				Expect(policyPodStates(ctx, key)).To(Equal(pods))
			}
			if !scale {
				Expect(framework.InsertKeys(ns.Name, name+"-0", 10)).To(Succeed())
			}
			policyUpdate(ctx, key, func(c *redisv1.Redkey) { c.Spec.Primaries = 0 })
			waitForScaledToZero(ctx, name, ns.Name)
			if scale {
				policyExpectPVCCount(ctx, key, 0)
			} else {
				Expect(policyClaimUIDs(ctx, key)).To(Equal(claims))
				By("restoring 3 -> 0 -> 3 using the same PVCs and persisted data")
				generation := policyUpdate(ctx, key, func(c *redisv1.Redkey) { c.Spec.Primaries = 3 })
				policyWaitReady(ctx, key, generation)
				size, err := framework.GetDBSize(ns.Name, []string{name + "-0", name + "-1", name + "-2"})
				Expect(err).NotTo(HaveOccurred())
				Expect(size).To(BeNumerically(">=", 10))
				Expect(policyClaimUIDs(ctx, key)).To(Equal(claims))
				policyUpdate(ctx, key, func(c *redisv1.Redkey) { c.Spec.Primaries = 0 })
				waitForScaledToZero(ctx, name, ns.Name)
			}
			By("persisting policy changes at zero, without Robin, StatefulSet or configs")
			for _, value := range []bool{!deletion, deletion} {
				generation := policyUpdate(ctx, key, func(c *redisv1.Redkey) { c.Spec.DeletePVCOnDeletion = new(value) })
				policyWaitReady(ctx, key, generation)
			}
			Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
			Expect(k8sClient.Delete(ctx, cluster, client.PropagationPolicy(propagation))).To(Succeed())
			policyWaitDeleted(ctx, key)
			if scale || deletion {
				policyExpectPVCCount(ctx, key, 0)
			} else {
				Expect(policyClaimUIDs(ctx, key)).To(Equal(claims))
			}
		},
		Entry("retains on scale-down, deletes with the CR", false, true, metav1.DeletePropagationForeground),
		Entry("retains on both operations", false, false, metav1.DeletePropagationBackground),
		Entry("deletes on scale-down, retains on CR deletion", true, false, metav1.DeletePropagationForeground),
		Entry("deletes on both operations", true, true, metav1.DeletePropagationBackground),
	)

	It("reconciles scale-down policy changes and retains active storage on CR deletion", func() {
		const name = "active-retention"
		key := client.ObjectKey{Name: name, Namespace: ns.Name}
		opts := framework.DefaultClusterOptions(name, ns.Name).WithMode(redisv1.ModeStandalone).
			WithPVC("100Mi").WithDeletePVC(false)
		opts.Primaries = 1
		opts.DeletePVCOnDeletion = new(false)
		cluster, err := framework.CreateRedkey(ctx, k8sClient, opts)
		Expect(err).NotTo(HaveOccurred())
		policyWaitReady(ctx, key, cluster.Generation)
		claims := policyClaimUIDs(ctx, key)
		Expect(claims).To(HaveLen(1))
		for _, value := range []bool{true, false, true} {
			generation := policyUpdate(ctx, key, func(c *redisv1.Redkey) { c.Spec.DeletePVCOnScaleDown = new(value) })
			policyWaitReady(ctx, key, generation)
			var sts appsv1.StatefulSet
			Expect(k8sClient.Get(ctx, key, &sts)).To(Succeed())
			want := appsv1.RetainPersistentVolumeClaimRetentionPolicyType
			if value {
				want = appsv1.DeletePersistentVolumeClaimRetentionPolicyType
			}
			Expect(sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled).To(Equal(want))
		}
		var unrelated corev1.PersistentVolumeClaim
		claimKey := client.ObjectKey{Name: "data-" + name + "-0", Namespace: ns.Name}
		Expect(k8sClient.Get(ctx, claimKey, &unrelated)).To(Succeed())
		unrelated.ObjectMeta = metav1.ObjectMeta{
			Name: "unrelated", Namespace: ns.Name,
			Labels: map[string]string{controller.ClusterLabel: "another-redkey", controller.ComponentLabel: "redis"},
		}
		unrelated.Spec.VolumeName = ""
		unrelated.Status = corev1.PersistentVolumeClaimStatus{}
		Expect(k8sClient.Create(ctx, &unrelated)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		Expect(k8sClient.Delete(ctx, cluster, client.PropagationPolicy(metav1.DeletePropagationForeground))).To(Succeed())
		policyWaitDeleted(ctx, key)
		Expect(policyClaimUIDs(ctx, key)).To(Equal(claims))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&unrelated), &unrelated)).To(Succeed())
	})

	It("waits for real PVC protection, but not a Retain PV, for standalone storage", func() {
		const name = "protected-standalone"
		key := client.ObjectKey{Name: name, Namespace: ns.Name}
		opts := framework.DefaultClusterOptions(name, ns.Name).WithMode(redisv1.ModeStandalone).
			WithPVC("100Mi").WithDeletePVC(false)
		opts.Primaries = 1
		cluster, err := framework.CreateRedkey(ctx, k8sClient, opts)
		Expect(err).NotTo(HaveOccurred())
		policyWaitReady(ctx, key, cluster.Generation)
		claimName := "data-" + name + "-0"
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: claimName, Namespace: ns.Name}, pvc)).To(Succeed())
		pv := &corev1.PersistentVolume{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: pvc.Spec.VolumeName}, pv)).To(Succeed())
		pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
		Expect(k8sClient.Update(ctx, pv)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(suiteCtx, pv))).To(Succeed())
		})
		holder = policyHolder(ctx, ns.Name, claimName)
		Expect(k8sClient.Delete(ctx, cluster)).To(Succeed())
		policyExpectBlocked(ctx, key, claimName)
		Consistently(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, &redisv1.Redkey{})).To(Succeed())
		}, 5*time.Second, time.Second).Should(Succeed())
		Expect(k8sClient.Delete(ctx, holder)).To(Succeed())
		holder = nil
		policyWaitDeleted(ctx, key)
		policyExpectPVCCount(ctx, key, 0)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pv), pv)).To(Succeed())
		Expect(pv.Spec.PersistentVolumeReclaimPolicy).To(Equal(corev1.PersistentVolumeReclaimRetain))
	})

	It("retains claims on manual StatefulSet deletion and finalizes with a broken Robin", func() {
		const name = "manual-statefulset"
		key := client.ObjectKey{Name: name, Namespace: ns.Name}
		opts := framework.DefaultClusterOptions(name, ns.Name).WithMode(redisv1.ModeStandalone).WithPVC("100Mi")
		opts.Primaries = 1 // Legacy true still must not set whenDeleted=Delete.
		opts.DeletePVCOnScaleDown = new(false)
		opts.DeletePVCOnDeletion = new(false)
		cluster, err := framework.CreateRedkey(ctx, k8sClient, opts)
		Expect(err).NotTo(HaveOccurred())
		policyWaitReady(ctx, key, cluster.Generation)
		claims := policyClaimUIDs(ctx, key)
		Expect(claims).To(HaveLen(1))
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
		Expect(sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted).
			To(Equal(appsv1.RetainPersistentVolumeClaimRetentionPolicyType))
		Expect(k8sClient.Delete(ctx, sts, client.PropagationPolicy(metav1.DeletePropagationForeground))).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, key, &appsv1.StatefulSet{}))
		}, framework.HealthTimeout, framework.DefaultPollInterval).Should(BeTrue())
		Expect(policyClaimUIDs(ctx, key)).To(Equal(claims))
		policyUpdate(ctx, key, func(c *redisv1.Redkey) {
			c.Spec.Robin.Image = "invalid.example.test/robin:missing"
		})
		deployKey := client.ObjectKey{Name: name + "-robin", Namespace: ns.Name}
		Eventually(func(g Gomega) {
			var deployment appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, deployKey, &deployment)).To(Succeed())
			g.Expect(deployment.Spec.Template.Spec.Containers[0].Image).To(Equal("invalid.example.test/robin:missing"))
		}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
		Expect(k8sClient.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(ns.Name),
			client.MatchingLabels{
				controller.ClusterLabel: name, controller.ComponentLabel: controller.RobinComponent,
			})).To(Succeed())
		Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		Expect(k8sClient.Delete(ctx, cluster)).To(Succeed())
		policyWaitDeleted(ctx, key)
		policyExpectPVCCount(ctx, key, 0)
	})

	It("normalizes legacy PVC retention without restarting Redis and retains storage at zero", func() {
		key := client.ObjectKey{Name: "legacy-retention", Namespace: ns.Name}
		opts := framework.DefaultClusterOptions(key.Name, ns.Name).WithMode(redisv1.ModeStandalone).
			WithPVC("100Mi").WithDeletePVC(false)
		opts.Primaries = 1
		cluster, err := framework.CreateRedkey(ctx, k8sClient, opts)
		Expect(err).NotTo(HaveOccurred())
		policyWaitReady(ctx, key, cluster.Generation)
		policyExpectPVCCount(ctx, key, 1)
		claims := policyClaimUIDs(ctx, key)
		pods := policyPodStates(ctx, key)
		Expect(pods).To(HaveLen(1))
		legacyConfig, err := framework.WaitForActiveConfigApplied(
			ctx, k8sClient, key.Name, key.Namespace, framework.HealthTimeout)
		Expect(err).NotTo(HaveOccurred())

		// Stop Robin while Kubernetes establishes the legacy StatefulSet owner reference.
		const unavailableRobin = "invalid.example.test/robin:missing"
		robinDeployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name: key.Name + "-robin", Namespace: key.Namespace,
		}}
		Expect(k8sClient.Patch(ctx, robinDeployment, client.RawPatch(types.MergePatchType,
			[]byte(`{"spec":{"strategy":{"type":"Recreate","rollingUpdate":null}}}`)))).To(Succeed())
		policyUpdate(ctx, key, func(c *redisv1.Redkey) { c.Spec.Robin.Image = unavailableRobin })
		robinLabels := client.MatchingLabels{
			controller.ClusterLabel: key.Name, controller.ComponentLabel: controller.RobinComponent,
		}
		Eventually(func(g Gomega) {
			var robinPods corev1.PodList
			g.Expect(k8sClient.List(ctx, &robinPods, client.InNamespace(key.Namespace), robinLabels)).To(Succeed())
			g.Expect(robinPods.Items).To(HaveLen(1))
			g.Expect(robinPods.Items[0].Spec.Containers[0].Image).To(Equal(unavailableRobin))
		}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
		Expect(k8sClient.Patch(ctx, legacyConfig, client.RawPatch(types.MergePatchType,
			[]byte(`{"spec":{"deletePVC":null}}`)))).To(Succeed())
		Expect(legacyConfig.Spec.DeletePVC).To(BeNil())
		var sts appsv1.StatefulSet
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, key, &sts); err != nil {
				return err
			}
			sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted = appsv1.DeletePersistentVolumeClaimRetentionPolicyType
			sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled = appsv1.DeletePersistentVolumeClaimRetentionPolicyType
			return k8sClient.Update(ctx, &sts)
		})).To(Succeed())
		claimKey := client.ObjectKey{Name: "data-" + key.Name + "-0", Namespace: key.Namespace}
		Eventually(func(g Gomega) {
			var claim corev1.PersistentVolumeClaim
			g.Expect(k8sClient.Get(ctx, claimKey, &claim)).To(Succeed())
			g.Expect(claim.OwnerReferences).To(ContainElement(HaveField("UID", sts.UID)))
		}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())

		generation := policyUpdate(ctx, key, func(c *redisv1.Redkey) {
			c.Spec.Robin.Image = robinImage
			c.Spec.DeletePVCOnDeletion = new(false)
		})
		policyWaitReady(ctx, key, generation)
		Eventually(func(g Gomega) {
			var claim corev1.PersistentVolumeClaim
			g.Expect(k8sClient.Get(ctx, claimKey, &claim)).To(Succeed())
			g.Expect(claim.OwnerReferences).NotTo(ContainElement(HaveField("UID", sts.UID)))
		}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
		Expect(policyPodStates(ctx, key)).To(Equal(pods))
		policyUpdate(ctx, key, func(c *redisv1.Redkey) { c.Spec.Primaries = 0 })
		waitForScaledToZero(ctx, key.Name, key.Namespace)
		Expect(policyClaimUIDs(ctx, key)).To(Equal(claims))
	})

	It("terminates Redis when a PVC selected for retention is already deleting", func() {
		key := client.ObjectKey{Name: "already-deleting-pvc", Namespace: ns.Name}
		opts := framework.DefaultClusterOptions(key.Name, ns.Name).WithMode(redisv1.ModeStandalone).
			WithPVC("100Mi").WithDeletePVC(false)
		opts.Primaries = 1
		opts.DeletePVCOnDeletion = new(false)
		cluster, err := framework.CreateRedkey(ctx, k8sClient, opts)
		Expect(err).NotTo(HaveOccurred())
		policyWaitReady(ctx, key, cluster.Generation)
		claimKey := client.ObjectKey{Name: "data-" + key.Name + "-0", Namespace: key.Namespace}
		var claim corev1.PersistentVolumeClaim
		Expect(k8sClient.Get(ctx, claimKey, &claim)).To(Succeed())
		Expect(k8sClient.Delete(ctx, &claim)).To(Succeed())
		Expect(k8sClient.Get(ctx, claimKey, &claim)).To(Succeed())
		Expect(claim.DeletionTimestamp.IsZero()).To(BeFalse())
		Expect(claim.Finalizers).To(ContainElement("kubernetes.io/pvc-protection"))
		Expect(k8sClient.Delete(ctx, cluster)).To(Succeed())
		policyWaitDeleted(ctx, key)
		policyExpectPVCCount(ctx, key, 0)
	})

	charts := map[string]string{"bundled": filepath.Join("charts", "redkey")}
	if path := os.Getenv("E2E_PLATFORM_CHART"); path != "" {
		charts["platform"] = path
	}
	for chartName, chartPath := range charts {
		Context("Helm "+chartName+" chart", Label("helm"), func() {
			values := func() map[string]string {
				return map[string]string{
					"mode": "standalone", "primaries": "1", "ephemeral": "false", "storage": "100Mi",
					"purgeKeysOnRebalance": "false", "deletePVC": "false", "deletePVCOnScaleDown": "false",
					"deletePVCOnDeletion": "false", "image": framework.GetRedisImage(),
					"robin.image": robinImage, "robin.imagePullPolicy": "IfNotPresent", "waitReady.enabled": "false",
				}
			}
			It("upgrades legacy true -> false and waits for completed PVC cleanup on uninstall", func() {
				const name = "helm-pvc-upgrade"
				key := client.ObjectKey{Name: name, Namespace: ns.Name}
				settings := values()
				Expect(framework.HelmInstall(name, chartPath, ns.Name, settings)).To(Succeed())
				cluster, err := framework.WaitForClusterReady(ctx, k8sClient, key, framework.CreationTimeout)
				Expect(err).NotTo(HaveOccurred())
				for _, legacy := range []string{"true", "false"} {
					settings["deletePVC"] = legacy
					Expect(framework.HelmUpgrade(name, chartPath, ns.Name, settings)).To(Succeed())
					Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
					policyWaitReady(ctx, key, cluster.Generation)
					Expect(*cluster.Spec.DeletePVCOnScaleDown).To(BeFalse())
					Expect(*cluster.Spec.DeletePVCOnDeletion).To(BeFalse())
					Eventually(func(g Gomega) {
						var sts appsv1.StatefulSet
						g.Expect(k8sClient.Get(ctx, key, &sts)).To(Succeed())
						want := appsv1.RetainPersistentVolumeClaimRetentionPolicyType
						if legacy == "true" {
							want = appsv1.DeletePersistentVolumeClaimRetentionPolicyType
						}
						g.Expect(sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled).To(Equal(want))
						g.Expect(sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted).
							To(Equal(appsv1.RetainPersistentVolumeClaimRetentionPolicyType))
					}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
				}
				pods := policyPodStates(ctx, key)
				Expect(pods).To(HaveLen(1))
				settings["deletePVCOnDeletion"] = "true"
				Expect(framework.HelmUpgrade(name, chartPath, ns.Name, settings)).To(Succeed())
				Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
				policyWaitReady(ctx, key, cluster.Generation)
				Expect(policyPodStates(ctx, key)).To(Equal(pods))
				Expect(framework.HelmUninstallAndWait(name, ns.Name, 2*time.Minute)).To(Succeed())
				policyWaitDeleted(ctx, key)
				policyExpectPVCCount(ctx, key, 0)
			})

			DescribeTable("uninstall with a protected PVC",
				func(wait bool) {
					const name = "helm-pvc-blocked"
					key := client.ObjectKey{Name: name, Namespace: ns.Name}
					settings := values()
					settings["deletePVCOnDeletion"] = "true"
					Expect(framework.HelmInstall(name, chartPath, ns.Name, settings)).To(Succeed())
					_, err := framework.WaitForClusterReady(ctx, k8sClient, key, framework.CreationTimeout)
					Expect(err).NotTo(HaveOccurred())
					claimName := "data-" + name + "-0"
					holder = policyHolder(ctx, ns.Name, claimName)
					if wait {
						err := framework.HelmUninstallAndWait(name, ns.Name, 45*time.Second)
						Expect(err).To(HaveOccurred())
						Expect(err.Error()).To(MatchRegexp("deadline|timed out|timeout"))
					} else {
						Expect(framework.HelmUninstall(name, ns.Name)).To(Succeed())
					}
					policyExpectBlocked(ctx, key, claimName)
					Expect(k8sClient.Delete(ctx, holder)).To(Succeed())
					holder = nil
					policyWaitDeleted(ctx, key)
					policyExpectPVCCount(ctx, key, 0)
				},
				Entry("without wait returns while the CR is Terminating", false),
				Entry("with wait times out, then cleanup recovers", true),
			)
		})
	}
})

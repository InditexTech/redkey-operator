// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"fmt"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
	"github.com/inditextech/redkey-operator/test/chaos/framework"
	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// A configuration that changes the topology and the image in one update. Robin scales first, and it marked the
// configuration Applied when the scale finished (redkey-robin#194): the Redkey was Ready with the new image in its
// spec while the StatefulSet and every pod kept running the old one, and no later configuration noticed it. The cluster
// must go on to the upgrade once the scale is done, and end with the topology that was asked for, every pod and the
// StatefulSet on the new image, every control key and a client that can write and read.

// expectScaledThenUpgraded requires that the config that carried both changes went through the scale and then through
// the upgrade, in that order.
func expectScaledThenUpgraded(steps []e2e.UpgradeStep, sequence int, scaling string) {
	var statuses []string
	for _, s := range steps {
		GinkgoWriter.Printf("Config step: %s\n", s)
		if s.Sequence == sequence && (len(statuses) == 0 || statuses[len(statuses)-1] != s.Status) {
			statuses = append(statuses, s.Status)
		}
	}
	scaled := slices.Index(statuses, scaling)
	upgraded := slices.Index(statuses, redkeyv1beta1.ClusterStatusUpgrading)
	Expect(scaled).To(BeNumerically(">=", 0), "the config never went through %s: %v", scaling, statuses)
	Expect(upgraded).To(BeNumerically(">", scaled),
		"the config did not go on to the upgrade after %s: %v", scaling, statuses)
}

// expectStatefulSetImage requires that the pod template of the StatefulSet has the image.
func (fx *replicatedFixture) expectStatefulSetImage(image string) {
	By("verifying that the StatefulSet runs " + image)
	sts, err := k8sClientset.AppsV1().StatefulSets(fx.ns()).Get(ctx, clusterName, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(sts.Spec.Template.Spec.Containers).NotTo(BeEmpty())
	Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal(image))
}

var _ = Describe("Chaos with replicas: a change of the topology together with an upgrade",
	Label("chaos", "replicated", "upgrade"), func() {
		var fx *replicatedFixture

		AfterEach(func() { fx.teardown() })

		cases := []struct {
			name                    string
			persistent              bool
			primaries, replicas     int32
			toPrimaries, toReplicas int32
			scaling                 string
		}{
			{"scales up and upgrades (ephemeral)", false, 3, 1, 4, 1, redkeyv1beta1.ClusterStatusScalingUp},
			{"scales up and upgrades (persistent)", true, 3, 1, 4, 1, redkeyv1beta1.ClusterStatusScalingUp},
			{"scales down and upgrades (ephemeral)", false, 4, 1, 3, 1, redkeyv1beta1.ClusterStatusScalingDown},
			{"adds a replica per primary and upgrades (ephemeral)", false, 3, 1, 3, 2,
				redkeyv1beta1.ClusterStatusScalingUp},
		}
		for _, tc := range cases {
			var labels []any
			if tc.persistent {
				labels = append(labels, Label("persistent"))
			}
			It(tc.name, append(labels, func() {
				fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-su-%d", GinkgoParallelProcess()),
					framework.ReplicatedClusterOptions(clusterName, "", tc.primaries, tc.replicas, tc.persistent))
				fx.startLoad()
				start := time.Now()
				image := upgradeImage()

				sequence, recorder := fx.startUpgradeWith(image, func(c *redkeyv1beta1.Redkey) {
					c.Spec.Primaries = tc.toPrimaries
					c.Spec.ReplicasPerPrimary = tc.toReplicas
				})
				fx.primaries, fx.replicas, fx.ranges = int(tc.toPrimaries), int(tc.toReplicas), nil

				fx.waitRecovered("a change of the topology together with an upgrade")
				expectScaledThenUpgraded(recorder.Stop(), sequence, tc.scaling)
				fx.expectUpgradeDone()
				fx.expectRedisPods(image)
				fx.expectStatefulSetImage(image)
				fx.checkProbe("a change of the topology together with an upgrade", start, time.Now(),
					framework.LimitsScaleWithUpgrade, 0)
				fx.finish()
			})...)
		}
	})

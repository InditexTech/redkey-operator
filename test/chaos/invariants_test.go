// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
	"github.com/inditextech/redkey-operator/test/chaos/framework"
)

const (
	// endOfSpecSettle bounds how long the end of a spec waits for the cluster to be idle with no open ASM task. A
	// spec ends once the cluster is ready, so this only absorbs the last reconcile; a task that stays open longer is
	// one that Redis retries (redkey-operator#211).
	endOfSpecSettle = 2 * time.Minute
	// reasonIdle is the reason of the Progressing condition of a Redkey that applies no configuration.
	reasonIdle = "Idle"
	// maxListedProblems bounds the lines of one invariant in the message of a failure.
	maxListedProblems = 10
)

// checkEndOfSpecLive checks the invariants that the cluster itself tells, while it is still there: no open ASM task,
// and the Progressing condition True/Idle. It prints the failed and canceled tasks that the nodes keep as anomalies.
func checkEndOfSpecLive(namespace string) []string {
	var problems []string
	var active, all []framework.MigrationTask
	deadline := time.Now().Add(endOfSpecSettle)
	for {
		var err error
		all, err = framework.MigrationTasks(ctx, k8sClientset, namespace, clusterName)
		active = slices.DeleteFunc(slices.Clone(all), framework.MigrationTask.Done)
		cond := progressing(namespace)
		idle := cond != nil && cond.Status == "True" && cond.Reason == reasonIdle
		if err == nil && len(active) == 0 && idle {
			break
		}
		if time.Now().After(deadline) {
			if err != nil {
				problems = append(problems, fmt.Sprintf("the ASM tasks could not be listed: %v", err))
			}
			for i, t := range active {
				if i == maxListedProblems {
					problems = append(problems, fmt.Sprintf("... and %d more open ASM tasks", len(active)-i))
					break
				}
				problems = append(problems, "open ASM task "+t.String())
			}
			if !idle {
				problems = append(problems, "the Progressing condition is not True/Idle: "+describeCondition(cond))
			}
			break
		}
		time.Sleep(5 * time.Second)
	}

	failed := map[string]int{}
	for _, t := range all {
		if state := strings.ToLower(t.State); state == "failed" || strings.HasPrefix(state, "cancel") {
			failed[fmt.Sprintf("%s task %s", t.Operation, state)]++
		}
	}
	for msg, n := range failed {
		GinkgoWriter.Println(framework.Anomaly{Source: framework.RedisContainer, Kind: "task", Count: n, Msg: msg})
	}
	return problems
}

func progressing(namespace string) *metav1.Condition {
	rk := &redkeyv1beta1.Redkey{}
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: clusterName}, rk); err != nil {
		return nil
	}
	return meta.FindStatusCondition(rk.Status.Conditions, redkeyv1beta1.ConditionProgressing)
}

func describeCondition(c *metav1.Condition) string {
	if c == nil {
		return "missing"
	}
	return fmt.Sprintf("%s/%s %q", c.Status, c.Reason, c.Message)
}

// checkEndOfSpecLogs checks the invariants that the recorded logs tell: no ERROR line of Robin that the allowlist
// does not accept, and no crash of Redis that no fault caused. It prints the anomalies of the logs, and returns the
// slots that Robin gave up (see reportSlotsGivenUp).
func checkEndOfSpecLogs(dir string) ([]string, []framework.RobinLogLine) {
	scan, err := framework.ScanRecording(dir)
	if err != nil {
		return []string{fmt.Sprintf("the recorded logs could not be read: %v", err)}, nil
	}
	for _, a := range scan.Anomalies {
		GinkgoWriter.Println(a)
	}
	var problems []string
	for i, l := range scan.RobinErrors {
		if i == maxListedProblems {
			problems = append(problems, fmt.Sprintf("... and %d more ERROR lines of Robin", len(scan.RobinErrors)-i))
			break
		}
		problems = append(problems, "ERROR line of Robin: "+l.Raw)
	}
	for _, c := range scan.UninjectedCrashes() {
		problems = append(problems, fmt.Sprintf("crash of Redis that no fault caused, in %s: %s", c.File, c.Header))
	}
	return problems, scan.SlotsGivenUp
}

// reportSlotsGivenUp prints the lines with which Robin gave up slots in a cluster with replicas, where it can mean
// that data was lost, and reports whether there are any, so that the recording of the spec is kept to diagnose them.
// Without replicas it is what Robin does with every primary that is lost.
func reportSlotsGivenUp(namespace string, lines []framework.RobinLogLine) bool {
	if len(lines) == 0 {
		return false
	}
	rk := &redkeyv1beta1.Redkey{}
	err := k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: clusterName}, rk)
	if err == nil && rk.Spec.ReplicasPerPrimary == 0 {
		return false
	}
	for _, l := range lines[:min(len(lines), maxListedProblems)] {
		GinkgoWriter.Printf("SLOTS GIVEN UP in %s: %s\n", namespace, l.Raw)
	}
	return true
}

// endOfSpecError turns the problems of the invariants into the error that fails the spec, or into a warning when
// CHAOS_INVARIANTS=warn.
func endOfSpecError(namespace string, problems []string) error {
	if len(problems) == 0 {
		return nil
	}
	msg := fmt.Sprintf("the end-of-spec invariants do not hold in namespace %s:\n  %s", namespace,
		strings.Join(problems, "\n  "))
	if framework.GetInvariantsMode() == framework.InvariantsWarn {
		for _, p := range problems {
			GinkgoWriter.Printf("INVARIANTS WARNING: %s\n", p)
		}
		return nil
	}
	return errors.New(msg)
}

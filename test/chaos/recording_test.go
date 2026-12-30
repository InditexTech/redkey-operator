// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"sync"

	. "github.com/onsi/ginkgo/v2"

	"github.com/inditextech/redkey-operator/test/chaos/framework"
)

// recording is the recorder of a chaos namespace and whether the snapshot of the failure was taken.
type recording struct {
	recorder    *framework.NamespaceRecorder
	snapshotted bool
}

var (
	recordingsMu sync.Mutex
	recordings   = map[string]*recording{}
)

// startRecording records the logs and the events of the namespace from now on, when CHAOS_ARTIFACTS_DIR is set.
func startRecording(namespace string) {
	r := framework.StartNamespaceRecorder(ctx, k8sClientset, namespace)
	if r == nil {
		return
	}
	recordingsMu.Lock()
	defer recordingsMu.Unlock()
	recordings[namespace] = &recording{recorder: r}
}

// snapshotRecording writes the snapshot of the failure next to the recording of the namespace. It runs before any
// other diagnostic, while the state is still the one of the failure.
func snapshotRecording(namespace string) {
	recordingsMu.Lock()
	rec := recordings[namespace]
	recordingsMu.Unlock()
	if rec == nil || rec.snapshotted {
		return
	}
	rec.snapshotted = true
	framework.WriteFailureSnapshot(ctx, k8sClient, k8sClientset, namespace, clusterName, rec.recorder.Dir())
}

// stopRecording stops following the logs and the events of the namespace, so that what was recorded is complete, and
// returns where it is. The recording is kept until finishRecording.
func stopRecording(namespace string) string {
	recordingsMu.Lock()
	rec := recordings[namespace]
	recordingsMu.Unlock()
	if rec == nil {
		return ""
	}
	rec.recorder.Stop()
	return rec.recorder.Dir()
}

// finishRecording stops the recording of the namespace: it keeps it, with the snapshot, when the spec failed, and
// removes it when the spec passed. A second call does nothing.
func finishRecording(namespace string) {
	finishRecordingKeeping(namespace, CurrentSpecReport().Failed())
}

// finishRecordingKeeping is finishRecording for a spec that keep says whether to keep: the end-of-spec invariants
// fail a spec only after its namespace is cleaned up, and one that passed is kept when Robin gave up slots in a
// cluster with replicas.
func finishRecordingKeeping(namespace string, keep bool) {
	recordingsMu.Lock()
	rec := recordings[namespace]
	delete(recordings, namespace)
	recordingsMu.Unlock()
	if rec == nil {
		return
	}
	if !keep {
		rec.recorder.Discard()
		return
	}
	if !rec.snapshotted {
		framework.WriteFailureSnapshot(ctx, k8sClient, k8sClientset, namespace, clusterName, rec.recorder.Dir())
	}
	rec.recorder.Stop()
	GinkgoWriter.Printf("The logs, events and snapshot of namespace %s are in %s\n", namespace, rec.recorder.Dir())
}

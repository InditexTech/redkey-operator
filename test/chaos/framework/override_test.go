// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

func TestBuildRedkeyCarriesTheDefaultOverride(t *testing.T) {
	override := DefaultClusterOptions("c", "ns", 3, false).BuildRedkey().Spec.Override
	if override == nil || override.StatefulSet == nil || override.Service == nil {
		t.Fatalf("got %+v, want a StatefulSet and a Service override", override)
	}
	meta := override.StatefulSet.Spec.Template.Metadata
	if meta.Labels[OverrideMarker] == "" || meta.Annotations[OverrideMarker] == "" ||
		override.Service.Metadata.Labels[OverrideMarker] == "" {
		t.Errorf("the pods need a label and an annotation and the Service a label: %+v, %+v", meta, override.Service)
	}
}

func TestBuildRedkeyKeepsTheOverrideOfTheSpecWithTheDefaultOne(t *testing.T) {
	affinity := &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{}}
	own := &redkeyv1beta1.PartialStatefulSet{Spec: &redkeyv1beta1.PartialStatefulSetSpec{
		Template: &redkeyv1beta1.PartialPodTemplateSpec{Spec: redkeyv1beta1.PartialPodSpec{Affinity: affinity}},
	}}
	opts := DefaultClusterOptions("c", "ns", 3, false)
	opts.StatefulSetOverride = own

	template := opts.BuildRedkey().Spec.Override.StatefulSet.Spec.Template

	if template.Spec.Affinity == nil || template.Metadata.Labels[OverrideMarker] == "" {
		t.Errorf("got %+v, want the affinity of the spec and the default metadata", template)
	}
	if own.Spec.Template.Metadata.Labels != nil {
		t.Errorf("the override of the spec was modified: %+v", own.Spec.Template.Metadata)
	}
}

func TestBuildRedkeyWithoutOverride(t *testing.T) {
	opts := DefaultClusterOptions("c", "ns", 3, false)
	opts.NoOverride = true
	if got := opts.BuildRedkey().Spec.Override; got != nil {
		t.Errorf("got override %+v, want none", got)
	}
}

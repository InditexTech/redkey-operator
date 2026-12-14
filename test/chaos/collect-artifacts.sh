#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL S.A. (INDITEX S.A.)
# SPDX-License-Identifier: Apache-2.0
#
# Collects the state of the chaos namespaces that are still in the cluster into a directory, for
# the artifacts of the chaos workflow. A spec that fails leaves its namespace when
# CHAOS_KEEP_NAMESPACE_ON_FAILED is set, and so does a run that is cancelled or times out.
#
# For every namespace: the Redkey and RedkeyConfig status, the pods, their events and description,
# the logs of every pod (the operator, Robin and Redis; the previous container too when it
# restarted) and the CLUSTER NODES that each Redis node reports.
#
# Usage: collect-artifacts.sh <output-dir>
#
# Every command is best effort: a pod that is gone or not answering must not stop the rest.

set -uo pipefail

out="${1:?usage: collect-artifacts.sh <output-dir>}"
mkdir -p "$out"

{
  echo "# nodes"
  kubectl get nodes -o wide
  echo
  echo "# namespaces"
  kubectl get namespaces --show-labels
} >"$out/cluster.txt" 2>&1

# CreateNamespace labels every chaos namespace with this pod-security level.
namespaces="$(kubectl get namespaces -l pod-security.kubernetes.io/enforce=privileged \
  -o jsonpath='{.items[*].metadata.name}' 2>/dev/null)"

if [[ -z "$namespaces" ]]; then
  echo "No chaos namespace is left in the cluster." | tee "$out/no-namespaces.txt"
  exit 0
fi

for ns in $namespaces; do
  dir="$out/$ns"
  mkdir -p "$dir/logs" "$dir/cluster-nodes"
  echo "Collecting namespace $ns"

  kubectl get redkeys,redkeyconfigs -n "$ns" -o yaml >"$dir/redkey-status.yaml" 2>&1
  kubectl get pods -n "$ns" -o wide >"$dir/pods.txt" 2>&1
  kubectl get events -n "$ns" --sort-by=.lastTimestamp >"$dir/events.txt" 2>&1
  kubectl describe pods -n "$ns" >"$dir/pods-describe.txt" 2>&1

  for pod in $(kubectl get pods -n "$ns" -o jsonpath='{.items[*].metadata.name}' 2>/dev/null); do
    kubectl logs -n "$ns" "$pod" --all-containers --timestamps >"$dir/logs/$pod.log" 2>&1
    # Empty unless a container restarted, so the file is removed in that case.
    if ! kubectl logs -n "$ns" "$pod" --all-containers --timestamps --previous \
      >"$dir/logs/$pod.previous.log" 2>/dev/null || [[ ! -s "$dir/logs/$pod.previous.log" ]]; then
      rm -f "$dir/logs/$pod.previous.log"
    fi
  done

  for pod in $(kubectl get pods -n "$ns" -l redkey.inditex.dev/component=redis \
    -o jsonpath='{.items[*].metadata.name}' 2>/dev/null); do
    timeout 30 kubectl exec -n "$ns" "$pod" -- redis-cli cluster nodes \
      >"$dir/cluster-nodes/$pod.txt" 2>&1
  done
done

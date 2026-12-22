#!/usr/bin/env bash
# Copyright (c) 2026 OpenFuyao Contributors.
# SPDX-License-Identifier: MulanPSL-2.0
set -euo pipefail

: "${NAMESPACE:?use a dedicated namespace authorized for autoPVC}"
: "${STORAGE_CLASS:?set a permitted StorageClass with available capacity}"
: "${NODE_NAME:?set the target test node hostname label}"
image="${TEST_IMAGE:-busybox:1.36.1}"
pod="orders-$(date +%s)-$RANDOM"
kubectl_test() { kubectl -n "$NAMESPACE" "$@"; }

manifest() {
  cat <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: $pod
  annotations:
    openfuyao.cn/rootfs-storage-class: "$STORAGE_CLASS"
    openfuyao.cn/rootfs.spec: '[{"containerName":"worker"},{"containerName":"api"}]'
spec:
  terminationGracePeriodSeconds: 1
  nodeSelector:
    kubernetes.io/hostname: "$NODE_NAME"
  containers:
  - &app
    name: api
    image: "$image"
    imagePullPolicy: IfNotPresent
    command: [sh, -c, 'while true; do sleep 60; done']
  - <<: *app
    name: worker
  - <<: *app
    name: metrics
YAML
}

# Avoid touching pre-existing data. On failure preserve the test objects for diagnosis.
claim=$(manifest | kubectl_test create -f - --dry-run=server -o jsonpath='{.spec.volumes[?(@.name=="rootpv-auto")].persistentVolumeClaim.claimName}')
[[ "$claim" == rootpv-* ]]
[[ -z "$(kubectl_test get pvc "$claim" --ignore-not-found -o name)" ]]
printf 'Testing namespace %s, Pod %s, PVC %s\n' "$NAMESPACE" "$pod" "$claim"

binding() {
  kubectl_test get pvc "$claim" -o jsonpath='{.metadata.uid} {.spec.volumeName}'
}
start_pod() {
  manifest | kubectl_test create -f -
  kubectl_test wait "pod/$pod" --for=condition=Ready --timeout=180s
  pod_uid=$(kubectl_test get pod "$pod" -o jsonpath='{.metadata.uid}')
  claim_uid=$(kubectl_test get pod "$pod" -o jsonpath='{.metadata.annotations.openfuyao\.cn/rootfs-pvc-uid}')
  [[ -n "$claim_uid" && "$(binding)" == "$claim_uid "?* ]]
  kubectl_test exec "$pod" -c metrics -- sh -ec 'test ! -e /var/run/rootpv/rootfs-anchor/rootpv-auto && test ! -e /order-id.txt'
}
start_pod
first_uid=$pod_uid
first_binding=$(binding)
[[ "$(kubectl_test get pvc "$claim" -o jsonpath='{.metadata.annotations.openfuyao\.cn/rootfs-created-for-uid}')" == "$first_uid" ]]
for container in api worker metrics; do
  kubectl_test exec "$pod" -c "$container" -- sh -ec "echo $container >/order-id.txt; sync"
done
kubectl_test delete pod "$pod" --timeout=120s
[[ "$(binding)" == "$first_binding" ]]
start_pod
[[ "$pod_uid" != "$first_uid" && "$(binding)" == "$first_binding" ]]
for container in api worker; do
  [[ "$(kubectl_test exec "$pod" -c "$container" -- cat /order-id.txt)" == "$container" ]]
done
kubectl_test delete pod "$pod" --timeout=120s
[[ "$(binding)" == "$first_binding" ]]
kubectl_test delete pvc "$claim" --timeout=120s
echo "PASS automatic claim reuse and per-container persistence"

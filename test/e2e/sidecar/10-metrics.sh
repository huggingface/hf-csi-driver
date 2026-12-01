#!/usr/bin/env bash
# The injected sidecar serves its cache metrics when the chart sets
# hfMount.metricsPort. Skipped when the webhook runs without it.

set -euo pipefail
SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" &>/dev/null && pwd)
# shellcheck source=../lib.sh
source "$SCRIPT_DIR/../lib.sh"

port=$(kubectl get deployment hf-csi-hf-csi-driver-webhook -o jsonpath='{.spec.template.spec.containers[0].args}' \
  | grep -o -- '--sidecar-metrics-port=[0-9]*' | cut -d= -f2 || true)
if [[ -z "$port" ]]; then
  log "SKIP: sidecar/10-metrics (webhook runs without --sidecar-metrics-port)"
  exit 0
fi

kubectl apply -f - <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: test-metrics
spec:
  containers:
  - name: test
    image: $BUSYBOX_IMAGE
    command: ["sh", "-c", "cat /model/config.json > /dev/null && wget -qO- http://127.0.0.1:$port/metrics && sleep 3600"]
    volumeMounts:
    - name: model
      mountPath: /model
      readOnly: true
  volumes:
  - name: model
    csi:
      driver: hf.csi.huggingface.co
      volumeAttributes:
        sourceType: repo
        sourceId: openai-community/gpt2
  restartPolicy: Never
YAML

wait_pod_ready test-metrics 180s
kubectl get pod test-metrics -o jsonpath='{.spec.initContainers[0].ports[0].name}' | grep -qx hfmount-metrics \
  || fail "the sidecar does not declare the hfmount-metrics port"
for _ in $(seq 1 30); do
  kubectl logs test-metrics -c test 2>/dev/null | grep -q '^hf_mount_cache_hits_total{source="model/openai-community/gpt2/main"' && break
  sleep 1
done
kubectl logs test-metrics -c test | grep '^hf_mount_cache_' \
  || fail "the sidecar serves no cache metrics on port $port"
kubectl logs test-metrics -c test | grep -q 'source="model/openai-community/gpt2/main"' \
  || fail "the metrics have no source label for the volume"
kubectl delete pod test-metrics --wait=false
ok "sidecar/10-metrics"

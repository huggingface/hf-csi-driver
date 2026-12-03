#!/usr/bin/env bash
# The injected sidecar serves its cache metrics on the port set by the chart
# value hfMount.metricsPort (setup-cluster.sh sets it in sidecar mode).

set -euo pipefail
SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" &>/dev/null && pwd)
# shellcheck source=../lib.sh
source "$SCRIPT_DIR/../lib.sh"

kubectl apply -f - <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: test-metrics
spec:
  containers:
  - name: test
    image: $BUSYBOX_IMAGE
    command: ["sh", "-c", "cat /model/config.json > /dev/null && wget -qO- http://127.0.0.1:$SIDECAR_METRICS_PORT/metrics"]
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

wait_pod_succeeded test-metrics 180s
kubectl get pod test-metrics -o jsonpath='{.spec.initContainers[0].ports[0].name}' | grep -qx hfmount-metrics \
  || fail "the sidecar does not declare the hfmount-metrics port"
kubectl logs test-metrics -c test | grep '^hf_mount_cache_hits_total{source="model/openai-community/gpt2/main"' \
  || fail "the sidecar serves no cache metrics for the volume"
ok "sidecar/10-metrics"

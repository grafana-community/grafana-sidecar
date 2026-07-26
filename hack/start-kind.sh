#!/usr/bin/env bash

set -eu

KIND="${KIND:-kind}"
KIND_NODE_VERSION="${KIND_NODE_VERSION:-v1.36.1}"
KIND_CLUSTER_NAME="${KIND_CLUSTER_NAME:-kind-grafana}"
KUBECONFIG="${KUBECONFIG:-~/.kube/kind-grafana-sidecar}"

HELM="${HELM:-helm}"
PROM_STACK_VERSION="${PROM_STACK_VERSION:-87.17.0}"

# Find the script directory
SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" &>/dev/null && pwd)"

# Check if named kind cluster already exists
if [[ "$($KIND get clusters)" = "$KIND_CLUSTER_NAME" ]]; then
    exit 0
fi

echo ""
echo "# Starting Kind cluster #"
${KIND} --kubeconfig "${KUBECONFIG}" create cluster \
    --name "${KIND_CLUSTER_NAME}" \
    --wait 120s \
    --config="${SCRIPT_DIR}/cluster.yaml" \
    --image="kindest/node:${KIND_NODE_VERSION}"

echo ""
echo "# Installing kube-prometheus-stack Helm Chart #"
${HELM} repo add prometheus-community https://prometheus-community.github.io/helm-charts
${HELM} repo update
${HELM} install prom-stack prometheus-community/kube-prometheus-stack --version "$PROM_STACK_VERSION" --values "${SCRIPT_DIR}/prom-stack-values.yaml"

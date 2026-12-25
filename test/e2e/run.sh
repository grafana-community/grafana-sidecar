#!/usr/bin/env bash
# Runs the image against a real Kubernetes API server and a real Grafana.
set -euo pipefail

IMAGE=${IMAGE:-ghcr.io/grafana-community/grafana-sidecar:dev}
GRAFANA_IMAGE=${GRAFANA_IMAGE:-grafana/grafana:13.4.1}
K3S_IMAGE=${K3S_IMAGE:-rancher/k3s:v1.36.2-k3s1}

id=sidecar-e2e-$$
work=$(mktemp -d)
here=$(cd "$(dirname "$0")" && pwd)

cleanup() {
  status=$?
  if [ "$status" -ne 0 ]; then
    docker logs "$id-sidecar" 2>&1 | tail -n 50 || true
  fi
  docker rm -fv "$id-sidecar" "$id-grafana" "$id-k3s" >/dev/null 2>&1 || true
  docker volume rm "$id-provisioning" "$id-dashboards" >/dev/null 2>&1 || true
  docker network rm "$id" >/dev/null 2>&1 || true
  rm -rf "$work"
  exit "$status"
}
trap cleanup EXIT

eventually() {
  local what=$1
  shift
  for _ in $(seq 60); do
    if "$@" >/dev/null 2>&1; then
      echo "ok: $what"
      return
    fi
    sleep 1
  done
  echo "FAILED: $what" >&2
  return 1
}

kubectl() { docker exec -i "$id-k3s" kubectl "$@"; }
api() { docker exec "$id-grafana" curl -sf -u admin:secret "http://localhost:3000$1"; }
returns() { api "$1" | grep -F "$2"; }
read_only() {
  docker exec "$id-grafana" curl -s -u admin:secret -H 'Content-Type: application/json' http://localhost:3000/api/dashboards/db \
    -d "{\"overwrite\": true, \"dashboard\": {\"uid\": \"$1\", \"title\": \"x\"}}" | grep 'Cannot save provisioned dashboard'
}
absent() { ! api "$1"; }
published() { docker exec "$id-sidecar" wget -qO- http://127.0.0.1:8080/metrics | grep "publishes_total{provisioner=\"$1\",result=\"success\"} $2\$"; }
ready() { docker exec "$id-sidecar" wget -qO- http://127.0.0.1:8080/readyz; }

docker network create "$id" >/dev/null
# Only the API server is needed.
docker run -d --name "$id-k3s" --hostname k3s --network "$id" --privileged \
  -v "$here:/e2e:ro" "$K3S_IMAGE" server --disable-agent \
  --disable coredns,local-storage,metrics-server,servicelb,traefik --tls-san "$id-k3s" >/dev/null
eventually "Kubernetes API is up" kubectl get serviceaccount default
docker exec "$id-k3s" cat /etc/rancher/k3s/k3s.yaml | sed "s/127.0.0.1/$id-k3s/" >"$work/kubeconfig"
chmod 0755 "$work"
chmod 0644 "$work/kubeconfig"

kubectl apply -f - <"$here/resources.yaml" >/dev/null
key=$(openssl genrsa -traditional 2048 2>/dev/null | base64 | tr -d '\n')
sed "s|PRIVATE_KEY|$key|" "$here/git-sync.yaml" | kubectl apply -f - >/dev/null

# Serves the dashboard to download.
docker exec -d "$id-k3s" kubectl proxy --address=0.0.0.0 --accept-hosts='.*' --www=/e2e --www-prefix=/e2e/
eventually "download server is up" docker exec "$id-k3s" wget -qO- http://127.0.0.1:8001/e2e/download.json

# What the projected volumes of a pod would contain.
kubectl create serviceaccount grafana >/dev/null
kubectl create token grafana --audience grafana >"$work/token"
kubectl create token grafana >"$work/api-token"
docker exec "$id-k3s" cat /var/lib/rancher/k3s/server/tls/server-ca.crt >"$work/ca.crt"
chmod 0644 "$work"/*

docker volume create "$id-provisioning" >/dev/null
docker volume create "$id-dashboards" >/dev/null
docker run --rm --user 0 --entrypoint sh -v "$id-provisioning:/etc/grafana/provisioning" -v "$id-dashboards:/tmp/dashboards" \
  -v "$here:/e2e:ro" "$IMAGE" -c 'cd /etc/grafana/provisioning && mkdir -p dashboards datasources alerting &&
    cp /e2e/provider.yaml dashboards/ && chown -R 472:0 /etc/grafana/provisioning /tmp/dashboards'

docker run -d --name "$id-sidecar" --network "$id" --read-only --cap-drop ALL \
  -e KUBECONFIG=/kube/kubeconfig \
  -v "$work:/kube:ro" -v "$here:/e2e:ro" \
  -v "$id-provisioning:/etc/grafana/provisioning" -v "$id-dashboards:/tmp/dashboards" \
  "$IMAGE" --config.file=/e2e/config.yaml --log.format=logfmt >/dev/null
eventually "sidecar is ready before Grafana runs" ready

# Joining the network of the sidecar is what containers of a pod do.
docker run -d --name "$id-grafana" --network "container:$id-sidecar" -e GF_SECURITY_ADMIN_PASSWORD=secret \
  -e GF_AUTH_JWT_ENABLED=true -e GF_AUTH_JWT_HEADER_NAME=X-JWT-Assertion \
  -e GF_AUTH_JWT_USERNAME_CLAIM=sub -e GF_AUTH_JWT_AUTO_SIGN_UP=true \
  -e GF_AUTH_JWT_JWK_SET_URL="https://$id-k3s:6443/openid/v1/jwks" \
  -e GF_AUTH_JWT_JWK_SET_BEARER_TOKEN_FILE=/kube/api-token -e GF_AUTH_JWT_TLS_CLIENT_CA=/kube/ca.crt \
  -e GF_AUTH_JWT_EXPECT_CLAIMS='{"aud": ["grafana"]}' \
  -e GF_AUTH_JWT_ROLE_ATTRIBUTE_PATH="sub == 'system:serviceaccount:default:grafana' && 'GrafanaAdmin'" \
  -e GF_AUTH_JWT_ROLE_ATTRIBUTE_STRICT=true -e GF_AUTH_JWT_ALLOW_ASSIGN_GRAFANA_ADMIN=true \
  -v "$work:/kube:ro" \
  -v "$id-provisioning:/etc/grafana/provisioning" -v "$id-dashboards:/tmp/dashboards" "$GRAFANA_IMAGE" >/dev/null

folder=/apis/folder.grafana.app/v1/namespaces/default/folders/e2e
gitsync=/apis/provisioning.grafana.app/v0alpha1/namespaces/default
eventually "datasource" api /api/datasources/uid/e2e
eventually "contact point" sh -c "docker exec $id-grafana curl -sf -u admin:secret http://localhost:3000/api/v1/provisioning/contact-points | grep e2e"
eventually "dashboard" api /api/dashboards/uid/one
eventually "dashboard is in its folder" returns /api/dashboards/uid/one '"folderTitle":"Sub"'
eventually "dashboard can't be changed in Grafana" read_only one
eventually "dashboard from a file" api /api/dashboards/uid/file
eventually "downloaded dashboard" returns /api/dashboards/uid/download '"title":"Downloaded"'
eventually "downloaded dashboard uses the data source" returns /api/dashboards/uid/download '"uid":"e2e"'
eventually "folder from a manifest" api "$folder"
eventually "Git Sync connection" api "$gitsync/connections/e2e"
eventually "Git Sync repository" api "$gitsync/repositories/e2e"
eventually "one initial reload" published dashboard-files 1

{
  for i in $(seq 30); do
    cat <<EOF
---
apiVersion: v1
kind: ConfigMap
metadata: {name: burst-$i, namespace: default, labels: {grafana_dashboard_file: "1"}}
data: {burst-$i.json: '{"uid": "burst-$i", "title": "Burst $i", "schemaVersion": 41}'}
EOF
  done
} | kubectl apply -f - >/dev/null
eventually "dashboards of a burst" api /api/dashboards/uid/burst-30
sleep 2
eventually "one reload for the burst" published dashboard-files 2

kubectl delete configmap one manifests >/dev/null
eventually "dashboard is deleted" absent /api/dashboards/uid/one
eventually "folder is deleted" absent "$folder"

kubectl delete secret git-sync >/dev/null
eventually "Git Sync repository is deleted" absent "$gitsync/repositories/e2e"
eventually "Git Sync connection is deleted" absent "$gitsync/connections/e2e"

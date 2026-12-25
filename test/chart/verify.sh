#!/usr/bin/env bash
# Static checks that `helm lint` cannot do. Run from the repository root.
set -euo pipefail

render() {
  helm template pg-doorman chart --namespace cnpg-system --kube-version 1.36.0 "$@"
}

# Role rules as sorted JSON: rule order and formatting do not matter.
rbac() {
  yq -o=json -I=0 'select(.kind == "ClusterRole" or .kind == "Role") | {"kind": .kind, "name": .metadata.name, "rules": .rules}' \
    | jq -S 'walk(if type == "array" then sort else . end)' | jq -s 'sort_by(.kind, .name)'
}

pod_template() {
  yq -o=json 'select(.kind == "Deployment") | .spec.template'
}

manifest_rbac=$(kubectl kustomize kubernetes | rbac)
chart_rbac=$(render | rbac)
if [[ $(jq length <<<"$manifest_rbac") -ne 2 ]]; then
  echo "expected a ClusterRole and a Role in the manifests" >&2
  exit 1
fi
if ! diff -u --label kubernetes/ --label chart/ <(echo "$manifest_rbac") <(echo "$chart_rbac"); then
  echo "chart RBAC differs from the kustomize manifests" >&2
  exit 1
fi

if diff -q <(render --set sidecarImage.tag=a | pod_template) <(render --set sidecarImage.tag=b | pod_template) >/dev/null; then
  echo "a sidecarImage.tag change must change the plugin pod template" >&2
  exit 1
fi

echo "chart checks passed"

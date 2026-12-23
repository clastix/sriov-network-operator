#!/bin/bash
# Set the release version and pin the image tags in the chart directory given as argument.
set -euo pipefail

CHART=${1:?chart directory is required}
: "${YQ:?}" "${VERSION:?}" "${CONTAINER_REPOSITORY:?}"
HELM_VALUES=${CHART}/values.yaml
HELM_CHART=${CHART}/Chart.yaml

# GITHUB_TOKEN is optional: these repositories are public, a token only raises the API rate limit.
AUTH=()
if [ -n "${GITHUB_TOKEN:-}" ]; then
    AUTH=(--header "Authorization: Bearer ${GITHUB_TOKEN}")
fi

get_latest_github_tag() {
    local owner="$1" repo="$2"
    if ! curl -fsSL "${AUTH[@]}" "https://api.github.com/repos/$owner/$repo/tags" | jq -er '.[0].name'; then
        echo "ERROR: cannot read the latest tag of $owner/$repo" >&2
        return 1
    fi
}

IB_SRIOV_CNI_TAG=$(get_latest_github_tag k8snetworkplumbingwg ib-sriov-cni)
SRIOV_CNI_TAG=$(get_latest_github_tag k8snetworkplumbingwg sriov-cni)
OVS_CNI_TAG=$(get_latest_github_tag k8snetworkplumbingwg ovs-cni)
RDMA_CNI_TAG=$(get_latest_github_tag k8snetworkplumbingwg rdma-cni)
NETWORK_RESOURCE_INJECTOR_TAG=$(get_latest_github_tag k8snetworkplumbingwg network-resources-injector)
SRIOV_DEVICE_PLUGIN_TAG=$(get_latest_github_tag k8snetworkplumbingwg sriov-network-device-plugin)
# dra-driver-sriov has no releases: its images are tagged with the short commit. Use the commit pinned in go.mod,
# which is also the source of the DRA CRDs shipped in the chart.
SRIOV_DRA_DRIVER_TAG=$(go list -m -f '{{.Version}}' github.com/k8snetworkplumbingwg/dra-driver-sriov | sed -E 's/.*-([0-9a-f]{7})[0-9a-f]{5}$/\1/')
METRICS_EXPORTER_TAG=$(get_latest_github_tag k8snetworkplumbingwg sriov-network-metrics-exporter)

# images built from this repository:
$YQ -i ".images.operator = \"${CONTAINER_REPOSITORY}:${VERSION}\"" "${HELM_VALUES}"
$YQ -i ".images.sriovConfigDaemon = \"${CONTAINER_REPOSITORY}-config-daemon:${VERSION}\"" "${HELM_VALUES}"
$YQ -i ".images.webhook = \"${CONTAINER_REPOSITORY}-webhook:${VERSION}\"" "${HELM_VALUES}"

# other images that sriov-network-operator uses:
$YQ -i ".images.sriovCni = \"ghcr.io/k8snetworkplumbingwg/sriov-cni:${SRIOV_CNI_TAG}\"" "${HELM_VALUES}"
$YQ -i ".images.ibSriovCni = \"ghcr.io/k8snetworkplumbingwg/ib-sriov-cni:${IB_SRIOV_CNI_TAG}\"" "${HELM_VALUES}"
$YQ -i ".images.ovsCni = \"ghcr.io/k8snetworkplumbingwg/ovs-cni-plugin:${OVS_CNI_TAG}\"" "${HELM_VALUES}"
$YQ -i ".images.rdmaCni = \"ghcr.io/k8snetworkplumbingwg/rdma-cni:${RDMA_CNI_TAG}\"" "${HELM_VALUES}"
$YQ -i ".images.sriovDevicePlugin = \"ghcr.io/k8snetworkplumbingwg/sriov-network-device-plugin:${SRIOV_DEVICE_PLUGIN_TAG}\"" "${HELM_VALUES}"
$YQ -i ".images.sriovDraDriver = \"ghcr.io/k8snetworkplumbingwg/dra-driver-sriov:${SRIOV_DRA_DRIVER_TAG}\"" "${HELM_VALUES}"
$YQ -i ".images.resourcesInjector = \"ghcr.io/k8snetworkplumbingwg/network-resources-injector:${NETWORK_RESOURCE_INJECTOR_TAG}\"" "${HELM_VALUES}"
$YQ -i ".images.metricsExporter = \"ghcr.io/k8snetworkplumbingwg/sriov-network-metrics-exporter:${METRICS_EXPORTER_TAG}\"" "${HELM_VALUES}"

# patch Chart.yaml in-place
$YQ -i ".version = \"${VERSION#"v"}\"" "${HELM_CHART}"
$YQ -i ".appVersion = \"${VERSION}\"" "${HELM_CHART}"

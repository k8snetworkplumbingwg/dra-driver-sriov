# DRA Driver for SR-IOV Helm Chart

DRA Driver for SR-IOV Helm Chart provides an easy way to install, configure and manage
the lifecycle of the Dynamic Resource Allocation (DRA) driver for SR-IOV devices.

## DRA Driver for SR-IOV

The DRA Driver for SR-IOV leverages [Kubernetes Dynamic Resource Allocation (DRA)](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/) 
to manage and allocate SR-IOV Virtual Functions (VFs) to Kubernetes pods.

DRA Driver for SR-IOV features:
- Discovers SR-IOV devices on cluster nodes
- Allocates SR-IOV VFs dynamically to pods using DRA
- Integrates with NRI (Node Resource Interface) for container configuration
- Supports device selection based on resource claims
- Provides fine-grained control over SR-IOV resource allocation

## QuickStart

### Prerequisites

- Kubernetes v1.34+ (with DRA feature enabled)
- Helm v3
- SR-IOV capable hardware on worker nodes
- NRI enabled on the container runtime

### Install Helm

Helm provides an install script to copy helm binary to your system:
```bash
curl -fsSL -o get_helm.sh https://raw.githubusercontent.com/helm/helm/master/scripts/get-helm-3
chmod 500 get_helm.sh
./get_helm.sh
```

For additional information and methods for installing Helm, refer to the official [helm website](https://helm.sh/)

### Deploy DRA Driver for SR-IOV

#### Deploy from OCI repo

Install the latest stable release (recommended for production):
```bash
helm install -n dra-driver-sriov --create-namespace dra-driver-sriov oci://ghcr.io/k8snetworkplumbingwg/dra-driver-sriov-chart
```

Install a specific stable version:
```bash
helm install -n dra-driver-sriov --create-namespace --version 1.0.0 dra-driver-sriov oci://ghcr.io/k8snetworkplumbingwg/dra-driver-sriov-chart
```

Install the latest from main branch (for testing):
```bash
helm install -n dra-driver-sriov --create-namespace --version 0.0.0-latest dra-driver-sriov oci://ghcr.io/k8snetworkplumbingwg/dra-driver-sriov-chart
```

Install a specific commit from main branch:
```bash
helm install -n dra-driver-sriov --create-namespace --version 0.0.0-a1b2c3d dra-driver-sriov oci://ghcr.io/k8snetworkplumbingwg/dra-driver-sriov-chart
```

#### Deploy from project sources

```bash
# Clone project
git clone https://github.com/k8snetworkplumbingwg/dra-driver-sriov.git
cd dra-driver-sriov

# Install Driver
helm install -n dra-driver-sriov --create-namespace --wait dra-driver-sriov ./deployments/helm/dra-driver-sriov

# View deployed resources
kubectl -n dra-driver-sriov get pods
```

In the case that [Pod Security Admission](https://kubernetes.io/docs/concepts/security/pod-security-admission/) is enabled, the driver namespace will require a security level of 'privileged'
```bash
kubectl label ns dra-driver-sriov pod-security.kubernetes.io/enforce=privileged
```

### Chart Versioning

The Helm chart follows this versioning scheme:

| Chart Version | Container Image Tag | Use Case |
|---------------|-------------------|----------|
| `1.0.0`, `1.1.0`, etc. | `v1.0.0`, `v1.1.0` | Stable releases (production) |
| `0.0.0-latest` | `latest` | Latest from main branch (testing) |
| `0.0.0-a1b2c3d` | `a1b2c3d` | Specific commit from main (reproducible testing) |

### Uninstall

```bash
helm uninstall -n dra-driver-sriov dra-driver-sriov
```

## Chart Parameters

In order to tailor the deployment of the DRA driver to your cluster needs,
the following chart parameters are available.

### Global Parameters

| Name | Type | Default | Description |
| ---- | ---- | ------- | ----------- |
| `nameOverride` | string | `""` | Override the name of the chart |
| `fullnameOverride` | string | `""` | Override the full name of the chart |
| `namespaceOverride` | string | `""` | Override the namespace where resources are deployed |
| `selectorLabelsOverride` | object | `{}` | Override selector labels |
| `allowDefaultNamespace` | bool | `false` | Allow deployment in the default namespace |
| `imagePullSecrets` | list | `[]` | Image pull secrets for private registries |

### Image Parameters

| Name | Type | Default | Description |
| ---- | ---- | ------- | ----------- |
| `image.repository` | string | `ghcr.io/k8snetworkplumbingwg/dra-driver-sriov` | Container image repository |
| `image.pullPolicy` | string | `Always` | Image pull policy |
| `image.tag` | string | `""` | Image tag (defaults to chart appVersion) |

### Service Account Parameters

| Name | Type | Default | Description |
| ---- | ---- | ------- | ----------- |
| `serviceAccount.create` | bool | `true` | Create a service account |
| `serviceAccount.annotations` | object | `{}` | Annotations for the service account |
| `serviceAccount.name` | string | `""` | Name of the service account (auto-generated if empty) |

### Kubelet Plugin Parameters

The kubelet plugin runs as a DaemonSet on all nodes where SR-IOV devices should be managed. This component handles both the controller logic and the node-level device management.

| Name | Type | Default | Description |
| ---- | ---- | ------- | ----------- |
| `kubeletPlugin.priorityClassName` | string | `system-node-critical` | Priority class for the plugin |
| `kubeletPlugin.updateStrategy.type` | string | `RollingUpdate` | Update strategy for the DaemonSet |
| `kubeletPlugin.podAnnotations` | object | `{}` | Annotations for plugin pods |
| `kubeletPlugin.podSecurityContext` | object | `{}` | Security context for plugin pods |
| `kubeletPlugin.nodeSelector` | object | `{}` | Node selector for plugin placement |
| `kubeletPlugin.tolerations` | list | `[]` | Tolerations for plugin pods |
| `kubeletPlugin.affinity` | object | `{}` | Affinity rules for plugin |
| `kubeletPlugin.kubeletRegistrarDirectoryPath` | string | `/var/lib/kubelet/plugins_registry` | Path to kubelet plugin registration directory |
| `kubeletPlugin.kubeletPluginsDirectoryPath` | string | `/var/lib/kubelet/plugins` | Path to kubelet plugins directory |
| `kubeletPlugin.nriPluginName` | string | `dra-driver-sriov` | Name of the NRI plugin |
| `kubeletPlugin.nriPluginIndex` | int | `42` | Index of the NRI plugin (determines execution order) |
| `kubeletPlugin.defaultInterfacePrefix` | string | `vfnet` | Default prefix for network interface names |
| `kubeletPlugin.configurationMode` | string | `STANDALONE` | Driver networking mode. Supported values: `STANDALONE` (default, with NRI-based interface management) and `MULTUS` (delegates network attachment to Multus). |
| `kubeletPlugin.metrics.enabled` | bool | `false` | Enable the controller-runtime Prometheus metrics endpoint |
| `kubeletPlugin.metrics.port` | int | `8080` | Host-network port for the metrics endpoint when enabled |
| `kubeletPlugin.containers.init.securityContext` | object | `{}` | Security context for init container |
| `kubeletPlugin.containers.init.resources` | object | `{}` | Resource requests/limits for init container |
| `kubeletPlugin.containers.plugin.securityContext` | object | `{"privileged":true}` | Security context for plugin container (requires privileged) |
| `kubeletPlugin.containers.plugin.resources` | object | `{}` | Resource requests/limits for plugin container |
| `kubeletPlugin.containers.plugin.healthcheckPort` | int | `-1` | Negative disables health checks. Zero opens a random host port without probes. A positive port enables gRPC health and probes. |

Limitation for `MULTUS` mode: The runtime DRA device metadata update path is not active, so KEP-5304 DRA device metadata via CDI-mounted files is not supported in this mode.

### Upgrading the prepared-claim store

The driver keeps prepared claims in `prepared-state.db` in the existing
host-mounted plugin directory. Remove any explicit `--use-bbolt` argument from
custom manifests. Also remove `--prepare-status-timeout` before upgrading.
The plugin rejects this flag at startup and ignores `PREPARE_STATUS_TIMEOUT`.
Status updates now run asynchronously from a durable queue.

Stop the previous driver on each node before the replacement
starts. Keep the same node name and networking mode during the upgrade.

On first startup the driver verifies the legacy `checkpoint.json` checksum
and imports its claims into a temporary database. It checks the live claim,
PCI addresses, configuration and VF bindings. In STANDALONE mode it also needs
a matching NRI sandbox and libcni cache entry for each VF, including a usable
cached result. Migration and interrupted ADD recovery require CNI CHECK to
succeed for CNI versions 0.4.0 and later. Earlier versions rely on the matching
cache inputs and result. In MULTUS mode Multus continues to own its attachments.
The driver publishes the validated database, syncs the
directory and then removes the checkpoint. Later restarts open bbolt directly.

The chart leaves the health service and all three probes disabled by default.
An upgrade with `--reuse-values` retains a previous `-1` setting. Without a
readiness probe the rollout can advance before recovery finishes. To gate the
rollout, add `--set kubeletPlugin.containers.plugin.healthcheckPort=51516`
to the Helm command after confirming that TCP port is available on every node
and may be exposed on all host interfaces.

When enabled, readiness waits for startup claim recovery, a readable claims bucket and,
in standalone mode, NRI synchronization. The probe uses a read-only transaction.
Prepare and standalone attachment requests verify that the store can commit
before making host changes. Teardown and status publication can continue during
recovery. If a stored claim was deleted or replaced under the same name,
readiness can succeed while the driver waits for kubelet to unprepare the
original UID. Its VFs remain reserved until then. Other recovery failures
retry after 3 seconds, doubling the delay up to one minute. Recovery logs
include the claim UID, error and next retry delay.
The Helm startup probe allows up to ten minutes for initialization.

#### Diagnose a failed migration

Migration is all-or-nothing **per node**. If one claim fails validation, the
plugin exits before serving kubelet requests. Kubernetes retries startup, but a
persistent mismatch can keep the plugin in `CrashLoopBackOff`. Other claims on
that node cannot be prepared or released through the failed plugin.

Identify the failing node and read the previous plugin container's startup log.
Set `NS` to the release namespace and `PLUGIN_POD` to the failing DaemonSet Pod.

```sh
kubectl -n "$NS" get pods -l app.kubernetes.io/component=kubeletplugin -o wide
kubectl -n "$NS" logs "$PLUGIN_POD" -c plugin --previous
```

For a claim error, use the logged namespace/name, claim UID, Pod UID and PCI
addresses to compare the checkpoint with live state. A claim can have several
VFs. The address list belongs to the whole claim. Check the specific VF named
in the underlying error first. File-level failures may have no claim identity.

```sh
kubectl -n "$CLAIM_NS" get resourceclaim "$CLAIM_NAME" -o yaml
kubectl -n "$CLAIM_NS" get pods -o custom-columns=NAME:.metadata.name,UID:.metadata.uid,NODE:.spec.nodeName
# On the affected host, use a PCI address from the error.
lspci -nnk -s "$PCI"
```

Check the host plugin directory on **each node affected by the rollout**.
The default is `/var/lib/kubelet/plugins/sriovnetwork.k8snetworkplumbingwg.io/`.
Confirm the mount and configured kubelet path before interpreting missing files.

- **Only `checkpoint.json`** — the legacy checkpoint remains authoritative.
  A leftover `prepared-state.db.staging` is unpublished. The next import
  rebuilds it from the checkpoint. Never promote it manually.
- **Both `checkpoint.json` and `prepared-state.db`** — a rename may already
  have completed. Keep both files and retry the new driver. It validates the
  database and compares the recorded source digest before removing the
  checkpoint. If the digest is missing or differs, stop the rollout and establish
  which node and upgrade produced each file before attempting recovery.
- **Only `prepared-state.db`** — use the bbolt-aware driver for recovery.
  A failed readiness check alone does not mean the migration failed.
- **Neither file** — the plugin checks CDI files, libcni cache and kubelet
  PodResources before creating an empty database. Restore access to those
  sources. If they indicate existing ownership, locate the original mount
  or recover verified state for this node before retrying.

#### Resolve persistent startup errors

Cordon the affected node while investigating. Keep existing state files intact.
Avoid manually rebinding VFs, editing the checkpoint or clearing CNI caches to
force startup. After fixing the cause, let Kubernetes retry and verify readiness.

- **API errors or timeouts.** Restore API connectivity and the service
  account's access to ResourceClaims and NetworkAttachmentDefinitions (NADs).
  If checkpoint migration fails because a claim is missing, its UID changed
  or its Pod reservation differs, confirm the original workload's identity.
  A recreated claim with the same name cannot stand in for the original.
  Use the pre-cutover procedure below for cleanup.
- **Interrupted prepare after a NAD or policy change.** The driver checks
  the live configuration against the saved reservation on each retry.
  Restore the original configuration to resume preparation. To use the new
  configuration, recreate the affected Pod so kubelet can release the old
  reservation and start a new preparation.
- **Pending cleanup or changed allocation during migration.** Let the previous driver finish
  pending teardown before upgrading. Compare the live allocation, VF
  configuration, NAD and policy attributes with the original deployment.
  Restore the intended configuration if it drifted. If the change was
  intentional, release the affected workload under the previous driver first.
- **Missing VF, unexpected binding or missing CDI identity.** Check the node,
  PCI address, PF/VF provisioning and observed driver against the logged
  original and requested drivers. Restore the original node configuration.
  If ownership or the original binding remains uncertain, keep the node
  cordoned and reconcile with the previous driver or the node administrator.
- **STANDALONE sandbox, CNI cache or CHECK failure.** Verify NRI registration,
  the live sandbox and network namespace, the host libcni cache mount and
  the installed CNI plugins. Restore access and retry. If the sandbox or
  cached result is gone, use the previous driver for controlled workload
  cleanup. Do not run ADD again to reconstruct the cache.
- **MULTUS device-info failure.** Check the shared device-info mount,
  resource name, device ID and PCI address. Restore the correct mount or
  release the workload with the previous driver if the mapping is stale.
- **Malformed checkpoint, checksum failure or conflicting VF owners.**
  Preserve the source and compare it with a known-good copy from the same
  node and the live inventory. If ownership cannot be verified, keep the
  node isolated for manual reconciliation. A corrupt checkpoint may also
  prevent the legacy driver from starting.
- **Storage or locking errors.** Verify that only one driver instance runs
  on the node. Check permissions, free space, mount health and write access.
  After a sync or rename error, recheck both filenames before choosing the
  recovery path. Preserve corrupt or unsupported databases for investigation.

#### Roll back before cutover

Use this procedure only on nodes with a valid legacy checkpoint and **no
installed `prepared-state.db`**. A staging file alone does not indicate cutover.

1. Stop the upgrade rollout and any automation that would immediately reapply
   it. Record the previous image, chart revision, values and affected nodes.
   Confirm that the new plugin has stopped on a node before the old one starts.
2. Preserve a copy of the checkpoint while the plugin is stopped. Restore the
   previous driver with the original state mount, node name and network mode.
   A Helm rollback affects the whole release. Use it only after checking every
   target node. For a mixed rollout, keep migrated nodes on the new driver
   and isolate the rollback to unmigrated nodes, or complete the post-cutover
   drain below before reverting the release.

   ```sh
   helm history "$RELEASE" -n "$NS"
   helm rollback "$RELEASE" "$PREVIOUS_REVISION" -n "$NS" --wait --timeout 10m
   ```

3. Verify that the legacy plugin registers with kubelet and reads the original
   checkpoint. If the failing workload must be removed, evict it through the
   normal workload procedure. Wait for kubelet to unprepare the claim and
   confirm that the legacy checkpoint no longer lists it. If cleanup cannot
   complete, keep the node cordoned and investigate the remaining owner.
4. Retry the upgrade after resolving the mismatch. Confirm the plugin becomes
   Ready, the database exists, the checkpoint is gone and surviving workloads
   retain their interfaces. Uncordon the node when safe.

#### Roll back after cutover

The checkpoint-only driver cannot see bbolt reservations. There is no
automatic conversion back to JSON.

1. On each migrated node, drain SR-IOV workloads with the new driver running
   and wait for kubelet to unprepare all claims.
2. Stop the new driver and keep it stopped. Inspect `prepared-state.db`
   read-only and verify that the `claims` bucket exists and is empty. If any
   reservations remain, restart the new driver to finish cleanup and repeat
   this step.
3. Move the drained `prepared-state.db` to an archive location, leaving the
   active filename absent so a later upgrade can import the legacy checkpoint.
4. Restore the checkpoint-only release after completing these steps on
   every migrated node in the release.

### Logging Parameters

| Name | Type | Default | Description |
| ---- | ---- | ------- | ----------- |
| `logging.level` | int | `3` | Log verbosity level (0-9, higher is more verbose) |
| `logging.format` | string | `text` | Log format (text or json) |
| `logging.alsologtostderr` | bool | `true` | Log to stderr in addition to log files |
| `logging.logFile` | string | `""` | Path to log file (empty means stderr only) |

## Example Configurations

### Minimal Installation

```bash
helm install dra-driver-sriov oci://ghcr.io/k8snetworkplumbingwg/dra-driver-sriov-chart \
  -n dra-driver-sriov --create-namespace
```

### Installation with Custom Node Selection

Deploy the kubelet plugin only on nodes with SR-IOV hardware:

```bash
helm install dra-driver-sriov oci://ghcr.io/k8snetworkplumbingwg/dra-driver-sriov-chart \
  -n dra-driver-sriov --create-namespace \
  --set kubeletPlugin.nodeSelector."feature\.node\.kubernetes\.io/network-sriov\.capable"="true"
```

### Installation with Increased Logging

```bash
helm install dra-driver-sriov oci://ghcr.io/k8snetworkplumbingwg/dra-driver-sriov-chart \
  -n dra-driver-sriov --create-namespace \
  --set logging.level=5 \
  --set logging.format=json
```

### Installation with Resource Limits

```bash
helm install dra-driver-sriov oci://ghcr.io/k8snetworkplumbingwg/dra-driver-sriov-chart \
  -n dra-driver-sriov --create-namespace \
  --set kubeletPlugin.containers.plugin.resources.requests.cpu=100m \
  --set kubeletPlugin.containers.plugin.resources.requests.memory=128Mi \
  --set kubeletPlugin.containers.plugin.resources.limits.cpu=500m \
  --set kubeletPlugin.containers.plugin.resources.limits.memory=512Mi
```

## More Information

For more information about the DRA Driver for SR-IOV, visit:
- [Project Repository](https://github.com/k8snetworkplumbingwg/dra-driver-sriov)
- [Kubernetes DRA Documentation](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/)

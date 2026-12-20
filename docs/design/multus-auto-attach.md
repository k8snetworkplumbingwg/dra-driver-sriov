# Automatic Multus attachment for DRA-allocated VFs

## Summary

In `MULTUS` configuration mode, the driver publishes Multus selections for the VFs it
prepares: a Pod submitted without a `k8s.v1.cni.cncf.io/networks` annotation receives one
selection per eligible VF with a NetworkAttachmentDefinition (NAD) mapping. Multus
resolves the allocated PCI address, SR-IOV CNI configures the interface, and its
IPAM delegates assign the address. The application's
only networking input is its ResourceClaim.

## Motivation

Automatic attachment makes the application user's networking configuration much
simpler: the Pod references just a ResourceClaim. Without it, a Multus user must
hand-write the `k8s.v1.cni.cncf.io/networks` annotation — naming the right NAD for
whatever device the scheduler ends up picking, listing the selections in the order
Multus assigns PCI addresses, and keeping interface names unique — all without
knowing which VF the Pod will actually receive. With automatic attachment the user
submits no annotation at all: the driver writes one selection per eligible, mapped VF, in
the order Multus consumes them, and the existing Multus flow does the rest.

Rail-style workloads (for example llm-d GPU/NIC pairs) want exactly this claim-only
networking: the scheduler picks the rail, the administrator owns the network, and the
user names nothing but the claim. The join between a physical rail and its network
already exists in the SR-IOV ecosystem. The device attribute `k8s.cni.cncf.io/resourceName`
and the NAD annotation `k8s.v1.cni.cncf.io/resourceName` carry the same Multus
resource name. The driver uses that match at prepare time to write the Pod's annotation.

## Modes

| Mode | Behavior |
|---|---|
| `STANDALONE` | NRI handles attachment using the explicit NAD name and namespace in the administrator-owned DeviceClass. VFIO without CNI may omit both. |
| `MULTUS` | The driver publishes selections for eligible VFs with a NAD mapping. Pods without such a mapping can select their networks through the Pod annotation. |

## NAD resolution

Only VFs that carry the Multus identity — both `k8s.cni.cncf.io/resourceName` and
`k8s.cni.cncf.io/deviceID` attributes — participate. Everything else keeps its ordinary
behavior, including networks that do not use a resource name at all.

For a participating VF, the NAD reference is resolved once per preparation, in this order:

1. The administrator-owned DeviceClass `VfConfig`. SR-IOV configuration in claims
   and templates is rejected. In Multus mode, an omitted namespace defaults to the
   claim's namespace; use a protected namespace for authoritative networks.
2. The administrator's device attributes: `sriovnetwork.k8snetworkplumbingwg.io/netAttachDefName`,
   with an optional `netAttachDefNamespace` (defaults to the claim's namespace).

When both are set they must agree. The resolved NAD must exist, must not be deleting,
and must advertise the VF's resource name; otherwise the preparation fails. Userspace-bound
(VFIO) VFs attach like kernel VFs: sriov-cni serves them in DPDK mode, matching the
sriov-network-operator flow for `vfio-pci` devices.

The resolved reference is checkpointed with the prepared device. A retry resolves it by
name, namespace and resource — like Multus at CNI ADD and DEL — so a NAD recreated under
the same identity stays valid, while a deleted or re-annotated NAD fails the retry.

## Pod reconciliation

After every claim of the Pod prepares and the pod-level CDI spec is written, the driver
reconciles the reserved Pod's annotation. The Pod's Multus annotation is the only step
that cannot be rolled back, which is why it is published last.

- **Ordering.** Selections are inserted in the order Multus consumes PCI addresses per
  resource: Pod claim status order, then the extended-resource claim's request mappings
  (multus-cni `pkg/draclient.GetPodResourceMap`). The first selection of a rail receives
  the first PCI address Multus assigns to that rail.
- **Manual entries.** Selections of networks that do not use a resource name (a bond, for
  example) may sit beside the automatic selections. The driver puts automatic selections
  first and preserves the order and contents of those companion entries.
- **No mixing.** A Pod whose annotation already selects a resource-name network that the
  mapping does not publish fails the preparation with an error naming the selection and
  both ways to resolve it. The driver reuses existing selections when they match
  the plan, fills missing selections in allocation order, and rejects existing
  selections that cannot be matched to the plan for their resource.
- **Interface names.** A manual selection can omit its interface name and let
  Multus assign a `netN` name. When an automatically attached VF has no requested
  name, the driver uses `kubeletPlugin.defaultInterfacePrefix`. It produces
  `vfnet1`, `vfnet2`, and so on by default, keeping the two sets of generated
  names distinct. To request a name for a manual selection, use `@ifname` in text
  or `interface` in JSON. Choose explicit names and custom prefixes that keep
  interface names unique across the Pod, including names Multus assigns.
  During reconciliation, the driver rejects a requested `netN` if an unnamed
  selection could receive the same name. This check also runs when the annotation
  already matches. Multus can prepend default networks that shift the positions
  of unnamed selections.
  Text-annotation names follow the NAD client's DNS-1123 label rules.
- **Device-plugin overlap.** A container requesting the same Multus resource name through
  the device plugin next to a DRA-managed attachment fails the preparation: Multus serves
  device-plugin PCI addresses first, so the two cannot share a resource name.

The patch is guarded by the Pod's resource version and retried against a fresh read on
conflict; concurrent manual edits are preserved.

## Failure and rollback

A prepare, CDI, or Multus reconciliation error rolls back new preparations from
the call. Previously prepared claims must pass configuration-provenance checks
before reuse. Rejected cached records remain available for cleanup and are excluded
from Pod CDI and new attachments; they are not rolled back as new preparations.
Configuration rejection is reported per claim. Multus publication waits for all
batch claims to succeed. If publication fails, shared Pod CDI is restored using
only the verified devices retained from earlier preparations.
If the API server commits the annotation patch and the response is lost, the
selection can remain on the Pod. Selections published by an earlier prepare
also remain after rollback. Unprepare removes the claim's CDI spec and device-info.
If a previous claim still holds a VF, prepare returns an error so the kubelet can
retry after cleanup. After releasing VFs, rollback and unprepare clear their
applied status and retry conflicts within the cleanup timeout. Ordinary unprepare
skips the status write for a claim that is being deleted. A status update failure
is logged and cleanup continues. The administrator's NAD and its configuration
outlive the workload.

## Observability

The driver writes DP-compatible device-info files (PCI address, RDMA devices when
available) for every prepared VF that carries the Multus identity; Multus copies them
into the Pod's `k8s.v1.cni.cncf.io/network-status`, so each attachment reports its actual
interface, addresses and PCI device. After the batch succeeds, the driver
records the applied `VfConfig` in ResourceClaim status.

## Deployment

Set `kubeletPlugin.configurationMode=MULTUS`. The Helm chart grants the node
driver `get` on NetworkAttachmentDefinitions and `get,patch` on workload Pods
in MULTUS mode. The device-info host path
(`/var/run/k8s.cni.cncf.io/devinfo`) must be writable by the driver and readable by Multus —
the standalone driver chart mounts it; operator-managed installations must add it.

Only trusted administrators should write the authoritative NADs, the `DeviceAttributes`
that publish the network reference, and the DeviceClasses that name one. Claims
select classes and cannot supply SR-IOV configuration.

## Limitations

- Multus v4.3.2 resolves template-backed claims through Pod claim status; directly named
  claims (`resourceClaimName`) need a Multus version that resolves them.
- Same-rail VFs are interchangeable: Multus consumes the next PCI address per resource,
  so an exact request-to-interface identity within one rail is not guaranteed. The
  GPU/NIC-pairs demo uses distinct-rail constraints where identity matters.

## Testing

Unit tests cover the resolution matrix, the per-Pod rules, ordering, interface naming,
rollback and the NAD retry semantics (`pkg/devicestate/state_test.go`,
`pkg/driver/multus_test.go`, `pkg/driver/dra_hook_test.go`). The e2e suite
(`test/e2e/demo_multus_auto_attach_test.go`) exercises single VF, GPU/NIC pairs, Bond CNI
ordering, per-container VFIO mounts, manual same-NAD selections, the mix rejection, and
Whereabouts IPAM with SBR against a virtual cluster.

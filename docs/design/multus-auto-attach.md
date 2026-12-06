# Automatic Multus attachment for DRA-allocated VFs

## Summary

With `--multus-auto-attach` (Helm value `kubeletPlugin.multusAutoAttach`) enabled in
`MULTUS` configuration mode, the driver publishes the Multus selections for the VFs it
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
already exists in the SR-IOV ecosystem: the Multus resource name
(`k8s.v1.cni.cncf.io/resourceName`) published on the device and on the NAD. This feature
uses that join at prepare time to write the Pod's annotation.

## Modes

| Mode | Behavior |
|---|---|
| `STANDALONE` | Unchanged. NRI handles the attach; the NAD for the sriov-cni configuration comes from the `VfConfig` or, when it names none, from the administrator's device attributes. |
| `MULTUS`, flag off | Unchanged. The driver stays out of the network path: the user configures the Pod's networks annotation and Multus attaches the allocated VF through its resource-name attribute. |
| `MULTUS`, flag on | Automatic attachment, below. |

The flag is validated at startup: `multus-auto-attach requires MULTUS configuration mode`.

## NAD resolution

Only VFs that carry the Multus identity — both `k8s.cni.cncf.io/resourceName` and
`k8s.cni.cncf.io/deviceID` attributes — participate. Everything else keeps its ordinary
behavior, including networks that do not use a resource name at all.

For a participating VF, the NAD reference is resolved once per preparation, in this order:

1. The merged `VfConfig` (DeviceClass or claim). A claim may repeat the class-selected
   NAD or name one when the class names none, but must not redirect it; the namespace
   defaults to the claim's namespace.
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
  example) may sit beside the automatic selections, which are inserted in front of them.
- **No mixing.** A Pod whose annotation already selects a resource-name network that the
  mapping does not publish fails the preparation with an error naming the selection and
  both ways to resolve it. The driver reuses existing selections when they match
  the plan, fills missing selections in allocation order, and rejects existing
  selections that cannot be matched to the plan for their resource.
- **Interface names.** Requested names must be unique across the Pod and must not collide
  with the implicit names Multus gives untouched entries. Unnamed selections get stable
  `net1`, `net2`, ... names in insertion order. Text-annotation names follow the NAD
  client's DNS-1123 label rules, enforced by its own parser.
- **Device-plugin overlap.** A container requesting the same Multus resource name through
  the device plugin next to a DRA-managed attachment fails the preparation: Multus serves
  device-plugin PCI addresses first, so the two cannot share a resource name.

The patch is guarded by the Pod's resource version and retried against a fresh read on
conflict; concurrent manual edits are preserved.

## Failure and rollback

A claim, CDI, or Multus reconciliation error fails the call and triggers rollback
for every claim in the batch, including claims prepared by an earlier call.
If the API server commits the annotation patch and the response is lost, the
selection can remain on the Pod. Selections published by an earlier prepare
also remain after rollback. Unprepare removes the claim's CDI spec and
device-info. The administrator's NAD and its configuration outlive the workload.

## Observability

The driver writes DP-compatible device-info files (PCI address, RDMA devices when
available) for every prepared VF that carries the Multus identity; Multus copies them
into the Pod's `k8s.v1.cni.cncf.io/network-status`, so each attachment reports its actual
interface, addresses and PCI device. The ResourceClaim status records the applied
`VfConfig`.

## Deployment

`kubeletPlugin.configurationMode=MULTUS` with `kubeletPlugin.multusAutoAttach=true`. The
Helm chart grants the node driver `get` on NetworkAttachmentDefinitions and, only when
automatic attachment is enabled, `get,patch` on workload Pods. The device-info host path
(`/var/run/k8s.cni.cncf.io/devinfo`) must be writable by the driver and readable by Multus —
the standalone driver chart mounts it; operator-managed installations must add it.

Only trusted administrators should write the authoritative NADs, the `DeviceAttributes`
that publish the network reference, and the DeviceClasses that name one. A claim cannot
redirect a class-selected network.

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

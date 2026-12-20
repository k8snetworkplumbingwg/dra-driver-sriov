# Automatic Multus attachment for a single VF

The Pod in `dra-multus-poc` receives its allocated VF on the existing
`dra-multus-fabric/single-network` NAD.
The NAD annotation `k8s.v1.cni.cncf.io/resourceName` and VF attribute
`k8s.cni.cncf.io/resourceName` both identify `example.com/single`. Multus
uses the VF's `k8s.cni.cncf.io/deviceID` to pass its PCI address to SR-IOV CNI.
The Pod references a ResourceClaimTemplate and receives an address in `10.30.0.0/24`.

Set `kubeletPlugin.configurationMode=MULTUS`.
Use Multus with DRA resource lookup.
Check support for directly named claims in your deployed Multus version.

Administrators can select a NAD in a DeviceClass's `VfConfig` or publish
`netAttachDefName` and optionally `netAttachDefNamespace` as device attributes.
When both sources select a NAD, they must agree. Interface names and explicit NAD
references belong in administrator-owned DeviceClasses; same-driver configuration
in claims or templates is rejected. In Multus mode, an omitted NAD namespace
defaults to the claim's namespace; use a protected namespace for trusted networks.
In MULTUS mode, the driver attaches VFs that carry the Multus identity and have
a NAD mapping.
A prepare retry resolves the checkpointed NAD by name, namespace and resource,
like Multus resolves selections at CNI ADD and DEL: a NAD recreated under the
same identity keeps the selection valid, and a deleted or re-annotated NAD
fails the retry.
Keep the authoritative NAD and DeviceAttributes writable only by trusted administrators.
With Multus namespace isolation enabled, include `dra-multus-fabric` in
`globalNamespaces` to make that network namespace available to all workloads.
A Pod in namespace B referencing an authorized NAD in A selects `A/name`.
Multus enforces namespace isolation at attachment.

Unmapped VFs retain their ordinary behavior, and the two allocation styles are
never mixed on one Pod: a Pod whose annotation already selects a resource-name
network that the mapping does not publish fails the prepare with an error
naming the selection and both ways to resolve it, so the user and the
administrator cannot both drive the same Pod. The driver reuses matching
selections on retries and adds any missing selections in allocation order.
Companion networks without a resource name, such as a bond, can sit beside
automatic selections. Omit the companion's interface name to let Multus assign
a `netN` name. The driver uses `vfnetN` by default for automatic VF selections,
so the generated names are distinct. To request a specific companion interface
name, use `@ifname` in text or `interface` in JSON. Text selections follow the
NAD client's DNS-1123 label rules.
Multus consumes PCI IDs in resource order when several VFs share a rail.
If a Pod uses both a device-plugin VF and an automatically attached DRA VF, give
them different Multus resource names. Prepare rejects a shared name because Multus
assigns device-plugin PCI addresses first. DRA-backed extended requests can share
the resource name with template-backed claims.
The original NAD supplies the CNI chain and IPAM configuration. For a multi-node
fabric, configure a cluster-wide IPAM backend such as Whereabouts for each rail.

If the driver watches a namespace other than `dra-driver-sriov`, set the
`SriovResourcePolicy` and `DeviceAttributes` namespaces to that namespace.
The cleanup command deletes `dra-multus-poc` and `dra-multus-fabric` and all
their contents. Use both namespaces exclusively for the demo.

```bash
kubectl apply -f demo/multus-auto-attach/single-vf.yaml
kubectl -n dra-multus-poc rollout status deployment/workload1
kubectl -n dra-multus-poc exec deployment/workload1 -- ip -br addr
kubectl delete -f demo/multus-auto-attach/single-vf.yaml
```

Run the Go E2E case against the configured cluster:

```bash
go test -tags=e2e ./test/e2e -ginkgo.focus='Multus automatic attachment.*single VF'
```

For multiple VFs, omit `VfConfig.ifName` to use the driver prefix
(`vfnet1`, `vfnet2`, and so on by default), or provide a different name per
request through separate administrator-owned classes. See the [GPU/NIC pairs example](../multus-auto-attach-gpu-nic-pairs/README.md)
for a NAD reference supplied by device attributes. See the [Bond CNI example](../multus-auto-attach-bond/README.md)
for a network that depends on the VFs being attached first. See the
[per-container example](../multus-auto-attach-per-container/README.md) for two claims
from one template, one per container, with each container's VFIO mounts.

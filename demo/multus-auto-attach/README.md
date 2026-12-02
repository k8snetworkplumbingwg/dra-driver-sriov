# Automatic Multus attachment for a single VF

The Pod in `dra-multus-poc` receives its allocated VF on the existing
`dra-multus-fabric/single-network` NAD.
The NAD annotation `k8s.v1.cni.cncf.io/resourceName` and VF attribute
`k8s.cni.cncf.io/resourceName` both identify `example.com/single`. Multus
uses the VF's `k8s.cni.cncf.io/deviceID` to pass its PCI address to SR-IOV CNI.
The Pod references a ResourceClaimTemplate and receives an address in `10.30.0.0/24`.

Enable `kubeletPlugin.configurationMode=MULTUS` and `kubeletPlugin.multusAutoAttach=true`.
Use Multus with DRA resource lookup and a fresh Pod read during CNI ADD.
Thin Multus v4.3.2 reads the Pod live and resolves template-backed claims through
Pod claim status. Thick v4.3.2 reads its informer cache and can miss a prepare-time patch.
Use a thick build with the [live Pod read](https://github.com/k8snetworkplumbingwg/multus-cni/pull/1572) for this flow.
Check support for directly named claims in your deployed Multus version.

The administrator can select a NAD in a DeviceClass's `VfConfig` or publish
both `netAttachDefName` and `netAttachDefNamespace` as driver device attributes.
If both sources are present they must agree. A DeviceClass can set
`requireAutoAttach: true` to fail preparation when a mapping is missing.
Keep the authoritative NAD and DeviceAttributes writable only by trusted administrators.
With Multus namespace isolation enabled, include `dra-multus-fabric` in
`globalNamespaces` to make that network namespace available to all workloads.
A Pod in namespace B referencing an authorized NAD in A selects `A/name`.
Multus enforces namespace isolation at attachment. ResourceClaim configuration can
request interface names. Only the administrator can set the automatic network reference.

Unmapped VFs retain their ordinary behavior. With a mapped VF, a matching
manual selection is counted once. If that selection omits the interface and the VF
requests one, the driver records the requested name when Multus would assign a different one.
A required attachment must use its configured NAD.
Multus consumes PCI IDs in resource order when several VFs share a rail.
The original NAD supplies the CNI chain and IPAM configuration. For a multi-node
fabric, configure a cluster-wide IPAM backend such as Whereabouts for each rail.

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

For multiple VFs, omit `VfConfig.ifName` so the driver assigns distinct names, or
provide a different name per request. See the [GPU/NIC pairs example](../multus-auto-attach-gpu-nic-pairs/README.md)
for a NAD reference supplied by device attributes. See the [Bond CNI example](../multus-auto-attach-bond/README.md)
for a network that depends on the VFs being attached first.

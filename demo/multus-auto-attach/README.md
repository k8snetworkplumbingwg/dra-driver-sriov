# Automatic Multus attachment for a single VF

The driver reads the allocated VF's network template, creates a Pod-owned NAD
with the VF's `deviceID`, and adds the NAD to the Pod's Multus network selection.
The submitted workload uses a DeviceClass's `VfConfig.netAttachDefName` and has
no Multus network annotation. The secondary interface gets a host-local address
in `10.30.0.0/24`.

Enable `kubeletPlugin.configurationMode=MULTUS` and
`kubeletPlugin.multusAutoAttach=true` in the driver's Helm values. Thick Multus
must support live reads on ADD to observe the patched annotation and new
NADs. Automatic attachment templates must omit the Multus `resourceName`
annotation. Manually selected SR-IOV NADs use it to identify the DRA resource.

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

For multiple VFs, omit `VfConfig.ifName` so Multus assigns distinct names, or
provide a different name per request. See the [GPU/NIC pairs example](../multus-auto-attach-gpu-nic-pairs/README.md)
for a NAD reference supplied by device attributes. See the [Bond CNI example](../multus-auto-attach-bond/README.md)
for a network that depends on the VFs being attached first.

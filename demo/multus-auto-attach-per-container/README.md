# One claim per container with VFIO VFs

Both containers of the Pod reference their own ResourceClaim, generated from
the same `per-container-vf` template. Each claim allocates one VF bound to
`vfio-pci`, and the CDI edits of a claim reach only the containers that
reference it: each container sees its own `SRIOVNETWORK_*_VFIO_DEVICE`
environment variable and `/dev/vfio` device node, and the pod-level
`SRIOVNETWORK_PCI_ADDRESSES` lists both VFs.

The VFIO VFs attach through the `vfio-net` NAD. SR-IOV CNI runs in DPDK mode and
leaves the interfaces outside the Pod network namespace. The Pod's
`k8s.v1.cni.cncf.io/networks` annotation lists the selected NAD, namespace, and
interface name. The `k8s.v1.cni.cncf.io/network-status` annotation reports the
attachment details, including PCI addresses and any reported IPAM addresses.

Use the [automatic attachment setup](../multus-auto-attach/README.md). VFIO
requires the host's IOMMU and `vfio-pci` support; the virtual cluster loads
both during deployment.

```bash
kubectl apply -f demo/multus-auto-attach-per-container/vfio-per-container.yaml
kubectl -n dra-multus-vfio-pair rollout status deployment/vfio-workload
kubectl -n dra-multus-vfio-pair get pod -l app=vfio-workload -o jsonpath='{.items[0].metadata.annotations.k8s\.v1\.cni\.cncf\.io/networks}'
kubectl -n dra-multus-vfio-pair get pod -l app=vfio-workload -o jsonpath='{.items[0].metadata.annotations.k8s\.v1\.cni\.cncf\.io/network-status}'
kubectl -n dra-multus-vfio-pair exec deployment/vfio-workload -c worker-a -- env | grep VFIO_DEVICE
kubectl -n dra-multus-vfio-pair exec deployment/vfio-workload -c worker-b -- env | grep VFIO_DEVICE
kubectl delete -f demo/multus-auto-attach-per-container/vfio-per-container.yaml
```

Run the Go E2E case against the configured cluster:

```bash
go test -tags=e2e ./test/e2e -ginkgo.focus='Multus automatic attachment.*gives each container'
```

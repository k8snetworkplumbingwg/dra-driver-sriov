# Automatic Multus attachment for GPU/NIC pairs

This example requests two fake GPUs and two VFs. Each pair shares a discovered
PCIe root, and the two pairs use distinct roots. Device attributes select a NAD
on each rail. Whereabouts allocates addresses cluster-wide from a separate IP
range for each rail.

Use the [automatic attachment setup](../multus-auto-attach/README.md), install
Whereabouts with Kubernetes IPPool storage, and install the fake GPU driver
with `make install-fake-gpu-driver`. The resource policy
maps the virtual cluster's `eth1` and `eth0` PFs to their networks. Adjust those
names for other nodes. Run one example at a time because the policies can match
the same VFs.

```bash
kubectl apply -f demo/multus-auto-attach-gpu-nic-pairs/gpu-nic-pairs.yaml
kubectl -n dra-multus-gpu-nic-pairs rollout status deployment/workload2
kubectl -n dra-multus-gpu-nic-pairs exec deployment/workload2 -- ip -br addr
kubectl delete -f demo/multus-auto-attach-gpu-nic-pairs/gpu-nic-pairs.yaml
```

Run the Go E2E case against the configured cluster:

```bash
go test -tags=e2e ./test/e2e -ginkgo.focus='Multus automatic attachment.*GPU/NIC pairs'
```

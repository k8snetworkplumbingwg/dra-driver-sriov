# Automatic Multus attachment with Bond CNI

The Deployment requests two SR-IOV VFs. Administrator-owned DeviceClasses assign
`net1` to the primary request and `net2` to the backup request. The claim template
selects those classes without supplying configuration. The Pod template selects
`bonded@bond0` so Bond CNI uses those two VF interfaces as members of `bond0`.

Use the [automatic attachment setup](../multus-auto-attach/README.md) and
install [Bond CNI](https://github.com/k8snetworkplumbingwg/bond-cni) on the
workload nodes. For an amd64 virtual cluster:

```bash
kubectl -n kube-system apply -f https://raw.githubusercontent.com/k8snetworkplumbingwg/bond-cni/709b4a474cc543eba3652da2d0206c35620bd82a/manifests/bond-cni.yaml
kubectl -n kube-system rollout status daemonset/bond-cni
kubectl apply -f demo/multus-auto-attach-bond/bond.yaml
kubectl -n dra-multus-bond rollout status deployment/bond-workload
kubectl -n dra-multus-bond exec deploy/bond-workload -- cat /sys/class/net/bond0/bonding/slaves
kubectl delete -f demo/multus-auto-attach-bond/bond.yaml
```

For an existing installation, suspend replica-restoring automation and scale
`bond-workload` to zero. Wait for its Pods and generated claims to finish cleanup,
then delete the old `bond-vfs` ResourceClaimTemplate before applying this bundle.
Its immutable requests now select the two administrator-owned classes. Remove the
old `auto-attach-bond` DeviceClass only after no workload references it.

The JSON equivalent of `bonded@bond0` is
`[{"name":"bonded","interface":"bond0"}]`. To let Multus pick the bond interface
name, use `bonded` or `[{"name":"bonded"}]` in the Pod template. Multus reports
the assigned name in the Pod's `k8s.v1.cni.cncf.io/network-status` annotation.
Multus generates `netN` names. Automatic VFs without explicit names use the
driver's `vfnetN` default, so the two sets of generated names are distinct.
The example tests attachment order and bond membership. It does not guarantee
the VFs are on different physical ports.

The Go E2E cases exercise both annotation forms, cover a Multus-assigned bond
interface, and check bond membership.

```bash
go test -tags=e2e ./test/e2e -ginkgo.focus='Multus automatic attachment.*inserts both VFs'
```

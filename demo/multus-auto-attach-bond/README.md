# Automatic Multus attachment with Bond CNI

The Deployment requests two SR-IOV VFs and names them `net1` and `net2`. Its
Pod template selects only the `bonded` NAD. DRA inserts both VF selections
before it so Bond CNI can use them as members of `bond0`.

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

The JSON equivalent of `bonded@bond0` is
`[{"name":"bonded","interface":"bond0"}]`. Use either form in the Pod template.
The example tests attachment order and bond membership. It does not guarantee
the VFs are on different physical ports.

The Go E2E cases exercise both annotation forms and check bond membership:

```bash
go test -tags=e2e ./test/e2e -ginkgo.focus='Multus automatic attachment.*inserts both VFs'
```

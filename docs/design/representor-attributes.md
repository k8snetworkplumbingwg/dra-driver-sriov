# Switchdev VF representor attributes

## Summary

For PFs that are in switchdev mode at discovery, up to two attributes are
published on every VF device:

| Attribute | Value |
|---|---|
| `sriovnetwork.k8snetworkplumbingwg.io/representor` | host-side representor netdev name (e.g. `enp3s0f0_0`) |
| `sriovnetwork.k8snetworkplumbingwg.io/physPortName` | kernel `phys_port_name` of the representor (e.g. `pf0vf0`) |

Both are discovery-time topology of the VF. They identify which host netdev
carries the VF's traffic and let tooling (for example tc-flower hardware
offload) locate it. They are reserved against policy overrides. Discovery runs
once at startup, so the attributes reflect the PF's eswitch mode at that time.
A failed representor lookup omits both attributes; an unreadable
`phys_port_name` omits only `physPortName`, so `representor` can be published
alone.

## What the attributes are not

- They are not claim ownership. The values are static per VF: they are the
  same before, during and after a claim, and across claims that reuse the VF.
- They are not an allocation identity or generation. The DRA API exposes the
  claim UID and pod UID, but there is no per-preparation incarnation in device
  attributes or ResourceSlices for an external writer to check.
- `ResourceClaim.status.devices` entries are written best-effort after hardware
  preparation (timeout-bounded, fresh preparations only) and the driver's
  entries are removed best-effort after release (an ordinary unprepare skips
  this while the claim has a deletion timestamp). They can lag or be missing
  and are not a safe ownership check.

## Driver behavior at Unprepare

The driver does not program or flush tc/qdisc state on the host representor.
`devicestate.Manager.Unprepare` removes the device-info files (`MULTUS` mode
only), restores the original PCI driver when the driver was changed, and
deletes the CDI specs. The driver's unprepare hook then does best-effort claim
status removal (an ordinary unprepare skips this while the claim has a
deletion timestamp) and releases its prepared-claim record. Network detach is
performed by the CNI flow
(`StopPodSandbox` in `STANDALONE` mode, Multus in `MULTUS` mode). Any tc rules
previously installed on the representor remain there.

The `kubeletplugin` helper's serialization lock is internal to the helper and
global across all claims and VFs. It serializes the driver's Prepare/Unprepare
callbacks (claims are fetched from the API before the lock is taken), is
released when the RPC returns, and exposes no owner state. It is an in-process
mutex by default; the `serialize.lock` flock is only used when `RollingUpdate`
is configured, which this driver does not enable.

## Consumer contract

A consumer that writes host-side state (tc-flower filters, NAT/address state,
etc.) keyed by these attributes must serialize each write with the driver's
Prepare/Unprepare transition for that VF and verify that the write still
belongs to the current claim. Checking the Kubernetes API is not sufficient:
kubelet unprepares resources before updating pod status, and the claim
controller releases the reservation only after the pod is terminal or gone. A
force-deleted pod is removed from the API immediately while node
teardown/unprepare is still pending, so the reservation can be released and
the VF reallocated before the node has finished unpreparing it.

Until a node-side ownership API exists, the safe patterns are:

- the kubelet plugin is the single writer for the VF's host-side dataplane and
  reconciles any dynamic configuration itself under the same lock as
  Prepare/Unprepare; or
- rules are attached to the VF netdev inside the pod netns (kernel-bound VFs
  only; not VFIO/vhost), where they are torn down when the netdev leaves the
  netns. This does not cover rules installed on the host representor; or
- a node-local external writer shares a per-VF lock with the driver's
  Prepare/Unprepare and reads a node-authoritative owner record (claim UID, pod
  UID and per-preparation incarnation) under that lock. No such public contract
  exists yet.

A driver-side flush of the representor at Unprepare is not enough on its own:
an external writer can still pass its check, race the flush, and land rules
after the next claim has prepared the VF; an unscoped flush can also remove
rules the driver does not own.

The external-consumer / tc-flower offload design is discussed in
[#122](https://github.com/k8snetworkplumbingwg/dra-driver-sriov/issues/122);
the driver-internal prepared-state work (per-preparation incarnation and
per-VF locks, not a public API) is in
[#212](https://github.com/k8snetworkplumbingwg/dra-driver-sriov/pull/212).

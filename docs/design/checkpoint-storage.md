# Use bbolt to recover SR-IOV claims on each node

**Status** — Implemented.

The driver stores one record per ResourceClaim in `prepared-state.db` in the
host-mounted plugin directory. **A virtual function (VF) belongs to its claim
from the first committed reservation until cleanup completes.** A driver crash,
a missing sandbox or a failed status update cannot by itself release the VF.

## Why change the checkpoint?

A driver can exit after rebinding a VF but before reporting success to kubelet.
It can also exit after a CNI plugin moves the interface but before recording
the result. On restart, the driver needs to know who owns the VF, which work
may have run and what information it needs to finish or undo that work.

We considered three ways to persist that information.

- **Atomic JSON file.** A temporary file and rename can publish a complete
  snapshot safely. Each attachment or status change would still serialize and
  replace every claim. The driver would also have to coordinate changes to
  the in-memory snapshot with failed writes.
- **One JSON snapshot in bbolt.** Transactions would protect replacement of
  the snapshot, but each update would still read and rewrite the entire value.
- **One record per claim in bbolt (chosen).** A write transaction can check
  every requested PCI address and reserve all of a claim's VFs together.
  Later updates rewrite only that claim, including its attachments and queued
  status changes. This matches the unit kubelet can retry independently.

The trade-off is an embedded database with one writer and a file format that
older drivers cannot read. [Reservation](../../pkg/preparedstate/prepare.go)
still scans existing claims for PCI conflicts. There is no secondary ownership
index to keep in sync. The decision rests on transaction boundaries and
recovery semantics. We have no benchmark showing that JSON was a bottleneck.

The [legacy codec](../../pkg/types/types.go) verifies a Kubernetes checksum
after decoding and re-encoding the checkpoint. A reader that drops an unknown
field can change those bytes. We retain that dependency for migration and
version the new claim records explicitly. See the related
[CPU driver discussion](https://github.com/kubernetes-sigs/dra-driver-cpu/issues/415)
and the [atomic JSON approach in the example driver](https://github.com/kubernetes-sigs/dra-example-driver/pull/148).

## What a transaction protects

The `claims` bucket maps each claim UID to a [version 1 JSON record](../../pkg/preparedstate/record.go).
It identifies the consuming pod, node, network owner and resolved allocation
fingerprint. It also stores the devices and their original drivers. A fresh
**incarnation** distinguishes two preparations of the same claim UID. A
**revision** distinguishes successive writes within one preparation. Checking
both prevents a delayed completion from updating a newer reservation, even
when its revision number happens to match.

Host operations, CNI calls and Kubernetes API writes happen outside bbolt
transactions. The driver serializes kubelet and NRI work for the same pod
with a shared in-process lock. Across restarts, it relies on the committed
[claim phases](../../pkg/preparedstate/prepare.go).

1. **`preparing`** — Reserve all VFs and save the information needed to
   restore them before changing any binding. A retry can resume preparation
   or begin cleanup of a partially configured claim.
2. **`prepared`** — Commit the verified bindings and device files. Standalone
   mode queues the initial ResourceClaim device status in this transaction.
   Multus mode records `MultusPending` until Pod reconciliation succeeds.
3. **`unpreparing`** — Record teardown intent and supersede queued status
   updates. Keep the reservation while attachments or host cleanup remain.
   Only successful final removal of the record makes the VFs available again.

[Status publication](../../pkg/preparedstate/publication.go) is retryable.
After Multus validates the Pod's selections and applies any required patch,
one transaction clears `MultusPending` and queues status for all newly prepared
claims. If the driver stops before that commit, kubelet's retry reconciles
the Pod again. Startup recovery alone cannot publish the deferred status.
Standalone ADD queues its update when it saves the successful CNI result.
The publisher applies updates in order
and acknowledges the specific generation it sent. A crash after the API write
but before acknowledgement can replay that update.

## Restart and reboot recovery

[Startup](../../pkg/preparedstate/recovery.go) checks database integrity and
rejects records for a different node or network owner. Once each existing
preparation has its own recovery gate, unrelated work can proceed after the
global checks pass. Standalone mode also waits for NRI's sandbox inventory.
The synchronization callback queues orphaned attachments and returns without
waiting for CNI DEL. A background worker processes the latest inventory and
retries unresolved attachments every three seconds. Their VFs stay reserved.
A failed Stop also queues the affected VF for these checks, even if the
runtime never repeats the callback. Synchronization restores failed DELs and
interrupted DELs with lock evidence even when the runtime still lists the
sandbox. If Stop was missed entirely, synchronization also queues eligible
same-boot attachments for listed sandboxes whose saved namespace path is gone.
The worker rechecks the path and host VF under the pod lock before DEL.

If the API returns `NotFound` for a startup claim or its name now identifies
a different UID, recovery stops retrying that reservation. It no longer blocks
rollout readiness. The driver still rejects prepare and NRI ADD for the old
reservation and keeps its VFs reserved until kubelet unprepares it. Other API
errors still block readiness and trigger retries.

[Device recovery](../../pkg/devicestate/recovery.go) checks the live claim,
pod reservation, allocation fingerprint and VF bindings before reuse. On the
same boot, an unexpected binding can indicate another owner. A confirmed
reboot can reset bindings and invalidate VFIO paths, so the driver can restore
expected bindings and rebuild CDI and device-info files before recording the
new boot ID. Recovery rejects a prepared claim with no boot ID.

If a bind is interrupted on an originally unbound VF, teardown unbinds the
VF and clears the temporary driver override before releasing the reservation.

## Standalone CNI recovery

In Multus mode, Multus owns network attachments. The following rules apply
when the driver's NRI hooks invoke CNI directly.

[Before ADD](../../pkg/cni/reserved.go), the driver saves `add-pending` with
the VF, boot ID, sandbox ID, namespace path, interface name, arguments and
exact plugin configuration. Success records `attached`, the result and the
pending network status update together. If ADD returns an error, the driver
attempts DEL to undo partial work.

An interrupted ADD may already have succeeded. On a retry for the same
sandbox, the driver looks for exactly one matching libcni cache entry and a
usable result. It requires CHECK when supported (CNI 0.4.0 and later).
Inconclusive evidence leaves the operation pending instead of repeating ADD.

Before DEL, the driver records `delete-pending`. Success removes the attachment.
A returned error records `delete-failed`, which allows a retry. An interrupted
DEL may still be running, so retries must acquire the same VF lock first.

### Why ADD and DEL share a per-VF lock

The driver can die while its CNI child still has access to the VF. A new
driver can open bbolt and acquire the state-directory lock while that child
is still running. A new DEL could race with a surviving ADD or DEL.

The driver takes a [nonblocking exclusive flock](../../pkg/preparedstate/attachment.go)
on `prepared-state.db.add-<pci-address>.lock` before recording ADD or DEL intent.
It records `DeleteLockBootID` for each DEL attempt and
[passes the descriptor to the plugin](../../pkg/cni/exec.go) through `ExtraFiles`. The driver closes its copy without explicitly unlocking.
A surviving child can therefore keep the lock held after driver death.
The driver keeps and reuses one lock file per distinct VF PCI address so
recovery always checks the same inode.

[Same-boot recovery](../../pkg/nri/reserved.go) probes the existing lock
under the pod lock before recovering a pending ADD or running DEL.
DEL holds the lock through its final database write, including when it
reuses the lock from a failed ADD. Recovery checks the boot of the DEL attempt
separately from the sandbox boot because orphan cleanup can start after a
reboot. A busy or missing lock file blocks a same-boot retry.
The lock covers only processes that retain the
descriptor. A plugin that closes it early or an IPAM child that never inherits
it falls outside that protection. See [Linux flock semantics](https://man7.org/linux/man-pages/man2/flock.2.html).

For **orphan cleanup**, the driver also requires evidence that it can safely
act on the VF.

- On the same boot, `attached`, `delete-failed`, `delete-pending` with
  `DeleteLockBootID` and `add-pending` qualify. The old namespace path must be
  gone and the VF's network interface visible on the host. Userspace-bound
  VFs with no host interface remain reserved.
- After a confirmed reboot, the old process cannot survive. The driver checks
  the host VF and can verify a userspace-bound VF by its expected driver.

In both cases, orphan DEL uses the saved sandbox and configuration with an
empty namespace so a reused path cannot target a different sandbox. Conflicting
CNI cache entries or SR-IOV PCI allocation evidence block cleanup.

The [subprocess tests](../../pkg/nri/reserved_test.go) kill the driver while
a plugin retains the descriptor and exercise replacement, Stop and unprepare.
The [runtime evidence](#runtime-evidence) below comes from source review.
These tests do not reproduce a live containerd or CRI-O restart.

## Migration and rollback

Stop the legacy driver first. It does not participate in the new driver's
exclusive [state-directory lock](../../pkg/preparedstate/backend.go), which
the new driver holds from initialization through shutdown. Keep the node
identity and networking mode unchanged during migration.

1. Strictly decode `checkpoint.json`, verify its legacy checksum and reject
   pending cleanup. A pre-bind snapshot cannot establish completed preparation.
2. [Validate each claim](../../cmd/dra-driver-sriov/migration.go) against the
   live allocation, configuration and bindings. Standalone migration also
   requires a matching NRI sandbox and verified CNI cache evidence for each
   VF. Adopt existing attachments without rerunning ADD. Any failure aborts
   the entire import and leaves the checkpoint in place.
3. Write claims and the source file's SHA-256 digest to
   `prepared-state.db.staging`. Validate and close the staged database, rename
   it to `prepared-state.db`, sync the directory, then reopen and validate it.
   Only then remove the checkpoint and sync the directory again.

The rename publishes the complete import even though staging uses multiple
transactions. Before rename, startup can discard staging and rebuild from
JSON. If both files survive, the driver compares the checkpoint bytes with
the recorded digest before finishing removal. It never imports over the
installed database. A missing or mismatched digest stops startup and
preserves both files, even if the checkpoint is empty.

If neither file exists, the driver checks its CDI files, CNI cache and
kubelet PodResources before creating an empty store. Failed checks or evidence
of existing allocations block initialization. A result filename starting with
the driver network name followed by a hyphen blocks initialization even when
libcni skips the file. For custom network names, identifying the driver still
requires a readable entry with matching VF and pod inputs.

**Rollback requires a drain after cutover.** A checkpoint-only driver can
overlook live bbolt reservations. There is no reverse conversion. Drain and
unprepare all claims with the bbolt-aware driver running. Then stop it and
verify that the `claims` bucket in `prepared-state.db` exists and is empty.
Move the drained database to an archive location on each migrated node before
restoring the checkpoint-only release. Leave the active filename absent so a
later upgrade can import the legacy checkpoint. See the
[Helm upgrade and recovery procedure](../../deployments/helm/dra-driver-sriov/README.md#upgrading-the-prepared-claim-store)
and [migration tests](../../pkg/preparedstate/backend_test.go).

## Runtime evidence

The reviewed runtimes normally try to kill descendants. The following paths
explain why the driver cannot treat a replacement container starting as proof
that every previous CNI process has exited.

### Deployment and kubelet restart

The [DaemonSet](../../deployments/helm/dra-driver-sriov/templates/dra-driver.yaml#L32-L36) uses `hostPID: true`. The driver launches CNI through [Go's os/exec](../../pkg/cni/exec.go#L49-L63). Exiting the driver therefore does not trigger [Linux PID namespace teardown](https://man7.org/linux/man-pages/man7/pid_namespaces.7.html). Dropping hostPID would also require revisiting [host module loading through /proc/1/root](../../pkg/host/host.go#L745-L752).

In Kubernetes 1.35, [kubelet restart selection](https://github.com/kubernetes/kubernetes/blob/v1.35.0/pkg/kubelet/kuberuntime/kuberuntime_manager.go#L1145-L1185) can schedule a restart for an exited container. The [start path](https://github.com/kubernetes/kubernetes/blob/v1.35.0/pkg/kubelet/kuberuntime/kuberuntime_container.go#L245-L275) creates and starts a new container. The [CRI](https://github.com/kubernetes/kubernetes/blob/v1.35.0/staging/src/k8s.io/cri-api/pkg/apis/runtime/v1/api.proto#L45-L63) does not require a successful removal of the previous container or an empty previous cgroup before this call.

### containerd with the runc v2 shim

For a [shared PID namespace](https://github.com/containerd/containerd/blob/v2.2.0/cmd/containerd-shim-runc-v2/runc/util.go#L28-L45), the shim requests [SIGKILL for all processes](https://github.com/containerd/containerd/blob/v2.2.0/cmd/containerd-shim-runc-v2/process/init.go#L355-L366). In [2.2.0](https://github.com/containerd/containerd/blob/v2.2.0/cmd/containerd-shim-runc-v2/task/service.go#L672-L725) and [2.4.2](https://github.com/containerd/containerd/blob/v2.4.2/cmd/containerd-shim-runc-v2/task/service.go#L672-L725), the shim logs kill failures and waits for its running exec count. That counter [tracks shim requests with an ExecID](https://github.com/containerd/containerd/blob/v2.2.0/cmd/containerd-shim-runc-v2/task/service.go#L278-L300). The driver's own child processes have no such ID.

There is a second cleanup step. The [2.2.0 CRI exit handler](https://github.com/containerd/containerd/blob/v2.2.0/internal/cri/server/events.go#L154-L245) normally deletes the task before publishing the finished status. [runc 1.3.6](https://github.com/opencontainers/runc/blob/v1.3.6/libcontainer/state_linux.go#L38-L62) signals remaining processes and attempts cgroup removal. This makes overlap unlikely on a successful restart. The CRI handler can still proceed when task lookup returns unavailable, without confirming removal of the old cgroup.

### CRI-O with conmon

[conmon 2.1.13](https://github.com/containers/conmon/blob/v2.1.13/src/conmon.c) writes the container's exit status to a file. Its [child handler](https://github.com/containers/conmon/blob/v2.1.13/src/ctr_exit.c) tracks the container process. That exit file does not establish that every descendant has exited.

[CRI-O 1.36.0](https://github.com/cri-o/cri-o/blob/v1.36.0/internal/oci/runtime_oci.go#L1100-L1210) and [1.34.0](https://github.com/cri-o/cri-o/blob/v1.34.0/internal/oci/runtime_oci.go#L1060-L1175) explicitly handle host PID namespaces. On the normal stopped path, `UpdateContainerStatus` calls `signalContainer` to run `kill -a <id> 9`. If the initial OCI `state` command fails, the same function records the container as stopped and returns before that kill step. This lets Kubernetes recover when runtime state is missing.

Even on the normal path, [crun 1.24](https://github.com/containers/crun/blob/1.24/src/libcrun/cgroup-utils.c) in `cgroup_killall_path` and [runc 1.3.6](https://github.com/opencontainers/runc/blob/v1.3.6/libcontainer/init_linux.go#L671-L707) in `signalAllProcesses` write to `cgroup.kill` or signal individual processes. Neither function waits for the cgroup to become empty. These paths provide no guarantee that a replacement driver can immediately run DEL safely.

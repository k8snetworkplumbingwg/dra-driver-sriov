package nri

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/containerd/nri/pkg/api"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/keymutex"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/cni"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/preparedstate"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

type reservedHooks struct {
	store      *preparedstate.Store
	networks   *cni.ReservedNetworks
	bootID     string
	hostPCIDir string
	// Serialize a pod's Run and Stop callbacks through the last metadata write.
	podOperationLocks keymutex.KeyMutex

	// Retry orphaned attachments and incomplete detach operations.
	orphanMu   sync.Mutex
	orphans    *orphanQueue
	orphanWake chan struct{}
}

// sameNodeBoot reports whether the attachment was recorded during this node
// boot. Restarting the driver leaves the boot ID unchanged, so CNI processes
// and network namespaces may still exist. Rebooting the node changes the ID.
func (r *reservedHooks) sameNodeBoot(a preparedstate.Attachment) bool {
	return a.BootID == r.bootID
}

// NewReservedNRIPlugin builds the standalone hooks for a driver using the
// prepared-state store. The driver owns the store throughout the plugin lifetime.
func NewReservedNRIPlugin(config *types.Config, store *preparedstate.Store, runtime *cni.Runtime, metadata types.MetadataUpdater) (*Plugin, error) {
	if config == nil || config.Flags == nil {
		return nil, errors.New("reserved NRI hooks require driver configuration")
	}
	if consts.ConfigurationMode(config.Flags.ConfigurationMode) == consts.ConfigurationModeMultus {
		return nil, errors.New("cannot register NRI hooks in Multus mode")
	}
	if store == nil || runtime == nil {
		return nil, errors.New("reserved NRI hooks require a store and CNI runtime")
	}
	return registerPlugin(config, &Plugin{metadataUpdater: metadata, reserved: &reservedHooks{
		store:             store,
		networks:          cni.NewReservedNetworks(store, runtime),
		bootID:            store.BootID(),
		hostPCIDir:        "/sys/bus/pci/devices",
		orphanWake:        make(chan struct{}, 1),
		podOperationLocks: store.PodOperationLocks(),
	}})
}

// runReservedSandbox finishes each VF before publishing request metadata. A
// repeated Run can retry metadata after a successful ADD without repeating CNI.
func (p *Plugin) runReservedSandbox(ctx context.Context, pod *api.PodSandbox) error {
	r := p.reserved
	finish, err := r.store.BeginOperation()
	if err != nil {
		return err
	}
	defer finish()

	r.podOperationLocks.LockKey(pod.Uid)
	defer func() { _ = r.podOperationLocks.UnlockKey(pod.Uid) }()
	netNS := getNetworkNamespace(pod)
	if netNS == "" {
		return nil
	}
	claims, err := r.store.ClaimsForPod(k8stypes.UID(pod.Uid))
	if err != nil {
		return err
	}
	if len(claims) > 0 {
		if err := r.store.ReadyForWrite(); err != nil {
			return err
		}
		for _, claim := range claims {
			if err := r.store.ClaimReady(claim); err != nil {
				return err
			}
		}
	}
	var updates types.PreparedDevices
	for _, claim := range claims {
		prepared, err := r.attachClaim(ctx, claim, pod, netNS)
		if err != nil {
			r.queuePendingDeletes(ctx, claim)
			return err
		}
		for _, device := range prepared.Devices {
			// Metadata is grouped by claim identity, which the record owns even
			// when optional per-device owner fields were omitted.
			device.ClaimNamespacedName.UID = claim.ClaimUID
			device.ClaimNamespacedName.Name = claim.ClaimName
			device.ClaimNamespacedName.Namespace = claim.ClaimNamespace
			updates = append(updates, device)
		}
	}
	return p.updateRequestMetadataBeforeSandboxStart(ctx, updates)
}

// Old sandbox cleanup and failed ADD compensation can both commit DEL
// intent before Run returns an error. The runtime may never send Stop.
func (r *reservedHooks) queuePendingDeletes(ctx context.Context, claim *preparedstate.ClaimRecord) {
	current, err := r.reloadClaim(claim)
	if err != nil {
		klog.FromContext(ctx).Error(err, "Cannot reload claim for DEL retries", "claim", claim.ClaimUID)
		return
	}
	for _, a := range current.Attachments {
		if retryableDelete(a) {
			r.queueOrphan(current, a)
		}
	}
}

// attachClaim skips completed attachments for this sandbox and checks pending
// ADDs against CNI evidence when the sandbox retries.
func (r *reservedHooks) attachClaim(ctx context.Context, claim *preparedstate.ClaimRecord, pod *api.PodSandbox, netNS string) (*preparedstate.ClaimRecord, error) {
	if claim.Identity.AttachmentOwner != preparedstate.OwnerNRI {
		return nil, fmt.Errorf("claim %q has network owner %q", claim.ClaimUID, claim.Identity.AttachmentOwner)
	}
	if err := claim.RequirePhase(preparedstate.Prepared); err != nil {
		return nil, err
	}
	attachments := make(map[string]preparedstate.Attachment, len(claim.Attachments))
	for _, a := range claim.Attachments {
		// Stop may have failed or missed this VF entirely. Require the old
		// namespace to be gone and the VF to be back before replaying DEL.
		if a.SandboxID != pod.Id && r.sameNodeBoot(a) && canReconcileOnSameBoot(a) {
			revision := claim.Revision
			var err error
			claim, err = r.reconcileAttachment(ctx, claim, a)
			if err != nil {
				return nil, err
			}
			if claim.Revision != revision {
				continue
			}
		}
		if (a.Phase != preparedstate.Attached && a.Phase != preparedstate.AddPending) || a.SandboxID != pod.Id || !r.sameNodeBoot(a) || a.NetNS != netNS {
			return nil, fmt.Errorf("claim %q VF %s requires reconciliation of %q attachment for sandbox %q", claim.ClaimUID, a.PCIAddress, a.Phase, a.SandboxID)
		}
		attachments[strings.ToLower(a.PCIAddress)] = a
	}
	for _, device := range claim.Devices {
		if device == nil {
			return nil, fmt.Errorf("claim %q contains a missing VF", claim.ClaimUID)
		}
		attachment, found := attachments[strings.ToLower(device.PciAddress)]
		var err error
		switch {
		case !found:
			err = r.networks.Attach(ctx, claim, device.PciAddress, pod, netNS, r.bootID)
		case attachment.Phase == preparedstate.Attached:
			continue
		case attachment.Phase == preparedstate.AddPending:
			if err := r.checkAddExited(attachment); err != nil {
				return nil, err
			}
			err = r.networks.RecoverAdd(ctx, claim.Snapshot(), attachment)
		default:
			return nil, fmt.Errorf("cannot attach VF %s in phase %q", device.PciAddress, attachment.Phase)
		}
		if err != nil {
			return nil, err
		}
		updated, err := r.reloadClaim(claim)
		if err != nil {
			return nil, err
		}
		if err := updated.RequirePhase(preparedstate.Prepared); err != nil {
			return nil, err
		}
		claim = updated
	}
	return claim, nil
}

// stopSandbox replays DEL only for attachments owned by the stopping sandbox.
// A repeated Stop has no work after all of its deletions commit.
func (r *reservedHooks) stopSandbox(ctx context.Context, pod *api.PodSandbox) error {
	finish, err := r.store.BeginOperation()
	if err != nil {
		return err
	}
	defer finish()

	r.podOperationLocks.LockKey(pod.Uid)
	defer func() { _ = r.podOperationLocks.UnlockKey(pod.Uid) }()
	claims, err := r.store.ClaimsForPod(k8stypes.UID(pod.Uid))
	if err != nil {
		return err
	}
	var failures error
	for _, claim := range claims {
		needsReload := false
		for _, a := range claim.Attachments {
			if a.SandboxID != pod.Id || !r.sameNodeBoot(a) {
				continue
			}
			if err := r.checkAddExited(a); err != nil {
				r.queueOrphan(claim, a)
				failures = errors.Join(failures, err)
				continue
			}
			if needsReload {
				claim, err = r.reloadClaim(claim)
				if err != nil {
					failures = errors.Join(failures, err)
					break
				}
			}
			if err := r.networks.Detach(ctx, claim, a.PCIAddress, pod, r.bootID); err != nil {
				r.queueOrphan(claim, a)
				failures = errors.Join(failures, fmt.Errorf("detach VF %s: %w", a.PCIAddress, err))
			}
			// Both successful and failed DELs can advance the revision.
			needsReload = true
		}
	}
	return failures
}

// reloadClaim picks up the committed revision between VFs. A callback that
// began on an older preparation must never continue on its replacement.
func (r *reservedHooks) reloadClaim(previous *preparedstate.ClaimRecord) (*preparedstate.ClaimRecord, error) {
	current, err := r.store.Get(previous.ClaimUID)
	if err != nil {
		return nil, err
	}
	if current.Incarnation != previous.Incarnation {
		return nil, fmt.Errorf("claim %q changed during sandbox callback: %w", previous.ClaimUID, preparedstate.ErrStalePreparation)
	}
	return current, nil
}

// Synchronize receives the runtime's complete sandbox inventory on registration.
// Only standalone bbolt mode owns durable CNI attachments.
func (p *Plugin) Synchronize(ctx context.Context, pods []*api.PodSandbox, _ []*api.Container) ([]*api.ContainerUpdate, error) {
	r := p.reserved
	finish, err := r.store.BeginOperation()
	if err != nil {
		return nil, err
	}
	defer finish()

	listed := make(map[string]bool, len(pods))
	for _, pod := range pods {
		if pod.GetId() == "" {
			return nil, errors.New("cannot reconcile attachments with an unidentified sandbox")
		}
		listed[pod.Id] = true
	}
	claims, err := r.store.ClaimsWithAttachments()
	if err != nil {
		return nil, err
	}
	// containerd may still list a previous boot's sandbox as NotReady.
	// Only a sandbox from this boot can still own a running CNI process.
	queue := &orphanQueue{}
	for _, claim := range claims {
		for _, a := range claim.Attachments {
			if !r.sameNodeBoot(a) || shouldQueueOnSameBoot(a, listed[a.SandboxID]) {
				queue.pending = append(queue.pending, newOrphanKey(claim, a))
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Registration has a short deadline. Publish even an empty inventory
	// to supersede old work, without waiting for pod locks or CNI calls.
	r.orphanMu.Lock()
	r.orphans = queue
	r.orphanMu.Unlock()
	r.store.RuntimeSynchronized()
	select {
	case r.orphanWake <- struct{}{}:
	default: // The worker will pick up the latest inventory.
	}
	return nil, nil
}

func shouldQueueOnSameBoot(a preparedstate.Attachment, listed bool) bool {
	if !canReconcileOnSameBoot(a) {
		return false
	}
	if !listed || retryableDelete(a) {
		return true
	}
	// After a missed Stop, containerd can still list a NotReady sandbox.
	// The worker rechecks the namespace and VF under the pod lock.
	_, err := os.Lstat(a.NetNS)
	return errors.Is(err, os.ErrNotExist)
}

func canReconcileOnSameBoot(a preparedstate.Attachment) bool {
	return a.Phase == preparedstate.Attached || a.Phase == preparedstate.AddPending || retryableDelete(a)
}

func retryableDelete(a preparedstate.Attachment) bool {
	return a.Phase == preparedstate.DeleteFailed ||
		(a.Phase == preparedstate.DeletePending && a.DeleteLockBootID != "")
}

// The pod lock prevents another ADD from starting after this probe. A plugin
// surviving the previous driver still holds its copy of the file descriptor.
func (r *reservedHooks) checkAddExited(a preparedstate.Attachment) error {
	if a.Phase != preparedstate.AddPending {
		return nil
	}
	lock, err := r.store.LockCNI(a.PCIAddress, false)
	if err != nil {
		return err
	}
	return lock.Close()
}

// Each synchronization replaces the queue. Failed callbacks add work to the
// current inventory without waiting for an in-flight DEL.
type orphanQueue struct {
	pending []orphanKey
}

type orphanKey struct {
	claim, pod                      k8stypes.UID
	incarnation, sandbox, boot, pci string
}

func newOrphanKey(claim *preparedstate.ClaimRecord, a preparedstate.Attachment) orphanKey {
	return orphanKey{
		claim: claim.ClaimUID, pod: claim.PodUID, incarnation: claim.Incarnation,
		sandbox: a.SandboxID, boot: a.BootID, pci: a.PCIAddress,
	}
}

// A runtime may remove the sandbox without another callback. The
// worker waits for the namespace to disappear and verifies the VF before DEL.
func (r *reservedHooks) queueOrphan(claim *preparedstate.ClaimRecord, a preparedstate.Attachment) {
	key := newOrphanKey(claim, a)
	r.orphanMu.Lock()
	defer r.orphanMu.Unlock()
	if r.orphans == nil {
		r.orphans = &orphanQueue{}
	}
	if !slices.Contains(r.orphans.pending, key) {
		r.orphans.pending = append(r.orphans.pending, key)
	}
}

func (r *reservedHooks) currentQueue(queue *orphanQueue) bool {
	r.orphanMu.Lock()
	defer r.orphanMu.Unlock()
	return queue == r.orphans
}

func (r *reservedHooks) runOrphanRetries(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.orphanWake:
		case <-ticker.C:
		}
		r.retryOrphans(ctx)
	}
}

func (r *reservedHooks) retryOrphans(ctx context.Context) {
	r.orphanMu.Lock()
	queue := r.orphans
	if queue == nil || len(queue.pending) == 0 {
		r.orphanMu.Unlock()
		return
	}
	// Take this batch out of the queue so concurrent callbacks can enqueue
	// more work while CNI runs. Only the worker owns this slice now.
	batch := queue.pending
	queue.pending = nil
	r.orphanMu.Unlock()
	pending := batch[:0]
	for _, key := range batch {
		if ctx.Err() != nil || !r.currentQueue(queue) {
			return
		}
		done, err := r.retryOrphan(ctx, queue, key)
		if err != nil {
			klog.FromContext(ctx).Error(err, "Retrying orphan cleanup", "claim", key.claim, "VF", key.pci)
		}
		if !done {
			pending = append(pending, key)
		}
	}
	r.orphanMu.Lock()
	for _, key := range queue.pending {
		if !slices.Contains(pending, key) {
			pending = append(pending, key)
		}
	}
	queue.pending = pending
	r.orphanMu.Unlock()
}

// retryOrphan rechecks one queued attachment under the pod lock and attempts
// CNI DEL only if the original attachment still matches and cleanup is safe.
// It returns true to drop the queue entry after cleanup or when the entry is
// stale or no longer eligible. False keeps it queued for another attempt,
// including when the namespace still exists or an error prevented cleanup.
func (r *reservedHooks) retryOrphan(ctx context.Context, queue *orphanQueue, key orphanKey) (bool, error) {
	r.podOperationLocks.LockKey(string(key.pod))
	defer func() { _ = r.podOperationLocks.UnlockKey(string(key.pod)) }()
	// A fresh inventory may have listed this sandbox while we waited.
	if !r.currentQueue(queue) {
		return true, nil
	}
	current, err := r.store.Get(key.claim)
	if errors.Is(err, preparedstate.ErrClaimNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if current.Incarnation != key.incarnation {
		return true, nil
	}
	// A Stop or replacement Run may have won the pod lock. Never apply the
	// old inventory to a replacement attachment or an interrupted operation.
	for _, a := range current.Attachments {
		if a.SandboxID != key.sandbox || a.BootID != key.boot || a.PCIAddress != key.pci {
			continue
		}
		if r.sameNodeBoot(a) && !canReconcileOnSameBoot(a) {
			return true, nil
		}
		updated, err := r.reconcileAttachment(ctx, current, a)
		return err == nil && updated.Revision != current.Revision, err
	}
	return true, nil
}

// reconcileAttachment returns the unchanged claim when ownership is ambiguous.
func (r *reservedHooks) reconcileAttachment(ctx context.Context, current *preparedstate.ClaimRecord, a preparedstate.Attachment) (*preparedstate.ClaimRecord, error) {
	if a.SandboxID == "" || a.BootID == "" || a.NetNS == "" {
		return nil, fmt.Errorf("missing sandbox identity for VF %s", a.PCIAddress)
	}
	nodeRebooted := !r.sameNodeBoot(a)
	if !nodeRebooted {
		if err := r.checkAddExited(a); err != nil {
			return nil, err
		}
		// On the same boot the namespace can outlive the runtime's sandbox entry.
		_, err := os.Lstat(a.NetNS)
		if err == nil {
			klog.FromContext(ctx).V(4).Info("Retaining attachment with an existing namespace on this boot", "claim", current.ClaimUID, "VF", a.PCIAddress, "netns", a.NetNS)
			return current, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	device, err := current.GetReservedClaimDevice(a.PCIAddress)
	if err != nil {
		return nil, err
	}
	if err := r.verifyHostVF(device, nodeRebooted); err != nil {
		return nil, err
	}
	if err := r.networks.DetachOrphan(ctx, current, a, r.bootID); err != nil {
		return nil, err
	}
	return r.reloadClaim(current)
}

// verifyHostVF requires a kernel VF's netdevice to be visible on the host.
// A userspace-bound VF has no netdevice. After reboot, the old process is gone,
// so verify its expected userspace driver. On the same boot ownership is ambiguous.
func (r *reservedHooks) verifyHostVF(device *types.PreparedDevice, rebooted bool) error {
	address := strings.ToLower(device.PciAddress)
	vfPath := filepath.Join(r.hostPCIDir, address)
	if _, err := os.Stat(filepath.Join(vfPath, "physfn")); err != nil {
		return fmt.Errorf("verify SR-IOV VF %s: %w", address, err)
	}
	names, err := os.ReadDir(filepath.Join(vfPath, "net"))
	if err == nil && len(names) > 0 {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect host interfaces for VF %s: %w", address, err)
	}
	if rebooted {
		driverPath, err := os.Readlink(filepath.Join(vfPath, "driver"))
		if err != nil {
			return fmt.Errorf("inspect driver for VF %s: %w", address, err)
		}
		driver := filepath.Base(driverPath)
		expected := device.OriginalDriver
		if device.Config != nil && device.Config.Driver != "" {
			expected = device.Config.Driver
		}
		if driver == expected && host.GetHelpers().IsDpdkDriver(driver) {
			return nil
		}
	}
	return fmt.Errorf("cannot confirm VF %s has returned to the host", address)
}

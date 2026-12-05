package cni

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/containerd/nri/pkg/api"
	"github.com/containernetworking/cni/libcni"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/preparedstate"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// ReservedNetworks runs standalone CNI operations for prepared claims.
// NRI callers must hold the store's pod operation lock across each callback
// so DEL cannot overtake an in-flight ADD.
type ReservedNetworks struct {
	store   *preparedstate.Store
	runtime *Runtime
}

func NewReservedNetworks(store *preparedstate.Store, runtime *Runtime) *ReservedNetworks {
	return &ReservedNetworks{store: store, runtime: runtime}
}

func newAttachment(device *types.PreparedDevice, plugin *libcni.PluginConfig, rt *libcni.RuntimeConf, bootID string) preparedstate.Attachment {
	return preparedstate.Attachment{
		PCIAddress: device.PciAddress, BootID: bootID, SandboxID: rt.ContainerID,
		NetNS: rt.NetNS, IfName: rt.IfName, Args: rt.Args, Config: string(plugin.Bytes),
	}
}

// Attach commits the exact libcni inputs before ADD, then saves the network
// result and status update. Until FinishAdd commits, the VF stays add-pending.
// On a sandbox retry, RecoverAdd checks whether CNI already attached the VF.
// Teardown can use the saved inputs to run DEL even without a recorded result.
// The caller supplies a snapshot from the store and the sandbox's host boot ID.
func (r *ReservedNetworks) Attach(ctx context.Context, claim *preparedstate.ClaimRecord, address string, pod *api.PodSandbox, netNS, bootID string) error {
	device, err := claim.GetReservedClaimDevice(address)
	if err != nil {
		return err
	}
	plugin, rt, err := r.runtime.networkInputs(pod, netNS, device)
	if err != nil {
		return err
	}
	input := newAttachment(device, plugin, rt, bootID)
	lock, err := r.store.LockCNI(address, true)
	if err != nil {
		return err
	}
	defer lock.Close()
	addCtx := context.WithValue(ctx, vfLockKey{}, lock)
	snapshot, err := r.store.BeginAdd(claim.Snapshot(), input)
	if err != nil {
		return err
	}
	network, result, err := r.runtime.addNetwork(addCtx, plugin, rt)
	if err != nil {
		// ADD returned, so DEL can safely undo partial work even if the
		// runtime never sends Stop. A crash during ADD still leaves AddPending.
		if cleanupErr := r.detach(addCtx, snapshot, input, false, bootID); cleanupErr != nil {
			return errors.Join(err, fmt.Errorf("clean up failed ADD: %w", cleanupErr))
		}
		return err
	}
	return r.store.FinishAdd(snapshot, input, network, result)
}

// RecoverAdd completes an interrupted or legacy ADD from a matching cached
// result. CHECK must succeed when the CNI configuration supports it.
// Any failure leaves the VF add-pending for another check or sandbox teardown.
func (r *ReservedNetworks) RecoverAdd(ctx context.Context, snapshot preparedstate.ClaimSnapshot, pending preparedstate.Attachment) error {
	plugin, rt, err := savedNetworkInputs(pending)
	if err != nil {
		return err
	}
	cache := r.runtime.CNIConfig
	entries, err := cache.GetCachedAttachments(pending.SandboxID)
	if err != nil {
		return fmt.Errorf("read CNI attachments for sandbox %q: %w", pending.SandboxID, err)
	}
	// libcni keys results by network, sandbox and interface name. Verify the
	// cached namespace, pod arguments and config (including the VF's deviceID)
	// before using the result found under that key.
	matches := 0
	for _, entry := range entries {
		if cacheKeyMatches(entry, plugin, rt) {
			if !cachedInputsMatch(entry, pending) || len(entry.CapabilityArgs) != 0 {
				return fmt.Errorf("conflicting CNI inputs for VF %s", pending.PCIAddress)
			}
			matches++
		}
	}
	if matches != 1 {
		return fmt.Errorf("expected one matching CNI attachment for VF %s, found %d", pending.PCIAddress, matches)
	}
	result, err := cache.GetNetworkCachedResult(plugin, rt)
	if err != nil {
		return fmt.Errorf("read cached result for VF %s: %w", pending.PCIAddress, err)
	}
	network, status, err := networkStatusFromResult(result)
	if err != nil {
		return fmt.Errorf("recover result for VF %s: %w", pending.PCIAddress, err)
	}
	// libcni rejects CHECK before invoking the plugin for CNI versions below 0.4.0.
	if err := cache.CheckNetwork(ctx, plugin, rt); err != nil && !errors.Is(err, libcni.ErrorCheckNotSupp) {
		return fmt.Errorf("check pending attachment for VF %s: %w", pending.PCIAddress, err)
	}
	return r.store.FinishAdd(snapshot, pending, network, status)
}

// Detach matches the callback's pod, sandbox and boot to the stored attachment.
// Retries replay the original DEL inputs even if the callback lacks a namespace.
func (r *ReservedNetworks) Detach(ctx context.Context, claim *preparedstate.ClaimRecord, address string, pod *api.PodSandbox, bootID string) error {
	if pod.Uid != string(claim.PodUID) {
		return fmt.Errorf("sandbox pod UID %q differs from claim pod UID %q", pod.Uid, claim.PodUID)
	}
	for _, a := range claim.Attachments {
		if strings.EqualFold(a.PCIAddress, address) && a.SandboxID == pod.Id && a.BootID == bootID {
			return r.detach(ctx, claim.Snapshot(), a, false, bootID)
		}
	}
	return fmt.Errorf("no matching attachment for VF %s and sandbox %q on boot %q", address, pod.Id, bootID)
}

// DetachOrphan runs DEL for a sandbox that recovery verified is gone. The
// saved namespace path may now identify a different sandbox. CNI accepts an
// empty namespace on DEL and still receives the original sandbox ID and config.
func (r *ReservedNetworks) DetachOrphan(ctx context.Context, claim *preparedstate.ClaimRecord, observed preparedstate.Attachment, bootID string) error {
	return r.detach(ctx, claim.Snapshot(), observed, true, bootID)
}

func (r *ReservedNetworks) detach(ctx context.Context, snapshot preparedstate.ClaimSnapshot, observed preparedstate.Attachment, namespaceGone bool, bootID string) error {
	// A failed ADD already holds the VF lock. A same-boot DEL retry must
	// use the existing inode because a surviving child could still hold it.
	if ctx.Value(vfLockKey{}) == nil {
		create := observed.Phase != preparedstate.DeletePending || observed.DeleteLockBootID != bootID
		lock, err := r.store.LockCNI(observed.PCIAddress, create)
		if err != nil {
			return err
		}
		defer lock.Close()
		ctx = context.WithValue(ctx, vfLockKey{}, lock)
	}
	observed.DeleteLockBootID = bootID
	pending, committed, err := r.store.BeginDelete(snapshot, observed)
	if err != nil {
		return err
	}
	if err := r.runDelete(ctx, *pending, namespaceGone); err != nil {
		return errors.Join(err, r.store.FailDelete(committed, *pending))
	}
	return r.store.FinishDelete(committed, *pending)
}

func (r *ReservedNetworks) runDelete(ctx context.Context, pending preparedstate.Attachment, namespaceGone bool) error {
	plugin, rt, err := savedNetworkInputs(pending)
	if err != nil {
		return err
	}
	if namespaceGone {
		// DEL may have already removed the cache entry. If the key exists,
		// it must still identify this VF and the original sandbox inputs.
		entries, err := r.runtime.CNIConfig.GetCachedAttachments(pending.SandboxID)
		if err != nil {
			return fmt.Errorf("read CNI attachments for sandbox %q: %w", pending.SandboxID, err)
		}
		for _, entry := range entries {
			if cacheKeyMatches(entry, plugin, rt) && !cachedInputsMatch(entry, pending) {
				return fmt.Errorf("cached CNI inputs conflict with detach intent for VF %s", pending.PCIAddress)
			}
		}
		if plugin.Network.Type == "sriov" {
			if err := checkOrphanPCIAllocation("/var/lib/cni/sriov/pci", pending); err != nil {
				return err
			}
		}
		rt.NetNS = ""
	}
	return r.runtime.delNetwork(ctx, plugin, rt)
}

func savedNetworkInputs(a preparedstate.Attachment) (*libcni.PluginConfig, *libcni.RuntimeConf, error) {
	plugin, err := libcni.NetworkPluginConfFromBytes([]byte(a.Config))
	if err != nil {
		return nil, nil, fmt.Errorf("decode saved CNI config for VF %s: %w", a.PCIAddress, err)
	}
	return plugin, &libcni.RuntimeConf{ContainerID: a.SandboxID, NetNS: a.NetNS, IfName: a.IfName, Args: a.Args}, nil
}

// MatchesCachedAttachment checks for evidence of a previous standalone ADD.
// A NAD can override the network name. In that case require the injected PCI
// device ID and the same sandbox arguments the driver passes to libcni.
func (rntm *Runtime) MatchesCachedAttachment(entry *libcni.NetworkAttachment) bool {
	if entry == nil {
		return false
	}
	if entry.Network == rntm.DriverName {
		return true
	}
	var config struct {
		DeviceID string `json:"deviceID"`
	}
	if json.Unmarshal(entry.Config, &config) != nil || !types.IsPCIAddress(config.DeviceID) {
		return false
	}
	args := make(map[string]string, len(entry.CniArgs))
	for _, arg := range entry.CniArgs {
		args[arg[0]] = arg[1]
	}
	pod := &api.PodSandbox{Id: entry.ContainerID, Namespace: args["K8S_POD_NAMESPACE"], Name: args["K8S_POD_NAME"], Uid: args["K8S_POD_UID"]}
	return len(entry.CapabilityArgs) == 0 && slices.Equal(entry.CniArgs, podArgs(pod))
}

// cacheKeyMatches identifies a libcni cache entry by container, network and interface.
func cacheKeyMatches(entry *libcni.NetworkAttachment, plugin *libcni.PluginConfig, rt *libcni.RuntimeConf) bool {
	return entry != nil && entry.ContainerID == rt.ContainerID && entry.Network == plugin.Network.Name && entry.IfName == rt.IfName
}

// cachedInputsMatch verifies that the cached request used the saved namespace,
// pod arguments and plugin configuration, including the allocated PCI device.
func cachedInputsMatch(entry *libcni.NetworkAttachment, saved preparedstate.Attachment) bool {
	return entry.NetNS == saved.NetNS && slices.Equal(entry.CniArgs, saved.Args) && string(entry.Config) == saved.Config
}

// checkOrphanPCIAllocation guards release of the driver's VF reservation.
// SR-IOV CNI v2.10 returns success for an empty-netns DEL before removing
// its PCI allocation. Its allocator can reclaim that file on a later ADD
// once the recorded namespace disappears. A different or reused namespace
// makes ownership ambiguous, so keep the reservation and leave the file to CNI.
func checkOrphanPCIAllocation(dir string, a preparedstate.Attachment) error {
	data, err := os.ReadFile(filepath.Join(dir, a.PCIAddress))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if string(data) != a.NetNS {
		return fmt.Errorf("VF %s has a different SR-IOV CNI allocation", a.PCIAddress)
	}
	_, err = os.Lstat(a.NetNS)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("VF %s still has an SR-IOV CNI allocation for existing namespace path %q", a.PCIAddress, a.NetNS)
}

// AdoptCheckpointNetwork stages the original ADD inputs and recovers the result
// from a unique matching libcni cache entry. Migration must never issue ADD.
func (rntm *Runtime) AdoptCheckpointNetwork(ctx context.Context, store *preparedstate.Store, uid k8stypes.UID, device *types.PreparedDevice, pod *api.PodSandbox, netNS, boot string) error {
	plugin, rt, err := rntm.networkInputs(pod, netNS, device)
	if err != nil {
		return err
	}
	a := newAttachment(device, plugin, rt, boot)
	rec, err := store.Get(uid)
	if err != nil {
		return err
	}
	snapshot, err := store.BeginAdd(rec.Snapshot(), a)
	if err != nil {
		return err
	}
	a.Phase = preparedstate.AddPending
	return NewReservedNetworks(store, rntm).RecoverAdd(ctx, snapshot, a)
}

package devicestate

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/preparedstate"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

const defaultVFDriver = "default"

// AttachmentOwner identifies which component owns CNI operations on this node.
func (s *Manager) AttachmentOwner() string {
	if consts.IsMultusMode(s.configurationMode) {
		return preparedstate.OwnerMultus
	}
	return preparedstate.OwnerNRI
}

// reservationIdentity hashes resolved inputs before assigning generated interface
// names. Sorting the encoded devices makes allocation result order immaterial.
func (s *Manager) reservationIdentity(claim *resourceapi.ResourceClaim, devices types.PreparedDevices) (preparedstate.ReservationIdentity, error) {
	classes := make(map[string]string)
	for _, req := range claim.Spec.Devices.Requests {
		if req.Exactly != nil {
			classes[req.Name] = req.Exactly.DeviceClassName
		}
		for _, sub := range req.FirstAvailable {
			classes[req.Name+"/"+sub.Name] = sub.DeviceClassName
		}
	}
	var inputs []string
	for _, vf := range devices {
		if vf == nil || len(vf.Device.RequestNames) != 1 || vf.Config == nil {
			return preparedstate.ReservationIdentity{}, fmt.Errorf("claim %q has an incomplete device reservation", claim.UID)
		}
		request := vf.Device.RequestNames[0]
		data, err := json.Marshal(struct {
			Request, Class, Pool, Device, PCI, Network string
			MultusNetwork                              *types.MultusNetwork
			ShareID                                    *string
			Config                                     *configapi.VfConfig
		}{request, classes[request], vf.Device.PoolName, vf.Device.DeviceName,
			strings.ToLower(vf.PciAddress), vf.NetAttachDefConfig, vf.MultusNetwork, vf.ShareID, vf.Config})
		if err != nil {
			return preparedstate.ReservationIdentity{}, err
		}
		inputs = append(inputs, string(data))
	}
	slices.Sort(inputs)
	digest := sha256.New()
	fmt.Fprintln(digest, claim.UID)
	for _, input := range inputs {
		fmt.Fprintln(digest, input)
	}
	return preparedstate.ReservationIdentity{NodeName: s.nodeName, AttachmentOwner: s.AttachmentOwner(),
		Fingerprint: fmt.Sprintf("v1:%x", digest.Sum(nil))}, nil
}

// ResumeReservation verifies the current allocation and binding before reusing a
// prepared claim or completing an interrupted prepare. A confirmed node reboot
// can reset bindings and invalidate saved VFIO paths, unlike a plugin restart.
func (s *Manager) ResumeReservation(ctx context.Context, store *preparedstate.Store, claim *resourceapi.ResourceClaim, record *preparedstate.ClaimRecord) error {
	if claim.UID != record.ClaimUID || claim.Name != record.ClaimName || claim.Namespace != record.ClaimNamespace ||
		len(claim.Status.ReservedFor) != 1 || claim.Status.ReservedFor[0].UID != record.PodUID {
		return fmt.Errorf("claim %q no longer matches its saved reservation", record.ClaimUID)
	}
	if record.Phase != preparedstate.Prepared && record.Phase != preparedstate.Preparing {
		return fmt.Errorf("cannot prepare claim %q in phase %q", claim.UID, record.Phase)
	}
	var devices types.PreparedDevices
	var err error
	if record.Phase == preparedstate.Prepared {
		if record.PreparedBootID == "" {
			return fmt.Errorf("prepared claim %q is missing its boot ID", claim.UID)
		}
		devices, err = s.observePreparedDevices(claim, record)
	} else {
		devices, err = s.resolveReservation(ctx, claim)
	}
	if err != nil {
		return err
	}
	identity, err := s.reservationIdentity(claim, devices)
	if err != nil {
		return err
	}
	if identity.NodeName != record.Identity.NodeName || identity.AttachmentOwner != record.Identity.AttachmentOwner {
		return fmt.Errorf("claim %q has a different node or network owner", claim.UID)
	}
	if identity.Fingerprint != record.Identity.Fingerprint {
		if record.Phase == preparedstate.Preparing {
			return fmt.Errorf("cannot resume prepare for claim %q: resolved allocation or network configuration changed since reservation. "+
				"Check for NAD or policy changes and restore the original configuration or recreate the pod", claim.UID)
		}
		return fmt.Errorf("claim %q has a different resolved allocation", claim.UID)
	}
	saved, err := s.reservationIdentity(claim, record.Devices)
	if err != nil {
		return err
	}
	if saved != identity {
		return fmt.Errorf("claim %q saved devices differ from its allocation fingerprint", claim.UID)
	}
	rebooted := record.Phase == preparedstate.Prepared && record.PreparedBootID != store.BootID()
	current := make(map[string]string, len(devices))
	for _, vf := range devices {
		current[vf.PciAddress] = vf.OriginalDriver
	}
	for _, vf := range record.Devices {
		binding, found := current[vf.PciAddress]
		if !found || !bindingMatches(vf, binding, rebooted || record.Phase == preparedstate.Preparing) {
			return fmt.Errorf("VF %s no longer matches the binding recorded for claim %q (observed %q)", vf.PciAddress, claim.UID, binding)
		}
	}
	if record.Phase == preparedstate.Preparing {
		return s.PrepareReservedClaim(ctx, store, record.Snapshot())
	}
	if rebooted {
		return s.recoverAfterReboot(ctx, store, record.Snapshot(), current)
	}
	return s.refreshReservedArtifacts(ctx, store, record, true)
}

// recoverAfterReboot runs under the pod lock after every VF has passed identity
// and binding checks. Keep the old boot ID until all files have been rebuilt so
// a crash after a successful bind still retries artifact generation.
func (s *Manager) recoverAfterReboot(ctx context.Context, store *preparedstate.Store, snapshot preparedstate.ClaimSnapshot, observed map[string]string) error {
	record, err := reservationForPhase(store, snapshot, preparedstate.Prepared)
	if err != nil {
		return err
	}
	devices, err := reservedBindingChanges(record)
	if err != nil {
		return err
	}
	for _, vf := range devices {
		if bindingMatches(vf, observed[vf.PciAddress], false) {
			continue
		}
		if _, err := host.GetHelpers().BindDeviceDriver(vf.PciAddress, vf.Config); err != nil {
			return fmt.Errorf("reapply driver %q to VF %s after reboot: %w", vf.Config.Driver, vf.PciAddress, err)
		}
		driver, err := s.observeReservedBinding(vf)
		if err != nil {
			return err
		}
		if !bindingMatches(vf, driver, false) {
			return fmt.Errorf("VF %s still bound to %q after requesting %q", vf.PciAddress, driver, vf.Config.Driver)
		}
	}
	if err := s.buildReservedArtifacts(ctx, store, record); err != nil {
		return err
	}
	return store.RefreshPrepared(record)
}

// observePreparedDevices combines the live allocation and host identity with
// the configuration applied at prepare time. NADs and policies may have changed
// or disappeared while the pod was running.
func (s *Manager) observePreparedDevices(claim *resourceapi.ResourceClaim, record *preparedstate.ClaimRecord) (types.PreparedDevices, error) {
	if claim.Status.Allocation == nil {
		return nil, fmt.Errorf("claim %q is no longer allocated", claim.UID)
	}
	saved := make(map[string]*types.PreparedDevice, len(record.Devices))
	for _, vf := range record.Devices {
		if vf == nil {
			return nil, fmt.Errorf("claim %q contains a missing VF", claim.UID)
		}
		saved[vf.Device.DeviceName] = vf
	}
	var devices types.PreparedDevices
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != consts.DriverName {
			continue
		}
		vf := saved[result.Device]
		if vf == nil {
			return nil, fmt.Errorf("claim %q has a different resolved allocation for device %q", claim.UID, result.Device)
		}
		driver, err := s.observeReservedBinding(vf)
		if err != nil {
			return nil, err
		}
		devices = append(devices, &types.PreparedDevice{
			Device:             s.kubeletDevice(result, claim.UID, record.PodUID),
			PciAddress:         vf.PciAddress,
			ShareID:            (*string)(result.ShareID),
			OriginalDriver:     driver,
			Config:             vf.Config,
			NetAttachDefConfig: vf.NetAttachDefConfig,
			MultusNetwork:      vf.MultusNetwork,
		})
	}
	return devices, nil
}

func (s *Manager) observeReservedBinding(vf *types.PreparedDevice) (string, error) {
	device, found := s.GetAllocatableDeviceByName(vf.Device.DeviceName)
	addr := device.Attributes[consts.AttributePciAddress].StringValue
	if !found || addr == nil || *addr != vf.PciAddress {
		return "", fmt.Errorf("cannot confirm PCI identity for VF %s", vf.PciAddress)
	}
	return host.GetHelpers().GetDriverByBusAndDevice(vf.PciAddress)
}

func bindingMatches(vf *types.PreparedDevice, observed string, allowTransition bool) bool {
	original, known := vf.OriginalBinding()
	if !known || vf.Config == nil {
		return false
	}
	if vf.Config.Driver == "" {
		return observed == original
	}
	// A failed bind can leave the VF unbound after removing the old driver.
	if allowTransition && (observed == original || observed == "") {
		return true
	}
	switch vf.Config.Driver {
	case defaultVFDriver:
		if vf.PreparedDefaultDriver != "" {
			return observed == vf.PreparedDefaultDriver
		}
		return observed != "" && !host.GetHelpers().IsDpdkDriver(observed)
	default:
		return observed == vf.Config.Driver
	}
}

// ResumeTeardown verifies only bindings that teardown will restore. A missing
// or rebound VF must not block cleanup when no driver change was requested.
func (s *Manager) ResumeTeardown(ctx context.Context, store *preparedstate.Store, record *preparedstate.ClaimRecord) error {
	if err := record.RequirePhase(preparedstate.Unpreparing); err != nil {
		return err
	}
	if len(record.Attachments) != 0 {
		return fmt.Errorf("claim %q still has pending detach work", record.ClaimUID)
	}
	devices, err := reservedBindingChanges(record)
	if err != nil {
		return err
	}
	removed := sets.New[string]()
	for _, vf := range devices {
		driver, err := s.observeReservedBinding(vf)
		if err != nil {
			// A VF that no longer exists has no binding to restore. Holding its
			// reservation would block kubelet teardown until the VF reappears.
			if vfRemoved(vf.PciAddress) {
				removed.Insert(vf.PciAddress)
				klog.FromContext(ctx).Info("VF is no longer present on the host, skipping its binding check", "claim", record.ClaimUID, "VF", vf.PciAddress)
				continue
			}
			return err
		}
		if !bindingMatches(vf, driver, true) {
			return fmt.Errorf("unexpected binding %q on VF %s during teardown", driver, vf.PciAddress)
		}
	}
	return s.finishReservedUnprepare(ctx, store, record.Snapshot(), removed)
}

// vfRemoved reports whether the PCI device is absent from the host, for
// example after the PF's VF count was reset or a reboot did not recreate it.
// Any other inspection failure leaves the VF's state unknown.
func vfRemoved(address string) bool {
	_, err := host.GetHelpers().GetDriverByBusAndDevice(address)
	return errors.Is(err, os.ErrNotExist)
}

// AdoptCheckpointClaim verifies the legacy devices (checkpoint) against the current claim and
// host before importing them into a private store. It never rebinds a live VF.
func (s *Manager) AdoptCheckpointClaim(ctx context.Context, store *preparedstate.Store, owner kubeletplugin.NamespacedObject, pod k8stypes.UID, devices types.PreparedDevices) error {
	claim, err := s.k8sClient.ResourceV1().ResourceClaims(owner.Namespace).Get(ctx, owner.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get live ResourceClaim: %w", err)
	}
	if claim.UID != owner.UID {
		return fmt.Errorf("live claim UID %q differs from checkpoint", claim.UID)
	}
	if len(claim.Status.ReservedFor) != 1 {
		return fmt.Errorf("expected one live reservation, found %d", len(claim.Status.ReservedFor))
	}
	if claim.Status.ReservedFor[0].UID != pod {
		return fmt.Errorf("live pod UID %q differs from checkpoint", claim.Status.ReservedFor[0].UID)
	}
	live, err := s.resolveReservation(ctx, claim)
	if err != nil {
		return fmt.Errorf("resolve live allocation: %w", err)
	}
	expected, err := s.reservationIdentity(claim, live)
	if err != nil {
		return err
	}
	saved, err := s.reservationIdentity(claim, devices)
	if err != nil {
		return err
	}
	if saved != expected {
		return fmt.Errorf("checkpoint allocation or network configuration differs from live claim")
	}
	byPCI := make(map[string]*types.PreparedDevice, len(live))
	for _, vf := range live {
		byPCI[vf.PciAddress] = vf
	}
	for _, vf := range devices {
		if err := s.verifyCheckpointDevice(vf, byPCI[vf.PciAddress]); err != nil {
			return err
		}
	}
	if err := store.Reserve(saved, owner, pod, devices); err != nil {
		return err
	}
	record, err := store.Get(owner.UID)
	if err != nil {
		return err
	}
	return store.MarkAdopted(record)
}

// verifyCheckpointDevice freezes the verified binding and Multus device-info
// needed to recover the imported reservation after another restart.
func (s *Manager) verifyCheckpointDevice(vf, observed *types.PreparedDevice) error {
	if observed == nil || vf.Device.PoolName != s.nodeName || !slices.Equal(observed.Device.CdiDeviceIds, vf.Device.CdiDeviceIds) || vf.ContainerEdits == nil || vf.ContainerEdits.ContainerEdits == nil {
		return fmt.Errorf("VF %s lacks matching node, device or CDI identity", vf.PciAddress)
	}
	if _, known := vf.OriginalBinding(); !known {
		// Legacy preparation inspected the VF before any requested driver
		// change, so an empty saved driver means it was unbound.
		if vf.Config.Driver == "" {
			// No change was requested or recorded. Use the live baseline.
			vf.OriginalDriver = observed.OriginalDriver
		}
		vf.OriginalDriverInspected = true
	}
	if !bindingMatches(vf, observed.OriginalDriver, false) {
		original, known := vf.OriginalBinding()
		return fmt.Errorf("cannot verify binding for VF %s: observed driver %q, requested %q, original %q (known=%t)",
			vf.PciAddress, observed.OriginalDriver, vf.Config.Driver, original, known)
	}
	if vf.Config.Driver == defaultVFDriver {
		vf.PreparedDefaultDriver = observed.OriginalDriver
	}
	if vf.MultusResourceName != "" || vf.MultusDeviceID != "" {
		if !consts.IsMultusMode(s.configurationMode) || vf.MultusDeviceID == "" || vf.MultusResourceName == "" {
			return fmt.Errorf("VF %s has inconsistent Multus identity", vf.PciAddress)
		}
		info, err := s.getDeviceInfoStore().LoadDeviceInfoFromDP(vf.MultusResourceName, vf.MultusDeviceID)
		if err != nil {
			return fmt.Errorf("read Multus device-info for VF %s (resource %q, device ID %q): %w", vf.PciAddress, vf.MultusResourceName, vf.MultusDeviceID, err)
		}
		if info == nil || info.Pci == nil || info.Pci.PciAddress != vf.PciAddress {
			return fmt.Errorf("device-info does not identify VF %s", vf.PciAddress)
		}
		vf.ReservedRDMADevice = &info.Pci.RdmaDevice
	}
	return nil
}

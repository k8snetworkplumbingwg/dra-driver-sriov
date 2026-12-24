package devicestate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netattdefv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/cdi"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/preparedstate"
	drasriovtypes "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// Manager tracks discovered SR-IOV devices and manages claim prepare/unprepare lifecycle.
type Manager struct {
	nodeName               string
	inventoryMu            sync.RWMutex
	k8sClient              flags.ClientSets
	cdi                    *cdi.Handler
	deviceInfoStore        DeviceInfoStore
	defaultInterfacePrefix string
	allocatable            drasriovtypes.AllocatableDevices
	republishCallback      func(context.Context) error
	// policyAttrKeys tracks attribute keys set by policy per device, so they
	// can be cleared without touching discovery attributes. Presence of a
	// device key also indicates that the device is advertised (policy-matched).
	policyAttrKeys    map[string]map[resourceapi.QualifiedName]bool
	configurationMode string
	iommuAvailable    bool
}

// NewManager creates a new device-state manager and initializes allocatable SR-IOV devices.
func NewManager(config *drasriovtypes.Config, cdi *cdi.Handler, deviceInfoStore DeviceInfoStore) (*Manager, error) {
	if config == nil {
		return nil, fmt.Errorf("config must not be nil")
	}
	if config.Flags == nil {
		return nil, fmt.Errorf("config flags must not be nil")
	}
	if cdi == nil {
		return nil, fmt.Errorf("cdi handler must not be nil")
	}

	configurationMode, err := normalizeConfigurationMode(config.Flags.ConfigurationMode)
	if err != nil {
		return nil, err
	}

	allocatable, err := DiscoverSriovDevices()
	if err != nil {
		return nil, fmt.Errorf("error enumerating all possible devices: %v", err)
	}

	if deviceInfoStore == nil {
		deviceInfoStore = NewDeviceInfoStore()
	}

	state := &Manager{
		nodeName:               config.Flags.NodeName,
		k8sClient:              config.K8sClient,
		defaultInterfacePrefix: config.Flags.DefaultInterfacePrefix,
		cdi:                    cdi,
		deviceInfoStore:        deviceInfoStore,
		allocatable:            allocatable,
		configurationMode:      configurationMode,
		iommuAvailable:         host.GetHelpers().IsIommufdAvailable(),
	}

	return state, nil
}

// GetAllocatableDevices returns the allocatable devices
func (s *Manager) GetAllocatableDevices() drasriovtypes.AllocatableDevices {
	s.inventoryMu.RLock()
	defer s.inventoryMu.RUnlock()
	devices := make(drasriovtypes.AllocatableDevices, len(s.allocatable))
	for name, device := range s.allocatable {
		devices[name] = *device.DeepCopy()
	}
	return devices
}

// normalizeConfigurationMode validates the configured mode and applies defaulting.
func normalizeConfigurationMode(mode string) (string, error) {
	switch {
	case consts.IsStandaloneMode(mode):
		return string(consts.ConfigurationModeStandalone), nil
	case consts.IsMultusMode(mode):
		return string(consts.ConfigurationModeMultus), nil
	default:
		return "", fmt.Errorf("unsupported configuration mode %q, expected %q or %q", mode, consts.ConfigurationModeStandalone, consts.ConfigurationModeMultus)
	}
}

// GetAllocatableDeviceByName returns a discovered allocatable device and whether it exists.
func (s *Manager) GetAllocatableDeviceByName(deviceName string) (resourceapi.Device, bool) {
	s.inventoryMu.RLock()
	defer s.inventoryMu.RUnlock()
	device, exists := s.allocatable[deviceName]
	return *device.DeepCopy(), exists
}

// InspectAndReserveClaim records each VF's original binding and requested
// configuration before any host changes. In standalone mode it also saves
// the CNI configuration resolved for that VF. The caller must hold the pod
// operation lock through interface name selection and reservation.
func (s *Manager) InspectAndReserveClaim(ctx context.Context, store *preparedstate.Store, claim *resourceapi.ResourceClaim) error {
	devices, err := s.resolveReservation(ctx, claim)
	if err != nil {
		return err
	}
	identity, err := s.reservationIdentity(claim, devices)
	if err != nil {
		return err
	}
	podUID := claim.Status.ReservedFor[0].UID
	owner := kubeletplugin.NamespacedObject{NamespacedName: client.ObjectKeyFromObject(claim), UID: claim.UID}
	if !consts.IsStandaloneMode(s.configurationMode) {
		return store.Reserve(identity, owner, podUID, devices)
	}
	return s.reserveStandaloneDevices(store, identity, owner, podUID, devices)
}

// resolveReservation observes the allocation, effective configuration, PCI identity
// and current binding without changing the host. Replay uses the same resolver.
func (s *Manager) resolveReservation(ctx context.Context, claim *resourceapi.ResourceClaim) (drasriovtypes.PreparedDevices, error) {
	if claim == nil || claim.Status.Allocation == nil {
		return nil, errors.New("binding inspection requires an allocated claim")
	}
	if len(claim.Status.ReservedFor) != 1 {
		return nil, fmt.Errorf("binding inspection requires one pod for claim %q", claim.UID)
	}
	podUID := claim.Status.ReservedFor[0].UID
	owner := kubeletplugin.NamespacedObject{NamespacedName: client.ObjectKeyFromObject(claim), UID: claim.UID}
	claimDevices, configs, err := s.claimInputs(ctx, claim)
	if err != nil {
		return nil, fmt.Errorf("read configuration for claim %q: %w", claim.UID, err)
	}

	var devices drasriovtypes.PreparedDevices
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != consts.DriverName {
			continue
		}
		device := claimDevices[result.Device]
		address := device.Attributes[consts.AttributePciAddress].StringValue
		if address == nil || *address == "" {
			return nil, fmt.Errorf("no PCI address for allocated device %q", result.Device)
		}
		driver, err := host.GetHelpers().GetDriverByBusAndDevice(*address)
		if err != nil {
			return nil, fmt.Errorf("inspect original driver for VF %s: %w", *address, err)
		}
		config := configForRequest(configs, result.Request)
		plan, err := s.planDevicePreparation(ctx, claim.Namespace, config, result, claimDevices)
		if err != nil {
			return nil, fmt.Errorf("inspect network configuration for VF %s: %w", *address, err)
		}

		devices = append(devices, &drasriovtypes.PreparedDevice{
			Device:                  s.kubeletDevice(result, claim.UID, podUID),
			DeviceAttributes:        buildMetadataAttributes(device.Attributes, config.IfName),
			IfName:                  config.IfName,
			ClaimNamespacedName:     owner,
			PodUID:                  string(podUID),
			PciAddress:              *address,
			Config:                  config,
			NetAttachDefConfig:      plan.NetAttachDefRawConfig,
			MultusNetwork:           plan.MultusNetwork,
			ShareID:                 (*string)(result.ShareID),
			OriginalDriver:          driver,
			OriginalDriverInspected: true,
			MultusResourceName:      plan.MultusResourceName,
			MultusDeviceID:          plan.MultusDeviceID,
		})
	}
	return devices, nil
}

// reserveStandaloneDevices keeps explicit names and assigns the first unused
// prefix/index pairs. Claims in teardown hold their names until removal.
func (s *Manager) reserveStandaloneDevices(store *preparedstate.Store, identity preparedstate.ReservationIdentity, owner kubeletplugin.NamespacedObject, podUID k8stypes.UID, devices drasriovtypes.PreparedDevices) error {
	claims, err := store.ClaimsForPod(podUID)
	if err != nil {
		return err
	}
	used := make(map[string]bool)
	for _, claim := range claims {
		if claim.ClaimUID == owner.UID {
			return fmt.Errorf("%w: %s", preparedstate.ErrClaimExists, owner.UID)
		}
		for _, device := range claim.Devices {
			if device == nil {
				return fmt.Errorf("claim %q contains a missing VF", claim.ClaimUID)
			}
			used[device.IfName] = true
		}
	}
	// Reserve explicit names first so an earlier unnamed VF cannot take one.
	for _, device := range devices {
		if name := device.IfName; name != "" {
			if used[name] {
				return fmt.Errorf("interface name %q is already reserved in pod %q", name, podUID)
			}
			used[name] = true
		}
	}
	index := 0
	for _, device := range devices {
		if device.IfName != "" {
			continue
		}
		for {
			name := fmt.Sprintf("%s%d", s.defaultInterfacePrefix, index)
			index++
			if !used[name] {
				device.IfName = name
				device.DeviceAttributes[consts.AttributeInterfaceName] = resourceapi.DeviceAttribute{StringValue: &name}
				break
			}
		}
	}
	return store.Reserve(identity, owner, podUID, devices)
}

// kubeletDevice identifies the allocated VF and the two CDI entries kubelet
// passes to the runtime. One entry is for this VF and one is shared by the pod.
func (s *Manager) kubeletDevice(result resourceapi.DeviceRequestAllocationResult, claimUID, podUID k8stypes.UID) drapbv1.Device {
	return drapbv1.Device{
		RequestNames: []string{result.Request},
		PoolName:     result.Pool,
		DeviceName:   result.Device,
		CdiDeviceIds: []string{s.cdi.GetClaimDevices(string(claimUID), result.Device), s.cdi.GetPodSpecName(string(podUID))},
	}
}

// PrepareReservedClaim applies the reserved VF bindings, writes the required
// files, and commits Prepared. The caller serializes this work with teardown.
// If a bind fails, the claim keeps its reservation and preparation can be retried.
func (s *Manager) PrepareReservedClaim(ctx context.Context, store *preparedstate.Store, snapshot preparedstate.ClaimSnapshot) error {
	if err := s.ApplyReservedBindings(store, snapshot); err != nil {
		return err
	}
	return s.FinishReservedPrepare(ctx, store, snapshot)
}

// ApplyReservedBindings applies the driver requests from a committed reservation.
// The caller serializes prepare and teardown for this claim across the read
// and the host operations. No bbolt transaction spans a driver change.
// The record stays Preparing until the remaining artifacts have been created.
func (s *Manager) ApplyReservedBindings(store *preparedstate.Store, snapshot preparedstate.ClaimSnapshot) error {
	record, err := reservationForPhase(store, snapshot, preparedstate.Preparing)
	if err != nil {
		return fmt.Errorf("apply VF bindings: %w", err)
	}
	devices, err := reservedBindingChanges(record)
	if err != nil {
		return fmt.Errorf("apply VF bindings: %w", err)
	}
	for _, device := range devices {
		// BindDeviceDriver also returns the binding observed on this attempt.
		// On a retry it may already be the requested driver. Keep the original
		// binding from the reservation for eventual cleanup.
		if _, err := host.GetHelpers().BindDeviceDriver(device.PciAddress, device.Config); err != nil {
			return fmt.Errorf("apply driver %q to VF %s: %w", device.Config.Driver, device.PciAddress, err)
		}
	}
	return nil
}

// FinishReservedPrepare writes the artifacts for an already-bound claim and
// commits Prepared only after every write succeeds. The caller serializes this
// operation with teardown. A failed write can be retried with the same snapshot.
func (s *Manager) FinishReservedPrepare(ctx context.Context, store *preparedstate.Store, snapshot preparedstate.ClaimSnapshot) error {
	record, err := reservationForPhase(store, snapshot, preparedstate.Preparing)
	if err != nil {
		return fmt.Errorf("finish prepare for claim %q: %w", snapshot.UID(), err)
	}
	if err := s.buildReservedArtifacts(ctx, store, record); err != nil {
		return err
	}
	return store.MarkPrepared(snapshot, record.Devices)
}

// buildReservedArtifacts resolves device nodes and RDMA names for this boot.
func (s *Manager) buildReservedArtifacts(ctx context.Context, store *preparedstate.Store, record *preparedstate.ClaimRecord) error {
	for _, vf := range record.Devices {
		if vf == nil {
			return fmt.Errorf("missing VF in claim %q", record.ClaimUID)
		}
		if vf.Config != nil && vf.Config.Driver == defaultVFDriver {
			driver, err := host.GetHelpers().GetDriverByBusAndDevice(vf.PciAddress)
			if err != nil {
				return err
			}
			if !bindingMatches(vf, driver, false) {
				return fmt.Errorf("default driver did not bind VF %s", vf.PciAddress)
			}
			vf.PreparedDefaultDriver = driver
		}
		if vf.MultusResourceName != "" && vf.MultusDeviceID != "" {
			rdma := strings.Join(host.GetHelpers().GetRDMADevicesForPCI(vf.PciAddress), ",")
			vf.ReservedRDMADevice = &rdma
		}
	}
	return s.refreshReservedArtifacts(ctx, store, record, false)
}

func (s *Manager) refreshReservedArtifacts(ctx context.Context, store *preparedstate.Store, record *preparedstate.ClaimRecord, reuse bool) error {
	if err := s.syncDeviceInfoFilesForPreparedDevices(ctx, record.Devices); err != nil {
		return fmt.Errorf("write device-info for claim %q: %w", record.ClaimUID, err)
	}
	if reuse {
		for _, vf := range record.Devices {
			if vf.ContainerEdits == nil || vf.ContainerEdits.ContainerEdits == nil {
				return fmt.Errorf("claim %q lacks saved CDI edits for VF %s", record.ClaimUID, vf.PciAddress)
			}
		}
		if err := s.cdi.EnsureClaimSpecFile(record.ClaimUID, record.Devices); err != nil {
			return err
		}
	} else if err := s.writeClaimSpec(ctx, record); err != nil {
		return err
	}
	return s.RebuildReservedPodSpec(store, record.PodUID)
}

func restoreBindings(record *preparedstate.ClaimRecord, removed sets.Set[string]) error {
	devices, err := reservedBindingChanges(record)
	if err != nil {
		return fmt.Errorf("restore VF bindings: %w", err)
	}
	helpers := host.GetHelpers()
	for _, device := range devices {
		// A VF recreated at a skipped address has not passed the binding checks.
		if removed.Has(device.PciAddress) {
			continue
		}
		// reservedBindingChanges verified every binding is known, so an empty
		// driver here means the VF was originally unbound.
		originalDriver, _ := device.OriginalBinding()
		if err := helpers.RestoreDeviceDriver(device.PciAddress, originalDriver); err != nil {
			// Nothing can be restored on a VF that has left the host.
			if vfRemoved(device.PciAddress) {
				continue
			}
			return fmt.Errorf("restore original binding for VF %s: %w", device.PciAddress, err)
		}
	}
	return nil
}

// FinishReservedUnprepare restores the detached VFs, removes the claim's files,
// and updates the shared pod spec before releasing the reservation. The caller
// serializes teardown for this claim. A failed step leaves its record for retry.
func (s *Manager) FinishReservedUnprepare(ctx context.Context, store *preparedstate.Store, snapshot preparedstate.ClaimSnapshot) error {
	return s.finishReservedUnprepare(ctx, store, snapshot, nil)
}

func (s *Manager) finishReservedUnprepare(ctx context.Context, store *preparedstate.Store, snapshot preparedstate.ClaimSnapshot, removed sets.Set[string]) error {
	uid := snapshot.UID()
	record, err := detachedReservation(store, snapshot)
	if err != nil {
		return fmt.Errorf("finish teardown for claim %q: %w", uid, err)
	}
	if err := restoreBindings(record, removed); err != nil {
		return err
	}
	if err := s.cleanDeviceInfoFilesForPreparedDevices(ctx, record.Devices); err != nil {
		return fmt.Errorf("clean device-info for claim %q: %w", uid, err)
	}
	if err := s.cdi.DeleteSpecFile(string(uid)); err != nil {
		return fmt.Errorf("remove CDI spec for claim %q: %w", uid, err)
	}
	if err := s.RebuildReservedPodSpec(store, record.PodUID); err != nil {
		return err
	}
	// Keep the reservation until cleanup finishes so a new preparation cannot
	// publish matching device keys while we remove the old status. Once host
	// cleanup succeeds, an unavailable API server must not hold the VFs.
	if len(record.Devices) > 0 && s.k8sClient.Interface != nil {
		statusCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		err := drasriovtypes.UpdateClaimStatusWithRetry(statusCtx, s.k8sClient.ResourceV1().ResourceClaims(record.ClaimNamespace),
			record.ClaimName, uid, consts.Backoff, drasriovtypes.RemovePreparedDeviceStatuses(record.Devices))
		if err != nil && !apierrors.IsNotFound(err) {
			klog.FromContext(ctx).Error(err, "Failed to remove released device status", "claim", uid)
		}
	}
	return store.FinishUnprepare(snapshot)
}

// writeClaimSpec builds all device entries from a private snapshot before writing the file.
func (s *Manager) writeClaimSpec(ctx context.Context, record *preparedstate.ClaimRecord) error {
	if len(record.Devices) == 0 {
		return fmt.Errorf("claim %q has no reserved VFs", record.ClaimUID)
	}
	for _, device := range record.Devices {
		if device == nil || device.Config == nil || device.Device.DeviceName == "" || device.PciAddress == "" || device.DeviceAttributes == nil {
			return fmt.Errorf("claim %q has incomplete CDI device information", record.ClaimUID)
		}
		rdmaCapable := device.DeviceAttributes[consts.AttributeRDMACapable].BoolValue
		config := *device.Config
		if device.MultusNetwork != nil {
			config.NetAttachDefName = device.MultusNetwork.Name
		} else if consts.IsStandaloneMode(s.configurationMode) && config.NetAttachDefName == "" {
			if name := device.DeviceAttributes[consts.AttributeNetAttachDefName].StringValue; name != nil {
				config.NetAttachDefName = *name
			}
		}
		edits, err := s.claimContainerEdits(ctx, device.Device.DeviceName, device.PciAddress, &config, rdmaCapable)
		if err != nil {
			return fmt.Errorf("build CDI edits for VF %s: %w", device.PciAddress, err)
		}
		device.ContainerEdits = &cdiapi.ContainerEdits{ContainerEdits: edits}
	}
	if err := s.cdi.CreateClaimSpecFile(record.ClaimUID, record.Devices); err != nil {
		return fmt.Errorf("write CDI spec for claim %q: %w", record.ClaimUID, err)
	}
	return nil
}

// RebuildReservedPodSpec publishes the PCI addresses of preparing and prepared
// claims. Preparing claims need the shared spec before they can become prepared.
// When all claims are tearing down or gone, retries remove the pod spec.
// The caller must hold the pod operation lock from lookup through file update.
func (s *Manager) RebuildReservedPodSpec(store *preparedstate.Store, podUID k8stypes.UID) error {
	claims, err := store.ClaimsForPod(podUID)
	if err != nil {
		return err
	}
	var addresses []string
	for _, claim := range claims {
		switch claim.Phase {
		case preparedstate.Unpreparing:
			continue
		case preparedstate.Preparing, preparedstate.Prepared:
			if len(claim.Devices) == 0 {
				return fmt.Errorf("claim %q has no reserved VFs", claim.ClaimUID)
			}
		default:
			return fmt.Errorf("claim %q has unknown phase %q", claim.ClaimUID, claim.Phase)
		}
		for _, device := range claim.Devices {
			if device == nil || device.PciAddress == "" {
				return fmt.Errorf("claim %q is missing a VF PCI address", claim.ClaimUID)
			}
			addresses = append(addresses, device.PciAddress)
		}
	}
	if len(addresses) == 0 {
		err = s.cdi.DeleteSpecFile(string(podUID))
	} else {
		err = s.cdi.CreateGlobalPodSpecFile(string(podUID), addresses)
	}
	if err != nil {
		return fmt.Errorf("rebuild CDI spec for pod %q: %w", podUID, err)
	}
	return nil
}

// reservedBindingChanges validates the saved intent before any host operation
// and selects the VFs for which this claim requested a driver change.
func reservedBindingChanges(record *preparedstate.ClaimRecord) (drasriovtypes.PreparedDevices, error) {
	var devices drasriovtypes.PreparedDevices
	for _, device := range record.Devices {
		if device == nil || device.Config == nil || device.PciAddress == "" {
			return nil, fmt.Errorf("claim %q has incomplete VF binding intent", record.ClaimUID)
		}
		if device.Config.Driver == "" {
			continue
		}
		if _, known := device.OriginalBinding(); !known {
			return nil, fmt.Errorf("original driver binding is unknown for VF %s", device.PciAddress)
		}
		devices = append(devices, device)
	}
	return devices, nil
}

// reservationForPhase loads the claim and verifies the caller's snapshot before
// a host operation. The caller serializes operations for the claim through completion.
func reservationForPhase(store *preparedstate.Store, snapshot preparedstate.ClaimSnapshot, phase preparedstate.Phase) (*preparedstate.ClaimRecord, error) {
	record, err := store.Get(snapshot.UID())
	if err != nil {
		return nil, err
	}
	if err := record.CheckSnapshot(snapshot); err != nil {
		return nil, err
	}
	if err := record.RequirePhase(phase); err != nil {
		return nil, err
	}
	return record, nil
}

// detachedReservation requires teardown to have started and all attachments to
// have been removed before restoring drivers or cleaning up device files.
func detachedReservation(store *preparedstate.Store, snapshot preparedstate.ClaimSnapshot) (*preparedstate.ClaimRecord, error) {
	record, err := reservationForPhase(store, snapshot, preparedstate.Unpreparing)
	if err != nil {
		return nil, err
	}
	if err := record.RequireNoAttachments(); err != nil {
		return nil, err
	}
	return record, nil
}

// configForRequest resolves the request's effective configuration for inspection and apply.
func configForRequest(configs map[string]*configapi.VfConfig, request string) *configapi.VfConfig {
	config := configs[request]
	if config == nil {
		config = configs[""]
	}
	if config == nil {
		config = configapi.DefaultVfConfig()
	}
	config.Normalize()
	return config
}

// planDevicePreparation resolves a VF's network inputs without changing its host state.
func (s *Manager) planDevicePreparation(ctx context.Context, namespace string, config *configapi.VfConfig, result resourceapi.DeviceRequestAllocationResult, claimDevices drasriovtypes.AllocatableDevices) (drasriovtypes.DevicePreparation, error) {
	logger := klog.FromContext(ctx).WithName("planDevicePreparation")
	device, exist := claimDevices[result.Device]
	if !exist {
		return drasriovtypes.DevicePreparation{}, fmt.Errorf("device %s not found in allocatable devices", result.Device)
	}
	multusResourceName, multusDeviceID := s.deviceInfoIdentity(logger, device.Attributes)
	network, err := s.resolveMultusNetwork(ctx, namespace, device, config, multusResourceName, multusDeviceID)
	if err != nil {
		return drasriovtypes.DevicePreparation{}, fmt.Errorf("resolve network for %s: %w", result.Device, err)
	}

	pciAddress := *device.Attributes[consts.AttributePciAddress].StringValue
	netAttachDefName := config.NetAttachDefName
	if network != nil {
		netAttachDefName = network.Name
	}

	var netAttachDefRawConfig string
	// if in standalone mode, we get the net attach def raw config and add the deviceID (PCI address) to it
	if consts.IsStandaloneMode(s.configurationMode) {
		netAttachDefNamespace := cmp.Or(config.NetAttachDefNamespace, namespace)
		if netAttachDefName == "" {
			// The VfConfig names no NAD: fall back to the administrator's device
			// attributes, like the automatic Multus attachment does. The
			// namespace attribute is optional and defaults to the claim's.
			if name, hasName := device.Attributes[consts.AttributeNetAttachDefName]; hasName && name.StringValue != nil && *name.StringValue != "" {
				netAttachDefName = *name.StringValue
				netAttachDefNamespace = namespace

				if ns, hasNamespace := device.Attributes[consts.AttributeNetAttachDefNamespace]; hasNamespace && ns.StringValue != nil && *ns.StringValue != "" {
					netAttachDefNamespace = *ns.StringValue
				}
			}
		}

		netAttachDefRawConfig, err = s.getNetAttachDefRawConfig(ctx, netAttachDefNamespace, netAttachDefName)
		if err != nil {
			return drasriovtypes.DevicePreparation{}, fmt.Errorf("error getting net attach def raw config: %w", err)
		}

		// add to sriov-cni compatible netconf the deviceID (PCI address)
		netAttachDefRawConfig, err = drasriovtypes.AddDeviceIDToNetConf(netAttachDefRawConfig, pciAddress)
		if err != nil {
			return drasriovtypes.DevicePreparation{}, fmt.Errorf("error converting net attach def config to sriov-cni format: %w", err)
		}
	}

	return drasriovtypes.DevicePreparation{
		NetAttachDefRawConfig: netAttachDefRawConfig,
		MultusNetwork:         network,
		MultusResourceName:    multusResourceName,
		MultusDeviceID:        multusDeviceID,
	}, nil
}

// claimContainerEdits resolves a VF's environment and device nodes after binding,
// when the host exposes the VFIO or RDMA devices available to the container.
func (s *Manager) claimContainerEdits(ctx context.Context, deviceName, pciAddress string, config *configapi.VfConfig, rdmaCapable *bool) (*cdispec.ContainerEdits, error) {
	logger := klog.FromContext(ctx)
	// Load the modules that provide the requested vhost device nodes.
	if config.AddVhostMount {
		if err := host.GetHelpers().EnsureVhostModulesLoaded(); err != nil {
			return nil, fmt.Errorf("failed to ensure vhost modules are loaded: %w", err)
		}
	}

	// create environment variables
	envs := []string{
		fmt.Sprintf("SRIOVNETWORK_VF_DEVICE_%s=%s", strings.ReplaceAll(deviceName, "-", "_"), pciAddress),
		fmt.Sprintf("SRIOVNETWORK_NET_ATTACH_DEF_NAME=%s", config.NetAttachDefName),
	}

	// Prepare device nodes slice for potential VFIO devices
	var deviceNodes []*cdispec.DeviceNode

	// If device is bound to vfio-pci, add VFIO device nodes
	if config.Driver == "vfio-pci" {
		devFileHost, devFileContainer, err := host.GetHelpers().GetVFIODeviceFile(pciAddress)
		if err != nil {
			return nil, fmt.Errorf("error getting VFIO device file for device %s: %w", pciAddress, err)
		}

		// Add VFIO device node
		deviceNodes = append(deviceNodes, &cdispec.DeviceNode{
			Path:     devFileContainer,
			HostPath: devFileHost,
			Type:     "c", // character device
		})

		// Also add /dev/vfio/vfio (VFIO container device) if it exists
		vfioContainerPath := "/dev/vfio/vfio"
		deviceNodes = append(deviceNodes, &cdispec.DeviceNode{
			Path:     vfioContainerPath,
			HostPath: vfioContainerPath,
			Type:     "c", // character device
		})

		// Add VFIO cdev device node and /dev/iommu for iommufd-capable kernels.
		// The cdev is only useful to a workload when /dev/iommu is also present,
		// so both are gated on iommuAvailable, which is checked once at driver
		// startup (its value only changes on host reboot, not per allocation).
		var cdevPath string
		if s.iommuAvailable {
			cdevPath, err = host.GetHelpers().GetVFIOCdevPath(pciAddress)
			if err != nil {
				return nil, fmt.Errorf("error getting VFIO cdev for device %s: %w", pciAddress, err)
			}
			if cdevPath != "" {
				deviceNodes = append(deviceNodes, &cdispec.DeviceNode{
					Path:     cdevPath,
					HostPath: cdevPath,
					Type:     "c",
				})
			}

			deviceNodes = append(deviceNodes, &cdispec.DeviceNode{
				Path:     "/dev/iommu",
				HostPath: "/dev/iommu",
				Type:     "c",
			})
		}

		envs = append(envs, fmt.Sprintf("SRIOVNETWORK_%s_VFIO_DEVICE=%s", strings.ReplaceAll(deviceName, "-", "_"), devFileContainer))
		logger.V(2).Info("Added VFIO device nodes for device", "device", pciAddress,
			"hostPath", devFileHost, "containerPath", devFileContainer,
			"cdevPath", cdevPath, "iommuAvailable", s.iommuAvailable)
	}

	// if addVhostMount is true, we add a volume mount for the vhost device
	if config.AddVhostMount {
		deviceNodes = append(deviceNodes, &cdispec.DeviceNode{
			Path:     "/dev/vhost-net",
			HostPath: "/dev/vhost-net",
			Type:     "c", // character device
		})
		deviceNodes = append(deviceNodes, &cdispec.DeviceNode{
			Path:     "/dev/net/tun",
			HostPath: "/dev/net/tun",
			Type:     "c", // character device
		})
	}

	// Add RDMA character devices if applicable
	rdmaDeviceNodes, rdmaEnvs, err := s.handleRDMADevice(ctx, rdmaCapable, pciAddress, deviceName)
	if err != nil {
		return nil, fmt.Errorf("error handling RDMA device: %w", err)
	}
	deviceNodes = append(deviceNodes, rdmaDeviceNodes...)
	envs = append(envs, rdmaEnvs...)

	return &cdispec.ContainerEdits{
		Env:         envs,
		DeviceNodes: deviceNodes,
	}, nil
}

// handleRDMADevice handles RDMA device configuration and returns device nodes, environment variables, or an error
func (s *Manager) handleRDMADevice(ctx context.Context, rdmaCapable *bool, pciAddress, deviceName string) ([]*cdispec.DeviceNode, []string, error) {
	logger := klog.FromContext(ctx).WithName("handleRDMADevice")

	// Check if device is RDMA capable
	if rdmaCapable == nil || !*rdmaCapable {
		return nil, nil, nil
	}

	var deviceNodes []*cdispec.DeviceNode
	var envs []string

	rdmaDevices := host.GetHelpers().GetRDMADevicesForPCI(pciAddress)

	if len(rdmaDevices) == 0 {
		logger.V(2).Info("No RDMA devices found for PCI address (device may be bound to vfio-pci)", "device", pciAddress)
		return nil, nil, nil
	}

	if len(rdmaDevices) > 1 {
		return nil, nil, fmt.Errorf("expected exactly one RDMA device for PCI address %s, but found %d: %v", pciAddress, len(rdmaDevices), rdmaDevices)
	}

	rdmaDevice := rdmaDevices[0]
	logger.V(2).Info("Device is RDMA capable, adding RDMA character devices",
		"device", pciAddress, "rdmaDevice", rdmaDevice)

	// Get character devices for this RDMA device
	charDevices, err := host.GetHelpers().GetRDMACharDevices(rdmaDevice)
	if err != nil {
		logger.Error(err, "Failed to get RDMA character devices",
			"device", pciAddress, "rdmaDevice", rdmaDevice)
		return nil, nil, err
	}

	if len(charDevices) == 0 {
		logger.V(2).Info("No RDMA character devices found",
			"device", pciAddress, "rdmaDevice", rdmaDevice)
		return nil, nil, fmt.Errorf("no RDMA character devices found for RDMA device %s (PCI: %s)", rdmaDevice, pciAddress)
	}

	// Use RDMA device name in env var key to support multiple RDMA devices
	devicePrefix := strings.ReplaceAll(deviceName, "-", "_")

	// Add each character device to the CDI spec
	for _, charDev := range charDevices {
		deviceNodes = append(deviceNodes, &cdispec.DeviceNode{
			Path:     charDev,
			HostPath: charDev,
			Type:     "c", // character device
		})

		// Add environment variable for each character device type
		// Include RDMA device name to avoid collisions with multiple RDMA devices
		switch {
		case strings.HasPrefix(filepath.Base(charDev), "uverbs"):
			envs = append(envs, fmt.Sprintf("SRIOVNETWORK_%s_RDMA_UVERB=%s", devicePrefix, charDev))
		case strings.HasPrefix(filepath.Base(charDev), "umad"):
			envs = append(envs, fmt.Sprintf("SRIOVNETWORK_%s_RDMA_UMAD=%s", devicePrefix, charDev))
		case strings.HasPrefix(filepath.Base(charDev), "issm"):
			envs = append(envs, fmt.Sprintf("SRIOVNETWORK_%s_RDMA_ISSM=%s", devicePrefix, charDev))
		case filepath.Base(charDev) == "rdma_cm":
			envs = append(envs, fmt.Sprintf("SRIOVNETWORK_%s_RDMA_CM=%s", devicePrefix, charDev))
		}
	}

	logger.V(2).Info("Added RDMA character devices for device",
		"device", pciAddress, "rdmaDevice", rdmaDevice, "charDevices", charDevices, "envs", envs)

	// Add RDMA device name to environment variables
	envs = append(envs, fmt.Sprintf("SRIOVNETWORK_%s_RDMA_DEVICE=%s",
		devicePrefix, rdmaDevice))

	return deviceNodes, envs, nil
}

// resolveMultusNetwork resolves the NAD an automatically attached VF is
// published on, before binding the VF or checkpointing it.
//
// In MULTUS mode, only VFs that carry the Multus
// resource-name and device-ID identity participate. Their NAD comes from the
// VfConfig (DeviceClass or claim) or, when that names none, from the
// administrator's device attributes; when both are set they must agree. VFs
// without the Multus identity - and networks that do not use a resource-name
// annotation - are skipped and keep their ordinary behavior.
func (s *Manager) resolveMultusNetwork(ctx context.Context, namespace string, device resourceapi.Device, config *configapi.VfConfig, resourceName, deviceID string) (*drasriovtypes.MultusNetwork, error) {
	if !consts.IsMultusMode(s.configurationMode) {
		return nil, nil
	}

	if resourceName == "" || deviceID == "" {
		return nil, nil
	}

	ref := client.ObjectKey{Namespace: cmp.Or(config.NetAttachDefNamespace, namespace), Name: config.NetAttachDefName}

	name, hasName := device.Attributes[consts.AttributeNetAttachDefName]
	ns, hasNamespace := device.Attributes[consts.AttributeNetAttachDefNamespace]
	if hasName || hasNamespace {
		if name.StringValue == nil || *name.StringValue == "" {
			return nil, fmt.Errorf("device attributes must specify a non-empty NAD name")
		}
		// The namespace attribute is optional and defaults to the claim's namespace.
		mapped := client.ObjectKey{Namespace: namespace, Name: *name.StringValue}
		if ns.StringValue != nil && *ns.StringValue != "" {
			mapped.Namespace = *ns.StringValue
		}

		if ref.Name != "" && ref != mapped {
			return nil, fmt.Errorf("DeviceClass network %s conflicts with device network %s", ref, mapped)
		}
		ref = mapped
	}

	if ref.Name == "" {
		// No NAD is configured for this VF: leave its attachment to the Pod's
		// own networks annotation.
		return nil, nil
	}
	nad := &netattdefv1.NetworkAttachmentDefinition{}
	if err := s.k8sClient.Get(ctx, ref, nad); err != nil {
		return nil, fmt.Errorf("get NAD %s: %w", ref, err)
	}

	if !nad.DeletionTimestamp.IsZero() || nad.Annotations[consts.MultusResourceNameAnnotation] != resourceName {
		return nil, fmt.Errorf("NAD %s must be active and advertise %s=%s", ref, consts.MultusResourceNameAnnotation, resourceName)
	}

	klog.FromContext(ctx).V(2).Info("Resolved automatic Multus network", "device", device.Name, "nad", klog.KObj(nad))
	return &drasriovtypes.MultusNetwork{Name: nad.Name, Namespace: nad.Namespace}, nil
}

func (s *Manager) getNetAttachDefRawConfig(ctx context.Context, namespace string, netAttachDefName string) (string, error) {
	// Get the net attach def information
	netAttachDef := &netattdefv1.NetworkAttachmentDefinition{}
	err := s.k8sClient.Get(ctx, client.ObjectKey{
		Name:      netAttachDefName,
		Namespace: namespace,
	}, netAttachDef)
	if err != nil {
		return "", fmt.Errorf("error getting net attach def for net attach def %s/%s: %w", namespace, netAttachDefName, err)
	}
	return netAttachDef.Spec.Config, nil
}

// GetAdvertisedDevices returns only devices that are matched by a policy.
func (s *Manager) GetAdvertisedDevices() drasriovtypes.AllocatableDevices {
	s.inventoryMu.RLock()
	defer s.inventoryMu.RUnlock()
	result := make(drasriovtypes.AllocatableDevices, len(s.policyAttrKeys))
	for name := range s.policyAttrKeys {
		if device, exists := s.allocatable[name]; exists {
			result[name] = *device.DeepCopy()
		}
	}
	return result
}

// UpdatePolicyDevices updates the set of advertised devices and their policy-applied attributes.
// Keys in policyDevices are device names matched by policies (these will be advertised).
// Values are additional attributes from resolved DeviceAttributes objects.
// Devices not in the map have their policy-set attributes cleared and are excluded from advertisement.
func (s *Manager) UpdatePolicyDevices(ctx context.Context, policyDevices map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute) error {
	logger := klog.FromContext(ctx).WithName("UpdatePolicyDevices")
	logger.V(2).Info("Updating policy devices", "policyDeviceCount", len(policyDevices))

	s.inventoryMu.Lock()
	changesMade := false

	// Clear policy attributes from devices no longer in the policy set
	for deviceName := range s.policyAttrKeys {
		if _, stillMatched := policyDevices[deviceName]; !stillMatched {
			if s.clearPolicyAttributes(deviceName) {
				changesMade = true
				logger.V(3).Info("Cleared policy attributes for unadvertised device", "deviceName", deviceName)
			}
		}
	}

	// Detect advertised set changes
	if !changesMade {
		if len(policyDevices) != len(s.policyAttrKeys) {
			changesMade = true
		} else {
			for name := range policyDevices {
				if _, ok := s.policyAttrKeys[name]; !ok {
					changesMade = true
					break
				}
			}
		}
	}

	// Apply policy attributes to matched devices
	for deviceName, attrs := range policyDevices {
		device, exists := s.allocatable[deviceName]
		if !exists {
			continue
		}

		if device.Attributes == nil {
			device.Attributes = make(map[resourceapi.QualifiedName]resourceapi.DeviceAttribute)
		}

		// Track new policy attribute keys for this device
		newKeys := make(map[resourceapi.QualifiedName]bool, len(attrs))
		for key, val := range attrs {
			// Protect built-in discovery attributes from override
			if consts.ReservedAttributes[key] {
				logger.Info("WARNING: skipping policy attribute that collides with a built-in discovery attribute",
					"deviceName", deviceName, "key", key)
				continue
			}
			newKeys[key] = true
			if existing, ok := device.Attributes[key]; !ok || !deviceAttributeEqual(existing, val) {
				device.Attributes[key] = val
				changesMade = true
				logger.V(3).Info("Set policy attribute", "deviceName", deviceName, "key", key)
			}
		}

		// Clear old policy attributes that are no longer in the new set
		if oldKeys, ok := s.policyAttrKeys[deviceName]; ok {
			for oldKey := range oldKeys {
				if !newKeys[oldKey] {
					delete(device.Attributes, oldKey)
					changesMade = true
					logger.V(3).Info("Cleared stale policy attribute", "deviceName", deviceName, "key", oldKey)
				}
			}
		}

		s.allocatable[deviceName] = device
		if s.policyAttrKeys == nil {
			s.policyAttrKeys = make(map[string]map[resourceapi.QualifiedName]bool)
		}
		s.policyAttrKeys[deviceName] = newKeys
	}

	total, advertised := len(s.allocatable), len(s.policyAttrKeys)
	callback := s.republishCallback
	s.inventoryMu.Unlock()
	if !changesMade {
		logger.V(2).Info("No changes to policy devices")
		return nil
	}

	logger.Info("Policy devices updated", "totalDevices", total, "advertisedDevices", advertised)
	if callback != nil {
		if err := callback(ctx); err != nil {
			logger.Error(err, "Failed to republish resources after policy update")
			return fmt.Errorf("failed to republish resources: %w", err)
		}
	}

	return nil
}

// clearPolicyAttributes removes all policy-set attributes from a device.
func (s *Manager) clearPolicyAttributes(deviceName string) bool {
	oldKeys, ok := s.policyAttrKeys[deviceName]
	if !ok || len(oldKeys) == 0 {
		delete(s.policyAttrKeys, deviceName)
		return false
	}

	device, exists := s.allocatable[deviceName]
	if !exists {
		delete(s.policyAttrKeys, deviceName)
		return false
	}

	for key := range oldKeys {
		delete(device.Attributes, key)
	}
	s.allocatable[deviceName] = device
	delete(s.policyAttrKeys, deviceName)
	return true
}

func deviceAttributeEqual(a, b resourceapi.DeviceAttribute) bool {
	return reflect.DeepEqual(a, b)
}

func cloneDeviceAttributes(attrs map[resourceapi.QualifiedName]resourceapi.DeviceAttribute) map[string]resourceapi.DeviceAttribute {
	if len(attrs) == 0 {
		return nil
	}
	cloned := make(map[string]resourceapi.DeviceAttribute, len(attrs))
	for key, value := range attrs {
		cloned[string(key)] = value
	}
	return cloned
}

func buildMetadataAttributes(attrs map[resourceapi.QualifiedName]resourceapi.DeviceAttribute, ifName string) map[string]resourceapi.DeviceAttribute {
	metadataAttributes := cloneDeviceAttributes(attrs)
	if ifName == "" {
		return metadataAttributes
	}

	if metadataAttributes == nil {
		metadataAttributes = make(map[string]resourceapi.DeviceAttribute, 1)
	}
	ifNameValue := ifName
	metadataAttributes[consts.AttributeInterfaceName] = resourceapi.DeviceAttribute{
		StringValue: &ifNameValue,
	}
	return metadataAttributes
}

// SetRepublishCallback sets the callback function to trigger resource republishing
func (s *Manager) SetRepublishCallback(callback func(context.Context) error) {
	s.inventoryMu.Lock()
	defer s.inventoryMu.Unlock()
	s.republishCallback = callback
}

func (s *Manager) claimInputs(ctx context.Context, claim *resourceapi.ResourceClaim) (drasriovtypes.AllocatableDevices, map[string]*configapi.VfConfig, error) {
	logger := klog.FromContext(ctx)
	allocation := claim.Status.Allocation.Devices
	// Resolve eligibility and prepare from the same snapshot of the allocated VFs.
	claimDevices := make(drasriovtypes.AllocatableDevices, len(allocation.Results))
	s.inventoryMu.RLock()
	for _, result := range allocation.Results {
		if device, ok := s.allocatable[result.Device]; ok && result.Driver == consts.DriverName {
			claimDevices[result.Device] = *device.DeepCopy()
		}
	}
	s.inventoryMu.RUnlock()

	eligibleRequests := sets.New[string]()
	if consts.IsMultusMode(s.configurationMode) {
		for _, result := range allocation.Results {
			if result.Driver != consts.DriverName {
				continue
			}
			if resource, _ := s.deviceInfoIdentity(logger, claimDevices[result.Device].Attributes); resource != "" {
				eligibleRequests.Insert(result.Request)
			}
		}
	}

	configs, err := getMapOfOpaqueDeviceConfigForDevice(ctx, configapi.Decoder, allocation.Config, eligibleRequests, allocation.Results, claim.Namespace)
	return claimDevices, configs, err
}

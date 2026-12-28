package devicestate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"strings"
	"sync"

	resourceapi "k8s.io/api/resource/v1"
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
	drasriovtypes "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// Manager tracks discovered SR-IOV devices and manages claim prepare/unprepare lifecycle.
type Manager struct {
	// devicesMu protects allocatable, policyAttrKeys, and republishCallback.
	devicesMu              sync.RWMutex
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
	s.devicesMu.RLock()
	defer s.devicesMu.RUnlock()
	return maps.Clone(s.allocatable)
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
	s.devicesMu.RLock()
	defer s.devicesMu.RUnlock()
	device, exists := s.allocatable[deviceName]
	return device, exists
}

// PrepareDevicesForClaim prepares the devices for a given claim
// It will return the prepared devices for the claim
func (s *Manager) PrepareDevicesForClaim(ctx context.Context, ifNameIndex *int, claim *resourceapi.ResourceClaim) (drasriovtypes.PreparedDevices, error) {
	return s.PrepareDevicesForClaimWithCheckpoint(ctx, ifNameIndex, claim, nil)
}

// PrepareDevicesForClaimWithCheckpoint prepares the devices and their artifacts for a claim.
// If supplied, checkpointFunc must persist the devices it receives as pending cleanup.
// It receives the original driver records before each bind and the full prepared devices
// before artifacts are written. After the first successful checkpoint, the caller owns rollback.
func (s *Manager) PrepareDevicesForClaimWithCheckpoint(ctx context.Context, ifNameIndex *int, claim *resourceapi.ResourceClaim, checkpointFunc func(drasriovtypes.PreparedDevices) error) (drasriovtypes.PreparedDevices, error) {
	logger := klog.FromContext(ctx).WithName("PrepareDevicesForClaim")

	allocation := claim.Status.Allocation.Devices
	// Resolve eligibility and prepare from the same snapshot of the allocated VFs.
	claimDevices := make(drasriovtypes.AllocatableDevices, len(allocation.Results))
	s.devicesMu.RLock()
	for _, result := range allocation.Results {
		if device, ok := s.allocatable[result.Device]; ok && result.Driver == consts.DriverName {
			claimDevices[result.Device] = device
		}
	}
	s.devicesMu.RUnlock()

	eligibleRequests := sets.New[string]()
	if consts.IsMultusMode(s.configurationMode) {
		for _, result := range allocation.Results {
			if result.Driver != consts.DriverName {
				continue
			}
			if _, _, eligible := extractMultusDeviceInfoAttrs(logger, claimDevices[result.Device].Attributes); eligible {
				eligibleRequests.Insert(result.Request)
			}
		}
	}

	resultsConfig, err := getMapOfOpaqueDeviceConfigForDevice(ctx, configapi.Decoder, allocation.Config, eligibleRequests, allocation.Results, claim.Namespace)
	if err != nil {
		logger.Error(err, "failed to create map of opaque device config for device", "claim", *claim)
		return nil, fmt.Errorf("error creating map of opaque device config for device: %v", err)
	}

	preparedDevices, err := s.prepareDevices(ctx, ifNameIndex, claim, resultsConfig, claimDevices, checkpointFunc)
	if err != nil {
		logger.Error(err, "Prepare failed", "claim", *claim)
		return nil, fmt.Errorf("prepare failed: %v", err)
	}
	if len(preparedDevices) == 0 {
		logger.Error(fmt.Errorf("no prepared devices found for claim"), "Prepare failed", "claim", *claim)
		return nil, fmt.Errorf("no prepared devices found for claim")
	}

	checkpointed := false
	if checkpointFunc != nil {
		for _, device := range preparedDevices {
			if device.Config.Driver != "" {
				if err := checkpointFunc(preparedDevices); err != nil {
					return nil, fmt.Errorf("checkpoint prepared devices before creating artifacts: %w", err)
				}
				checkpointed = true
				break
			}
		}
	}

	if err = s.syncDeviceInfoFilesForPreparedDevicesIfNeeded(ctx, preparedDevices); err != nil {
		if checkpointed {
			return nil, fmt.Errorf("unable to create device-info files for claim: %w", err)
		}

		rollbackErrs := []error{fmt.Errorf("unable to create device-info files for claim: %v", err)}
		if cleanupErr := s.cleanDeviceInfoFilesForPreparedDevicesIfNeeded(ctx, preparedDevices); cleanupErr != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("cleanup after device-info sync failure failed: %w", cleanupErr))
		}
		if rollbackErr := s.unprepareDevices(preparedDevices); rollbackErr != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("rollback failed: %w", rollbackErr))
		}
		return nil, errors.Join(rollbackErrs...)
	}

	if err = s.cdi.CreateClaimSpecFile(preparedDevices); err != nil {
		if checkpointed {
			return nil, fmt.Errorf("unable to create CDI spec file for claim: %w", err)
		}

		rollbackErrs := []error{fmt.Errorf("unable to create CDI spec file for claim: %v", err)}
		if cleanupErr := s.cleanDeviceInfoFilesForPreparedDevicesIfNeeded(ctx, preparedDevices); cleanupErr != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("cleanup after CDI spec failure failed: %w", cleanupErr))
		}
		if rollbackErr := s.unprepareDevices(preparedDevices); rollbackErr != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("rollback failed: %w", rollbackErr))
		}
		return nil, errors.Join(rollbackErrs...)
	}

	return preparedDevices, nil
}

func (s *Manager) prepareDevices(ctx context.Context, ifNameIndex *int,
	claim *resourceapi.ResourceClaim,
	resultsConfig map[string]*configapi.VfConfig, claimDevices drasriovtypes.AllocatableDevices,
	checkpointFunc func(drasriovtypes.PreparedDevices) error) (drasriovtypes.PreparedDevices, error) {
	logger := klog.FromContext(ctx).WithName("prepareDevices")
	// Resolve all network inputs before touching hardware, so an invalid NAD
	// cannot require rolling back a VF already bound for this claim.
	var plans []drasriovtypes.DevicePreparation
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != consts.DriverName {
			continue
		}

		config, ok := resultsConfig[result.Request]
		if !ok {
			config, ok = resultsConfig[""]
		}
		if !ok {
			config = configapi.DefaultVfConfig()
		}

		// make changes if needed
		config.Normalize()

		plan, err := s.planDevicePreparation(ctx, claim.Namespace, config, result, claimDevices)
		if err != nil {
			return nil, fmt.Errorf("error applying config on device: %w", err)
		}
		plans = append(plans, plan)
	}

	preparedDevices := make(drasriovtypes.PreparedDevices, 0, len(plans))
	var driverChanges drasriovtypes.PreparedDevices
	for _, plan := range plans {
		vfAttributesOwned := consts.IsStandaloneMode(s.configurationMode) && plan.Config.VF != nil
		var saved *drasriovtypes.PreparedDevice
		if checkpointFunc != nil && (plan.Config.Driver != "" || vfAttributesOwned) {
			saved = &drasriovtypes.PreparedDevice{
				PciAddress: plan.PCIAddress,
				Config:     plan.Config,
			}
			if plan.Config.Driver != "" {
				originalDriver, err := host.GetHelpers().GetDriverByBusAndDevice(plan.PCIAddress)
				if err != nil {
					return nil, fmt.Errorf("read original driver for device %s: %w", plan.PCIAddress, err)
				}
				saved.OriginalDriver = originalDriver
			}
			if vfAttributesOwned {
				pfName, vfIndex, err := resolveVFTargetFromQualified(plan.Device.Attributes)
				if err != nil {
					return nil, fmt.Errorf("resolve VF attributes target for device %s: %w", plan.PCIAddress, err)
				}
				original, err := host.GetHelpers().SnapshotVFAttributes(pfName, vfIndex, plan.Config.VF)
				if err != nil {
					return nil, fmt.Errorf("snapshot VF attributes for device %s: %w", plan.PCIAddress, err)
				}
				saved.NativeVFAttributesOwned = true
				saved.OriginalVFConfig = original
				saved.DeviceAttributes = buildMetadataAttributes(plan.Device.Attributes, "")
			}
			driverChanges = append(driverChanges, saved)
			if err := checkpointFunc(driverChanges); err != nil {
				return nil, fmt.Errorf("checkpoint prepare state for device %s: %w", plan.PCIAddress, err)
			}
		}

		preparedDevice, err := s.applyConfigOnDevice(ctx, ifNameIndex, claim, plan, saved == nil)
		if err != nil {
			logger.Error(err, "error applying config on device", "config", plan.Config, "result", plan.Result)
			if checkpointFunc == nil {
				if rollbackErr := s.unprepareDevices(preparedDevices); rollbackErr != nil {
					return nil, fmt.Errorf("error applying config on device: %v; rollback failed: %v", err, rollbackErr)
				}
			}
			return nil, fmt.Errorf("error applying config on device: %v", err)
		}
		if saved != nil {
			preparedDevice.OriginalDriver = saved.OriginalDriver
			if saved.NativeVFAttributesOwned {
				preparedDevice.NativeVFAttributesOwned = true
				preparedDevice.OriginalVFConfig = saved.OriginalVFConfig
			}
		}

		preparedDevices = append(preparedDevices, preparedDevice)
	}

	logger.V(3).Info("Prepared devices", "preparedDevices", preparedDevices)
	return preparedDevices, nil
}

// planDevicePreparation resolves a VF's network inputs without changing its host state.
func (s *Manager) planDevicePreparation(ctx context.Context, namespace string, config *configapi.VfConfig, result resourceapi.DeviceRequestAllocationResult, claimDevices drasriovtypes.AllocatableDevices) (drasriovtypes.DevicePreparation, error) {
	logger := klog.FromContext(ctx).WithName("planDevicePreparation")
	device, exist := claimDevices[result.Device]
	if !exist {
		return drasriovtypes.DevicePreparation{}, fmt.Errorf("device %s not found in allocatable devices", result.Device)
	}
	// Reject unsupported native options before persisting cleanup metadata or
	// binding a driver. MULTUS leaves VF configuration to its CNI plugin.
	if consts.IsStandaloneMode(s.configurationMode) && config.VF != nil {
		if linkType := device.Attributes[consts.AttributeLinkType].StringValue; linkType != nil {
			if err := config.VF.ValidateLinkType(*linkType); err != nil {
				return drasriovtypes.DevicePreparation{}, fmt.Errorf("cannot configure native VF attributes for device %s: %w", result.Device, err)
			}
		}
	}
	// if in multus mode, we try to get the multus resource name and device ID from the device attributes
	var multusResourceName string
	var multusDeviceID string
	if consts.IsMultusMode(s.configurationMode) {
		var hasMultusDeviceInfo bool
		multusResourceName, multusDeviceID, hasMultusDeviceInfo = extractMultusDeviceInfoAttrs(logger, device.Attributes)
		if !hasMultusDeviceInfo {
			logger.V(2).Info("Required Multus device-info attributes are missing or invalid for this allocation; device-info file generation will be skipped for this device",
				"deviceName", result.Device)
		}
	}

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
		if config.VF != nil {
			netAttachDefRawConfig, err = drasriovtypes.RemoveOwnedVFAttributesFromNetConf(netAttachDefRawConfig, config.VF)
			if err != nil {
				return drasriovtypes.DevicePreparation{}, fmt.Errorf("error removing DRA-owned VF attributes from sriov-cni config: %w", err)
			}
		}
	}

	return drasriovtypes.DevicePreparation{
		Result:                result,
		Device:                device,
		Config:                config,
		PCIAddress:            pciAddress,
		NetAttachDefName:      netAttachDefName,
		NetAttachDefRawConfig: netAttachDefRawConfig,
		MultusNetwork:         network,
		MultusResourceName:    multusResourceName,
		MultusDeviceID:        multusDeviceID,
	}, nil
}

func (s *Manager) applyConfigOnDevice(ctx context.Context, ifNameIndex *int, claim *resourceapi.ResourceClaim, plan drasriovtypes.DevicePreparation, restoreOnError bool) (*drasriovtypes.PreparedDevice, error) {
	logger := klog.FromContext(ctx).WithName("applyConfigOnDevice")
	logger.V(3).Info("Applying config on device", "config", plan.Config, "result", plan.Result)

	// Bind device to driver if specified in config
	originalDriver, err := host.GetHelpers().BindDeviceDriver(plan.PCIAddress, plan.Config)
	if err != nil {
		return nil, fmt.Errorf("error binding device %s to driver: %w", plan.PCIAddress, err)
	}
	restoreDriverOnError := func(cause error) error {
		if !restoreOnError || plan.Config.Driver == "" {
			return cause
		}
		if restoreErr := host.GetHelpers().RestoreDeviceDriver(plan.PCIAddress, originalDriver); restoreErr != nil {
			return fmt.Errorf("%w; additionally failed to restore original driver for device %s: %v", cause, plan.PCIAddress, restoreErr)
		}
		return cause
	}
	var configuredVFPFName string
	var configuredVFIndex *int
	var originalVFConfig *configapi.VFLinkConfig
	rollbackOnError := func(cause error) error {
		if originalVFConfig != nil {
			if resetErr := resetVFAttributesAtTarget(logger, plan.PCIAddress, configuredVFPFName, configuredVFIndex, originalVFConfig); resetErr != nil {
				cause = fmt.Errorf("%w; additionally failed to reset native VF attributes: %v", cause, resetErr)
			}
		}
		return restoreDriverOnError(cause)
	}

	// Ensure that the kernel module are loaded if the user request vhost mounts
	if plan.Config.AddVhostMount {
		if err := host.GetHelpers().EnsureVhostModulesLoaded(); err != nil {
			return nil, restoreDriverOnError(fmt.Errorf("failed to ensure vhost modules are loaded: %w", err))
		}
	}

	// Apply native VF link attributes (vlan/spoofchk/trust/rate/link_state) via
	// netlink. This is only done in STANDALONE mode; in MULTUS mode sriov-cni owns
	// VF configuration and applying it here would conflict.
	if consts.IsStandaloneMode(s.configurationMode) && plan.Config.VF != nil {
		pfName, vfIndex, err := resolveVFTargetFromQualified(plan.Device.Attributes)
		if err != nil {
			return nil, rollbackOnError(fmt.Errorf("cannot configure VF attributes: %w", err))
		}
		logger.V(2).Info("Configuring native VF attributes", "pf", pfName, "vf", *vfIndex)
		configuredVFPFName = pfName
		configuredVFIndex = vfIndex
		original, err := host.GetHelpers().ConfigureVF(pfName, vfIndex, plan.Config.VF)
		if err != nil {
			return nil, rollbackOnError(fmt.Errorf("failed to configure VF attributes on %s vf %d: %w", pfName, *vfIndex, err))
		}
		originalVFConfig = original
	}

	// create environment variables
	envs := []string{
		fmt.Sprintf("SRIOVNETWORK_VF_DEVICE_%s=%s", strings.ReplaceAll(plan.Result.Device, "-", "_"), plan.PCIAddress),
		fmt.Sprintf("SRIOVNETWORK_NET_ATTACH_DEF_NAME=%s", plan.NetAttachDefName),
	}

	// Prepare device nodes slice for potential VFIO devices
	var deviceNodes []*cdispec.DeviceNode

	// If device is bound to vfio-pci, add VFIO device nodes
	if plan.Config.Driver == "vfio-pci" {
		devFileHost, devFileContainer, err := host.GetHelpers().GetVFIODeviceFile(plan.PCIAddress)
		if err != nil {
			return nil, rollbackOnError(fmt.Errorf("error getting VFIO device file for device %s: %w", plan.PCIAddress, err))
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
			cdevPath, err = host.GetHelpers().GetVFIOCdevPath(plan.PCIAddress)
			if err != nil {
				return nil, rollbackOnError(fmt.Errorf("error getting VFIO cdev for device %s: %w", plan.PCIAddress, err))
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

		envs = append(envs, fmt.Sprintf("SRIOVNETWORK_%s_VFIO_DEVICE=%s", strings.ReplaceAll(plan.Result.Device, "-", "_"), devFileContainer))
		logger.V(2).Info("Added VFIO device nodes for device", "device", plan.PCIAddress,
			"hostPath", devFileHost, "containerPath", devFileContainer,
			"cdevPath", cdevPath, "iommuAvailable", s.iommuAvailable)
	}

	// if addVhostMount is true, we add a volume mount for the vhost device
	if plan.Config.AddVhostMount {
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
	rdmaDeviceNodes, rdmaEnvs, err := s.handleRDMADevice(ctx, plan.Device, plan.PCIAddress, plan.Result.Device)
	if err != nil {
		return nil, rollbackOnError(fmt.Errorf("error handling RDMA device: %w", err))
	}
	deviceNodes = append(deviceNodes, rdmaDeviceNodes...)
	envs = append(envs, rdmaEnvs...)

	edits := &cdispec.ContainerEdits{
		Env:         envs,
		DeviceNodes: deviceNodes,
	}

	ifName := plan.Config.IfName
	// if the device name is not set, we use the default interface prefix
	// and the interface index, we also bump the index.
	if consts.IsStandaloneMode(s.configurationMode) && ifName == "" {
		ifName = fmt.Sprintf("%s%d", s.defaultInterfacePrefix, *ifNameIndex)
		*ifNameIndex++
	}

	metadataAttributes := buildMetadataAttributes(plan.Device.Attributes, ifName)

	preparedDevice := &drasriovtypes.PreparedDevice{
		ClaimNamespacedName: kubeletplugin.NamespacedObject{
			NamespacedName: k8stypes.NamespacedName{
				Name:      claim.Name,
				Namespace: claim.Namespace,
			},
			UID: claim.UID,
		},
		Device: drapbv1.Device{
			RequestNames: []string{plan.Result.Request},
			PoolName:     plan.Result.Pool,
			DeviceName:   plan.Result.Device,
			CdiDeviceIds: []string{s.cdi.GetClaimDevices(string(claim.UID), plan.Result.Device), s.cdi.GetPodSpecName(string(claim.Status.ReservedFor[0].UID))},
		},
		ContainerEdits:          &cdiapi.ContainerEdits{ContainerEdits: edits},
		NetAttachDefConfig:      plan.NetAttachDefRawConfig,
		IfName:                  ifName,
		PciAddress:              plan.PCIAddress,
		MultusDeviceID:          plan.MultusDeviceID,
		MultusNetwork:           plan.MultusNetwork,
		MultusResourceName:      plan.MultusResourceName,
		DeviceAttributes:        metadataAttributes,
		PodUID:                  string(claim.Status.ReservedFor[0].UID),
		Config:                  plan.Config,
		OriginalDriver:          originalDriver,
		ShareID:                 (*string)(plan.Result.ShareID),
		NativeVFAttributesOwned: consts.IsStandaloneMode(s.configurationMode) && plan.Config.VF != nil,
		OriginalVFConfig:        originalVFConfig,
	}

	return preparedDevice, nil
}

// resetVFAttributes writes back the native VF attribute snapshot taken before
// prepare and returns errors so unprepare can report stuck devices.
func resetVFAttributes(logger klog.Logger, preparedDevice *drasriovtypes.PreparedDevice) error {
	if preparedDevice.OriginalVFConfig == nil {
		return fmt.Errorf("cannot reset native VF attributes for %s: missing original attribute snapshot", preparedDevice.PciAddress)
	}
	pfName, vfIndex, err := resolveVFTargetFromString(preparedDevice.DeviceAttributes)
	if err != nil {
		return fmt.Errorf("cannot reset native VF attributes for %s: %w", preparedDevice.PciAddress, err)
	}
	return resetVFAttributesAtTarget(logger, preparedDevice.PciAddress, pfName, vfIndex, preparedDevice.OriginalVFConfig)
}

func resetVFAttributesAtTarget(logger klog.Logger, pciAddress, pfName string, vfIndex *int, restore *configapi.VFLinkConfig) error {
	if err := host.GetHelpers().ResetVF(pfName, vfIndex, restore); err != nil {
		return fmt.Errorf("failed to reset native VF attributes for %s on %s vf %d: %w", pciAddress, pfName, *vfIndex, err)
	}
	logger.V(2).Info("Reset native VF attributes", "device", pciAddress, "pf", pfName, "vf", *vfIndex)
	return nil
}

func resolveVFTargetFromQualified(attributes map[resourceapi.QualifiedName]resourceapi.DeviceAttribute) (string, *int, error) {
	pfPciAttr, pfFound := attributes[consts.AttributePfPciAddress]
	vfIDAttr, vfFound := attributes[consts.AttributeVFID]
	return resolveVFTarget(pfPciAttr, pfFound, vfIDAttr, vfFound)
}

func resolveVFTargetFromString(attributes map[string]resourceapi.DeviceAttribute) (string, *int, error) {
	pfPciAttr, pfFound := attributes[consts.AttributePfPciAddress]
	vfIDAttr, vfFound := attributes[consts.AttributeVFID]
	return resolveVFTarget(pfPciAttr, pfFound, vfIDAttr, vfFound)
}

func resolveVFTarget(
	pfPciAttr resourceapi.DeviceAttribute,
	pfFound bool,
	vfIDAttr resourceapi.DeviceAttribute,
	vfFound bool,
) (string, *int, error) {
	if !pfFound || pfPciAttr.StringValue == nil {
		return "", nil, fmt.Errorf("missing PF PCI address attribute")
	}
	pfName := host.GetHelpers().TryGetPFInterfaceName(*pfPciAttr.StringValue)
	if pfName == "" {
		return "", nil, fmt.Errorf("unable to resolve PF interface name for %s", *pfPciAttr.StringValue)
	}
	if !vfFound || vfIDAttr.IntValue == nil {
		return "", nil, fmt.Errorf("missing VF ID attribute")
	}
	vfIndex := int(*vfIDAttr.IntValue)
	return pfName, &vfIndex, nil
}

// handleRDMADevice handles RDMA device configuration and returns device nodes, environment variables, or an error
func (s *Manager) handleRDMADevice(ctx context.Context, device resourceapi.Device, pciAddress, deviceName string) ([]*cdispec.DeviceNode, []string, error) {
	logger := klog.FromContext(ctx).WithName("handleRDMADevice")

	// Check if device is RDMA capable
	if rdmaCapableAttr, ok := device.Attributes[consts.AttributeRDMACapable]; !ok || rdmaCapableAttr.BoolValue == nil || !*rdmaCapableAttr.BoolValue {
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

// Unprepare removes device-info artifacts, reverts device changes, and cleans CDI specs.
func (s *Manager) Unprepare(claimUID string, preparedDevices drasriovtypes.PreparedDevices) error {
	var errs []error

	if err := s.cleanDeviceInfoFilesForPreparedDevicesIfNeeded(context.Background(), preparedDevices); err != nil {
		errs = append(errs, fmt.Errorf("unable to clean device-info files for claim: %v", err))
	}

	if err := s.unprepareDevices(preparedDevices); err != nil {
		errs = append(errs, fmt.Errorf("unprepare failed: %v", err))
	}

	err := s.cdi.DeleteSpecFile(claimUID)
	if err != nil {
		errs = append(errs, fmt.Errorf("unable to delete CDI spec file for PodUID: %v", err))
	}

	if len(preparedDevices) > 0 && preparedDevices[0] != nil && preparedDevices[0].PodUID != "" {
		err = s.cdi.DeleteSpecFile(preparedDevices[0].PodUID)
		if err != nil {
			errs = append(errs, fmt.Errorf("unable to delete CDI spec file for PodUID: %v", err))
		}
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// unprepareDevices reverts the driver configuration for the prepared devices
func (s *Manager) unprepareDevices(preparedDevices drasriovtypes.PreparedDevices) error {
	logger := klog.FromContext(context.Background()).WithName("unprepareDevices")
	var errs []error
	for _, preparedDevice := range preparedDevices {
		if preparedDevice == nil {
			logger.V(2).Info("Skipping nil prepared device entry during unprepare")
			continue
		}
		if preparedDevice.Config == nil {
			logger.V(2).Info("Skipping prepared device with nil config during unprepare", "device", preparedDevice.PciAddress)
			continue
		}
		// Ownership is recorded when the VF attributes are applied. Do not infer it
		// from the current mode, which may have changed since prepare.
		if preparedDevice.NativeVFAttributesOwned {
			// A failed reset leaves the VF with claim-specific attributes, so report it
			// and let kubelet retry Unprepare. The driver restore below still runs.
			if err := resetVFAttributes(logger, preparedDevice); err != nil {
				logger.Error(err, "Failed to reset native VF attributes", "device", preparedDevice.PciAddress)
				errs = append(errs, err)
			}
		} else if preparedDevice.Config.VF != nil {
			logger.V(2).Info("Skipping VF attribute reset because native attributes are not owned", "device", preparedDevice.PciAddress)
		}
		// Restore original driver if a driver change was made
		if preparedDevice.Config.Driver != "" {
			if err := host.GetHelpers().RestoreDeviceDriver(preparedDevice.PciAddress, preparedDevice.OriginalDriver); err != nil {
				logger.Error(err, "Failed to restore original driver for device", "device", preparedDevice.PciAddress, "originalDriver", preparedDevice.OriginalDriver)
				errs = append(errs, fmt.Errorf("failed to restore original driver for device %s: %w", preparedDevice.PciAddress, err))
				continue
			}
			logger.V(2).Info("Successfully restored original driver for device", "device", preparedDevice.PciAddress, "originalDriver", preparedDevice.OriginalDriver)
		}
	}
	return errors.Join(errs...)
}

// GetAdvertisedDevices returns only devices that are matched by a policy.
func (s *Manager) GetAdvertisedDevices() drasriovtypes.AllocatableDevices {
	s.devicesMu.RLock()
	defer s.devicesMu.RUnlock()
	result := make(drasriovtypes.AllocatableDevices, len(s.policyAttrKeys))
	for name := range s.policyAttrKeys {
		if device, exists := s.allocatable[name]; exists {
			result[name] = device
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

	s.devicesMu.Lock()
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

		// Readers may be preparing a VF with the previous mapping.
		device.Attributes = maps.Clone(device.Attributes)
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
	s.devicesMu.Unlock()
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

	device.Attributes = maps.Clone(device.Attributes)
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
	s.devicesMu.Lock()
	defer s.devicesMu.Unlock()
	s.republishCallback = callback
}

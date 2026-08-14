package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/jaypipes/ghw"
	"github.com/k8snetworkplumbingwg/sriovnet"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	"k8s.io/klog/v2"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
)

const (
	// from include/uapi/linux/if_arp.h
	ArphrdEther      = 1
	ArphrdInfiniband = 32
)

var (
	RootDir = ""
)

// Helper functions to build paths respecting RootDir

// buildSysPath constructs a path under /sys with RootDir prefix if set
func buildSysPath(path string) string {
	if RootDir != "" {
		return filepath.Join(RootDir, path)
	}
	return path
}

// buildSysBusPciPath constructs a PCI device path under /sys/bus/pci/devices
func buildSysBusPciPath(pciAddress, subPath string) string {
	basePath := filepath.Join(consts.SysBusPci, pciAddress)
	if subPath != "" {
		basePath = filepath.Join(basePath, subPath)
	}
	return buildSysPath(basePath)
}

// buildSysBusPciDriverPath constructs a driver path under /sys/bus/pci/drivers
func buildSysBusPciDriverPath(driver, subPath string) string {
	basePath := filepath.Join("/sys/bus/pci/drivers", driver)
	if subPath != "" {
		basePath = filepath.Join(basePath, subPath)
	}
	return buildSysPath(basePath)
}

// buildProcPath constructs a path under /proc with RootDir prefix if set
func buildProcPath(path string) string {
	if RootDir != "" {
		return filepath.Join(RootDir, path)
	}
	return path
}

// buildDevPath constructs a path under /dev with RootDir prefix if set
func buildDevPath(path string) string {
	if RootDir != "" {
		return filepath.Join(RootDir, path)
	}
	return path
}

// VFInfo holds information about a Virtual Function
type VFInfo struct {
	PciAddress string
	VFID       int
	DeviceID   string
}

// Interface defines the unified interface for all host system operations.
// This interface allows for easy mocking in unit tests by implementing mock versions
// of all the host-related methods.
//
//go:generate mockgen -destination mock/mock_host.go -source host.go
type Interface interface {
	// SR-IOV device utility functions
	IsSriovVF(pciAddress string) bool
	IsSriovPF(pciAddress string) bool
	GetVFList(pfPciAddress string) ([]VFInfo, error)

	// PCI device discovery functionality
	PCI() (*ghw.PCIInfo, error)

	// Network interface functions
	TryGetPFInterfaceName(pciAddr string) string
	GetNicSriovMode(pciAddr string) string
	GetLinkType(pciAddr string) (string, error)

	// Topology functions
	GetNumaNode(pciAddress string) (string, error)
	GetPCIeRoot(pciAddress string) (string, error)

	// Driver binding operations
	BindDeviceDriver(pciAddress string, config *configapi.VfConfig) (string, error)
	RestoreDeviceDriver(pciAddress string, originalDriver string) error

	// Low-level driver operations
	GetDriverByBusAndDevice(device string) (string, error)
	BindDriverByBusAndDevice(device, driver string) error
	UnbindDriverByBusAndDevice(device string) error
	BindDefaultDriver(pciAddress string) error

	// Driver utility functions
	IsDpdkDriver(driver string) bool

	// VFIO device functions
	GetVFIODeviceFile(pciAddress string) (devFileHost, devFileContainer string, err error)
	GetVFIOCdevPath(pciAddress string) (string, error)
	IsIommufdAvailable() bool

	// Kernel module management functions
	IsKernelModuleLoaded(moduleName string) bool
	LoadKernelModule(moduleName string) error
	EnsureDpdkModuleLoaded(driver string) error
	EnsureVhostModulesLoaded() error

	// RDMA device functions
	GetRDMADevicesForPCI(pciAddr string) []string
	VerifyRDMACapability(pciAddr string) bool
	GetRDMACharDevices(rdmaDeviceName string) ([]string, error)

	// Native VF attribute configuration (applied via netlink on the PF)
	ConfigureVF(pfName string, vfIndex *int, cfg *configapi.VFLinkConfig) (*configapi.VFLinkConfig, error)
	SnapshotVFAttributes(pfName string, vfIndex *int, cfg *configapi.VFLinkConfig) (*configapi.VFLinkConfig, error)
	ResetVF(pfName string, vfIndex *int, restore *configapi.VFLinkConfig) error
}

// Host provides unified host system functionality for SR-IOV, PCI operations, and driver management
type Host struct {
	log              klog.Logger
	rdmaProvider     RdmaProvider
	netlinkProvider  NetlinkProvider
	sriovnetProvider SriovnetProvider
}

// NewHost creates a new Host instance
func NewHost() Interface {
	return &Host{
		log:              klog.FromContext(context.Background()).WithName("Host"),
		rdmaProvider:     newRdmaProvider(),
		netlinkProvider:  &defaultNetlinkProvider{},
		sriovnetProvider: &defaultSriovnetProvider{},
	}
}

// Global Helpers instance for use throughout the application
var (
	Helpers     Interface
	helpersOnce sync.Once
)

// initHelpers initializes the global Helpers instance
func initHelpers() {
	helpersOnce.Do(func() {
		Helpers = NewHost()
	})
}

// GetHelpers returns the global Helpers instance, initializing it if necessary
func GetHelpers() Interface {
	initHelpers()
	return Helpers
}

// SetRdmaProvider sets the RDMA provider for a Host instance
// This is primarily used for injecting mock providers in unit tests
func (h *Host) SetRdmaProvider(provider RdmaProvider) {
	h.rdmaProvider = provider
}

// SR-IOV Detection Functions

// IsSriovVF checks if a PCI device is an SR-IOV Virtual Function
func (h *Host) IsSriovVF(pciAddress string) bool {
	// Check if physfn symlink exists - this indicates it's a VF
	physfnPath := buildSysBusPciPath(pciAddress, "physfn")
	if _, err := os.Lstat(physfnPath); err == nil {
		return true
	}
	return false
}

// IsSriovPF checks if a PCI device is an SR-IOV Physical Function
func (h *Host) IsSriovPF(pciAddress string) bool {
	// Check if virtfn0 symlink exists - this indicates it's a PF with VFs
	virtfnPath := buildSysBusPciPath(pciAddress, "virtfn0")
	if _, err := os.Lstat(virtfnPath); err == nil {
		return true
	}
	return false
}

// GetVFList returns list of VFs for a given PF with their VF IDs and device IDs
func (h *Host) GetVFList(pfPciAddress string) ([]VFInfo, error) {
	var vfList []VFInfo

	pfPath := buildSysBusPciPath(pfPciAddress, "")
	entries, err := os.ReadDir(pfPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read PF directory: %v", err)
	}

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "virtfn") {
			linkPath := filepath.Join(pfPath, entry.Name())
			target, err := os.Readlink(linkPath)
			if err != nil {
				continue
			}

			// Extract VF ID from directory name (virtfn0 -> 0, virtfn1 -> 1, etc.)
			vfIDStr := strings.TrimPrefix(entry.Name(), "virtfn")
			vfID, err := strconv.Atoi(vfIDStr)
			if err != nil {
				klog.Error(err, "Failed to parse VF ID", "entry", entry.Name(), "pfAddress", pfPciAddress)
				continue
			}

			// Extract PCI address from symlink target
			vfAddr := filepath.Base(target)

			// Read VF device ID from sysfs
			deviceIDPath := buildSysBusPciPath(vfAddr, "device")
			deviceIDBytes, err := os.ReadFile(deviceIDPath) /* #nosec G304 */
			vfDeviceID := ""
			if err != nil {
				klog.Error(err, "Failed to read VF device ID", "vfAddress", vfAddr, "pfAddress", pfPciAddress)
			} else {
				vfDeviceID = strings.TrimSpace(string(deviceIDBytes))
				// Remove 0x prefix if present
				vfDeviceID = strings.TrimPrefix(vfDeviceID, "0x")
			}

			vfList = append(vfList, VFInfo{
				PciAddress: vfAddr,
				VFID:       vfID,
				DeviceID:   vfDeviceID,
			})
		}
	}

	return vfList, nil
}

// PCI Hardware Discovery Functions

// PCI returns PCI information using the public ghw library
func (h *Host) PCI() (*ghw.PCIInfo, error) {
	return ghw.PCI()
}

// TryGetPFInterfaceName returns the PF uplink netdev name for the given PCI
// address. It uses sriovnet.GetUplinkRepresentor (devlink-based, works for both
// legacy and switchdev), falling back to a plain sysfs scan for drivers that do
// not implement devlink. Returns "" on failure.
// Must not be called with a VF PCI address.
func (h *Host) TryGetPFInterfaceName(pciAddr string) string {
	name, err := h.sriovnetProvider.GetUplinkRepresentor(pciAddr)
	if err == nil {
		return name
	}

	if !errors.Is(err, sriovnet.ErrRepresentorNotFound) {
		h.log.V(4).Info("failed to get PF interface name", "pciAddr", pciAddr, "err", err)
		return ""
	}

	// Driver does not implement devlink — fall back to simple sysfs lookup.
	netDir := buildSysBusPciPath(pciAddr, "net")
	if _, err := os.Lstat(netDir); err != nil {
		return ""
	}
	fInfos, err := os.ReadDir(netDir)
	if err != nil {
		h.log.Error(err, "failed to read net directory", "pciAddr", pciAddr, "path", netDir)
		return ""
	}
	if len(fInfos) == 0 {
		return ""
	}
	return fInfos[0].Name()
}

// GetNicSriovMode returns the eswitch mode ("legacy" or "switchdev") for the
// given PF PCI address by querying the kernel via devlink.  If the device does
// not support devlink or the query fails, "legacy" is returned as a safe
// fallback – mirroring GetPfEswitchMode in sriov-network-device-plugin.
func (h *Host) GetNicSriovMode(pciAddr string) string {
	mode, err := h.netlinkProvider.GetDevLinkDeviceEswitchMode(pciAddr)
	if err != nil {
		h.log.V(4).Info("devlink eswitch query not supported, assuming legacy", "pciAddr", pciAddr, "err", err)
		return consts.EswitchModeLegacy
	}
	if mode == "" {
		h.log.V(4).Info("devlink eswitch mode is empty, assuming legacy", "pciAddr", pciAddr)
		return consts.EswitchModeLegacy
	}
	return mode
}

// GetLinkType returns the link type for a given network interface
// Common types: ethernet (type 1), infiniband (type 32)
func (h *Host) GetLinkType(pciAddr string) (string, error) {
	// Get the interface name first
	ifName := h.TryGetPFInterfaceName(pciAddr)
	if ifName == "" {
		return "", fmt.Errorf("unable to get interface name for PCI address %s", pciAddr)
	}

	// Read the type from /sys/class/net/<interface>/type
	typePath := buildSysPath(fmt.Sprintf("/sys/class/net/%s/type", ifName))
	content, err := os.ReadFile(typePath)
	if err != nil {
		return "", fmt.Errorf("failed to read link type for interface %s: %w", ifName, err)
	}

	typeValue := strings.TrimSpace(string(content))
	typeInt, err := strconv.Atoi(typeValue)
	if err != nil {
		return "", fmt.Errorf("failed to parse link type value %s for interface %s: %w", typeValue, ifName, err)
	}

	// Map the type value to a human-readable string
	// Reference: https://elixir.bootlin.com/linux/latest/source/include/uapi/linux/if_arp.h
	switch typeInt {
	case ArphrdEther:
		return consts.LinkTypeEthernet, nil
	case ArphrdInfiniband:
		return consts.LinkTypeInfiniband, nil
	default:
		// Return "unknown" for unsupported types
		h.log.V(1).Info("Unsupported link type, defaulting to unknown", "interface", ifName, "type", typeInt)
		return consts.LinkTypeUnknown, nil
	}
}

// GetNumaNode returns the NUMA node for a given PCI device.
// On success, error is nil and the string value represent the NUMA node affinity. Note that -1 means "no affinity".
// On failure, error is not nil and the string value must be ignored
func (h *Host) GetNumaNode(pciAddress string) (string, error) {
	numaNodePath := buildSysBusPciPath(pciAddress, "numa_node")
	content, err := os.ReadFile(numaNodePath) /* #nosec G304 */
	if err != nil {
		// If numa_node file doesn't exist, return "-1" to represent "no affinity" as the kernel would
		if os.IsNotExist(err) {
			return "-1", nil
		}
		return "", fmt.Errorf("failed to read numa_node for %s: %v", pciAddress, err)
	}

	return strings.TrimSpace(string(content)), nil
}

// GetPCIeRoot returns the PCIe Root Complex for a given PCI device using the upstream Kubernetes implementation.
// The PCIe Root Complex is returned in the format "pci<domain>:<bus>" (e.g., "pci0000:00").
// This is used to identify devices that share the same PCIe Root Complex for resource alignment.
func (h *Host) GetPCIeRoot(pciAddress string) (string, error) {
	sysfsRoot := buildSysPath(deviceattribute.SysfsRoot)
	attr, err := deviceattribute.GetPCIeRootAttributeByPCIBusID(pciAddress, deviceattribute.WithFSFromRoot(sysfsRoot))
	if err != nil {
		return "", fmt.Errorf("failed to get PCIe root for %s: %w", pciAddress, err)
	}

	// Extract the string value from the attribute
	if attr.Value.StringValue != nil {
		return *attr.Value.StringValue, nil
	}

	return "", fmt.Errorf("PCIe root attribute for %s has no string value", pciAddress)
}

// High-level Driver Management Functions

// BindDeviceDriver binds a device to the specified driver based on config.Driver:
// - If config.Driver == "", nothing is done
// - If config.Driver == "default", binds device to default driver
// - Otherwise, binds device to the specified driver
func (h *Host) BindDeviceDriver(pciAddress string, config *configapi.VfConfig) (string, error) {
	if config.Driver == "" {
		h.log.V(2).Info("BindDeviceDriver(): no driver specified, skipping", "device", pciAddress)
		return "", nil
	}

	// Get current driver before making changes
	currentDriver, err := h.GetDriverByBusAndDevice(pciAddress)
	if err != nil {
		return "", fmt.Errorf("failed to get current driver for device %s: %w", pciAddress, err)
	}

	if config.Driver == "default" {
		h.log.V(2).Info("BindDeviceDriver(): binding device to default driver", "device", pciAddress)
		if err := h.BindDefaultDriver(pciAddress); err != nil {
			return "", fmt.Errorf("failed to bind device %s to default driver: %w", pciAddress, err)
		}
		driver, err := h.GetDriverByBusAndDevice(pciAddress)
		if err != nil {
			return "", fmt.Errorf("verify default driver for device %s: %w", pciAddress, err)
		}

		if driver == "" || h.IsDpdkDriver(driver) {
			return "", fmt.Errorf("no kernel driver bound to %s after probing", pciAddress)
		}

		return currentDriver, nil
	}

	h.log.V(2).Info("BindDeviceDriver(): binding device to driver", "device", pciAddress, "driver", config.Driver)
	if err := h.BindDriverByBusAndDevice(pciAddress, config.Driver); err != nil {
		return "", fmt.Errorf("failed to bind device %s to driver %s: %w", pciAddress, config.Driver, err)
	}
	return currentDriver, nil
}

// RestoreDeviceDriver restores a device to its original driver
func (h *Host) RestoreDeviceDriver(pciAddress string, originalDriver string) error {
	if originalDriver == "" {
		h.log.V(2).Info("RestoreDeviceDriver(): no original driver, binding to default", "device", pciAddress)
		return h.BindDefaultDriver(pciAddress)
	}

	h.log.V(2).Info("RestoreDeviceDriver(): restoring device to original driver", "device", pciAddress, "driver", originalDriver)
	return h.BindDriverByBusAndDevice(pciAddress, originalDriver)
}

// BindDefaultDriver binds a device to its default driver
func (h *Host) BindDefaultDriver(pciAddress string) error {
	h.log.V(2).Info("BindDefaultDriver(): binding device to default driver", "device", pciAddress)

	curDriver, err := h.GetDriverByBusAndDevice(pciAddress)
	if err != nil {
		return err
	}
	if curDriver != "" {
		// If already bound to a non-DPDK driver, assume it's the default
		if !h.IsDpdkDriver(curDriver) {
			h.log.V(2).Info("BindDefaultDriver(): device already bound to default driver",
				"device", pciAddress, "driver", curDriver)
			return nil
		}
		if err := h.UnbindDriverByBusAndDevice(pciAddress); err != nil {
			return err
		}
	}
	if err := h.setDriverOverride(pciAddress, ""); err != nil {
		return err
	}
	if err := h.probeDriver(pciAddress); err != nil {
		return err
	}
	return nil
}

// Low-level Driver Operations

// BindDriverByBusAndDevice binds device to the provided driver
func (h *Host) BindDriverByBusAndDevice(device, driver string) error {
	h.log.V(2).Info("BindDriverByBusAndDevice(): bind device to driver",
		"device", device, "driver", driver)

	// Ensure DPDK kernel module is loaded before binding
	if err := h.EnsureDpdkModuleLoaded(driver); err != nil {
		return fmt.Errorf("failed to ensure DPDK module is loaded for driver %s: %w", driver, err)
	}

	curDriver, err := h.GetDriverByBusAndDevice(device)
	if err != nil {
		return err
	}
	if curDriver != "" {
		if curDriver == driver {
			h.log.V(2).Info("BindDriverByBusAndDevice(): device already bound to driver",
				"device", device, "driver", driver)
			return nil
		}
		if err := h.UnbindDriverByBusAndDevice(device); err != nil {
			return err
		}
	}
	if err := h.setDriverOverride(device, driver); err != nil {
		return err
	}
	if err := h.bindDriver(device, driver); err != nil {
		return err
	}
	return h.setDriverOverride(device, "")
}

// UnbindDriverByBusAndDevice unbinds device from its current driver
func (h *Host) UnbindDriverByBusAndDevice(device string) error {
	h.log.V(2).Info("UnbindDriverByBusAndDevice(): unbind device driver for device", "device", device)
	driver, err := h.GetDriverByBusAndDevice(device)
	if err != nil {
		return err
	}
	if driver == "" {
		h.log.V(2).Info("UnbindDriverByBusAndDevice(): device has no driver", "device", device)
		return nil
	}
	return h.unbindDriver(device, driver)
}

// GetDriverByBusAndDevice returns driver for device on the bus
func (h *Host) GetDriverByBusAndDevice(device string) (string, error) {
	driverLink := buildSysBusPciPath(device, "driver")
	driverInfo, err := os.Readlink(driverLink)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			h.log.V(2).Info("GetDriverByBusAndDevice(): driver path for device not exist", "device", device)
			return "", nil
		}
		h.log.Error(err, "GetDriverByBusAndDevice(): error getting driver info for device", "device", device)
		return "", err
	}
	h.log.V(2).Info("GetDriverByBusAndDevice(): driver for device", "device", device, "driver", driverInfo)
	return filepath.Base(driverInfo), nil
}

// Private helper methods

// bindDriver binds device to the provided driver
func (h *Host) bindDriver(device, driver string) error {
	h.log.V(2).Info("bindDriver(): bind to driver", "device", device, "driver", driver)
	bindPath := buildSysBusPciDriverPath(driver, "bind")
	err := os.WriteFile(bindPath, []byte(device), os.ModeAppend)
	if err != nil {
		h.log.Error(err, "bindDriver(): failed to bind driver", "device", device, "driver", driver)
		return err
	}
	return nil
}

// unbindDriver unbinds device from the driver
func (h *Host) unbindDriver(device, driver string) error {
	h.log.V(2).Info("unbindDriver(): unbind from driver", "device", device, "driver", driver)
	unbindPath := buildSysBusPciDriverPath(driver, "unbind")
	err := os.WriteFile(unbindPath, []byte(device), os.ModeAppend)
	if err != nil {
		h.log.Error(err, "unbindDriver(): failed to unbind driver", "device", device, "driver", driver)
		return err
	}
	return nil
}

// probeDriver probes driver for device on the bus
func (h *Host) probeDriver(device string) error {
	h.log.V(2).Info("probeDriver(): drivers probe", "device", device)
	probePath := buildSysPath("/sys/bus/pci/drivers_probe")
	err := os.WriteFile(probePath, []byte(device), os.ModeAppend)
	if err != nil {
		h.log.Error(err, "probeDriver(): failed to trigger driver probe", "device", device)
		return err
	}
	return nil
}

// setDriverOverride sets driver override for the bus/device,
// resets override if override arg is "",
// if device doesn't support overriding (has no driver_override path), does nothing
func (h *Host) setDriverOverride(device, override string) error {
	driverOverridePath := buildSysBusPciPath(device, "driver_override")
	if _, err := os.Stat(driverOverridePath); err != nil {
		if os.IsNotExist(err) {
			h.log.V(2).Info("setDriverOverride(): device doesn't support driver override, skip", "device", device)
			return nil
		}
		return err
	}
	var overrideData []byte
	if override != "" {
		h.log.V(2).Info("setDriverOverride(): configure driver override for device", "device", device, "driver", override)
		overrideData = []byte(override)
	} else {
		h.log.V(2).Info("setDriverOverride(): reset driver override for device", "device", device)
		overrideData = []byte("\x00")
	}
	err := os.WriteFile(driverOverridePath, overrideData, os.ModeAppend)
	if err != nil {
		h.log.Error(err, "setDriverOverride(): fail to write driver_override for device",
			"device", device, "driver", override)
		return err
	}
	return nil
}

// Utility Functions

// IsDpdkDriver checks if the given driver is a DPDK driver
func (h *Host) IsDpdkDriver(driver string) bool {
	dpdkDrivers := []string{"vfio-pci", "uio_pci_generic", "igb_uio"}
	for _, dpdkDriver := range dpdkDrivers {
		if driver == dpdkDriver {
			return true
		}
	}
	return false
}

// VFIO Device Functions

// GetVFIODeviceFile returns VFIO device files for vfio-pci bound PCI device's PCI address
func (h *Host) GetVFIODeviceFile(pciAddress string) (devFileHost, devFileContainer string, err error) {
	h.log.V(2).Info("GetVFIODeviceFile(): getting VFIO device file", "device", pciAddress)

	const devDir = "/dev"

	// Get iommu group for this device
	devPath := buildSysBusPciPath(pciAddress, "")
	_, err = os.Lstat(devPath)
	if err != nil {
		h.log.Error(err, "GetVFIODeviceFile(): Could not get directory information for device", "device", pciAddress)
		err = fmt.Errorf("GetVFIODeviceFile(): Could not get directory information for device: %s, Err: %v", pciAddress, err)
		return devFileHost, devFileContainer, err
	}

	iommuDir := filepath.Join(devPath, "iommu_group")
	h.log.V(2).Info("GetVFIODeviceFile(): checking iommu_group", "device", pciAddress, "iommuDir", iommuDir)

	dirInfo, err := os.Lstat(iommuDir)
	if err != nil {
		h.log.Error(err, "GetVFIODeviceFile(): unable to find iommu_group", "device", pciAddress)
		err = fmt.Errorf("GetVFIODeviceFile(): unable to find iommu_group %v", err)
		return devFileHost, devFileContainer, err
	}

	if dirInfo.Mode()&os.ModeSymlink == 0 {
		h.log.Error(nil, "GetVFIODeviceFile(): invalid symlink to iommu_group", "device", pciAddress)
		err = fmt.Errorf("GetVFIODeviceFile(): invalid symlink to iommu_group %v", err)
		return devFileHost, devFileContainer, err
	}

	linkName, err := filepath.EvalSymlinks(iommuDir)
	if err != nil {
		h.log.Error(err, "GetVFIODeviceFile(): error reading symlink to iommu_group", "device", pciAddress)
		err = fmt.Errorf("GetVFIODeviceFile(): error reading symlink to iommu_group %v", err)
		return devFileHost, devFileContainer, err
	}
	devFileContainer = filepath.Join(devDir, "vfio", filepath.Base(linkName))
	devFileHost = devFileContainer

	h.log.V(2).Info("GetVFIODeviceFile(): resolved iommu group", "device", pciAddress, "iommuGroup", filepath.Base(linkName))

	// Get a file path to the iommu group name
	namePath := filepath.Join(linkName, "name")
	// Read the iommu group name
	// The name file will not exist on baremetal
	vfioName, errName := os.ReadFile(namePath) /* #nosec G304 */
	if errName == nil {
		vName := strings.TrimSpace(string(vfioName))
		h.log.V(2).Info("GetVFIODeviceFile(): read iommu group name", "device", pciAddress, "vfioName", vName)

		// if the iommu group name == vfio-noiommu then we are in a VM, adjust path to vfio device
		if vName == "vfio-noiommu" {
			h.log.V(2).Info("GetVFIODeviceFile(): detected vfio-noiommu mode, adjusting device path", "device", pciAddress)
			linkName = filepath.Join(filepath.Dir(linkName), "noiommu-"+filepath.Base(linkName))
			devFileHost = filepath.Join(devDir, "vfio", filepath.Base(linkName))
		}
	} else {
		h.log.V(2).Info("GetVFIODeviceFile(): iommu group name file not found (baremetal mode)", "device", pciAddress)
	}

	h.log.V(2).Info("GetVFIODeviceFile(): successfully resolved VFIO device files",
		"device", pciAddress, "devFileHost", devFileHost, "devFileContainer", devFileContainer)

	return devFileHost, devFileContainer, err
}

// GetVFIOCdevPath returns the VFIO character device (cdev) path for a vfio-pci bound PCI device.
// On kernels >= 6.2, vfio-pci creates a cdev entry discoverable via sysfs at
// /sys/bus/pci/devices/<addr>/vfio-dev/. Returns ("", nil) when cdev is not
// available (legacy kernel or empty directory), allowing graceful fallback to
// legacy VFIO.
func (h *Host) GetVFIOCdevPath(pciAddress string) (string, error) {
	vfioDevDir := buildSysBusPciPath(pciAddress, "vfio-dev")
	entries, err := os.ReadDir(vfioDevDir)
	if err != nil {
		if os.IsNotExist(err) {
			h.log.V(2).Info("GetVFIOCdevPath(): vfio-dev directory not found (legacy kernel)", "device", pciAddress)
			return "", nil
		}
		return "", fmt.Errorf("GetVFIOCdevPath(): failed to read vfio-dev directory for device %s: %w", pciAddress, err)
	}

	if len(entries) == 0 {
		h.log.V(2).Info("GetVFIOCdevPath(): vfio-dev directory empty", "device", pciAddress)
		return "", nil
	}

	if len(entries) > 1 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		return "", fmt.Errorf("GetVFIOCdevPath(): unexpected multiple cdev entries for device %s: %v", pciAddress, names)
	}

	cdevPath := filepath.Join("/dev/vfio/devices", entries[0].Name())
	h.log.V(2).Info("GetVFIOCdevPath(): resolved cdev path", "device", pciAddress, "cdevPath", cdevPath)
	return cdevPath, nil
}

// IsIommufdAvailable returns true if /dev/iommu exists on the host, indicating
// kernel support for iommufd.
func (h *Host) IsIommufdAvailable() bool {
	_, err := os.Stat(buildDevPath("/dev/iommu"))
	return err == nil
}

// Kernel Module Management Functions

// IsKernelModuleLoaded checks if a kernel module is currently loaded
func (h *Host) IsKernelModuleLoaded(moduleName string) bool {
	// Read /proc/modules to check if the module is loaded
	content, err := os.ReadFile(buildProcPath("/proc/modules"))
	if err != nil {
		h.log.Error(err, "IsKernelModuleLoaded(): failed to read /proc/modules")
		return false
	}

	// Each line in /proc/modules starts with the module name
	lines := strings.Split(string(content), "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, moduleName+" ") || line == moduleName {
			h.log.V(2).Info("IsKernelModuleLoaded(): module is loaded", "module", moduleName)
			return true
		}
	}

	h.log.V(2).Info("IsKernelModuleLoaded(): module is not loaded", "module", moduleName)
	return false
}

// LoadKernelModule loads a kernel module using modprobe with chroot to access host filesystem
func (h *Host) LoadKernelModule(moduleName string) error {
	h.log.V(2).Info("LoadKernelModule(): loading kernel module", "module", moduleName)

	cmd := exec.Command("chroot", "/proc/1/root", "modprobe", moduleName)
	output, err := cmd.CombinedOutput()
	if err != nil {
		h.log.Error(err, "LoadKernelModule(): failed to load kernel module",
			"module", moduleName, "output", string(output))
		return fmt.Errorf("failed to load kernel module %s: %w (output: %s)",
			moduleName, err, string(output))
	}

	h.log.V(2).Info("LoadKernelModule(): successfully loaded kernel module", "module", moduleName)
	return nil
}

// EnsureDpdkModuleLoaded ensures that the kernel module for a DPDK driver is loaded
func (h *Host) EnsureDpdkModuleLoaded(driver string) error {
	if !h.IsDpdkDriver(driver) {
		h.log.V(2).Info("EnsureDpdkModuleLoaded(): driver is not a DPDK driver, skipping module check", "driver", driver)
		return nil
	}

	// Map DPDK driver names to their corresponding kernel module names
	var modulesNames []string
	switch driver {
	case "vfio-pci":
		modulesNames = []string{"vfio", "vfio_pci"}
	default:
		return fmt.Errorf("unknown DPDK driver: %s", driver)
	}

	// Check which modules need to be loaded
	var modulesToLoad []string
	for _, moduleName := range modulesNames {
		if h.IsKernelModuleLoaded(moduleName) {
			h.log.V(2).Info("EnsureDpdkModuleLoaded(): kernel module already loaded", "driver", driver, "module", moduleName)
		} else {
			modulesToLoad = append(modulesToLoad, moduleName)
		}
	}

	// If all modules are already loaded, return early
	if len(modulesToLoad) == 0 {
		h.log.V(2).Info("EnsureDpdkModuleLoaded(): all required modules already loaded", "driver", driver)
		return nil
	}

	// Load missing modules
	var errors []error
	for _, moduleName := range modulesToLoad {
		h.log.Info("EnsureDpdkModuleLoaded(): loading kernel module for DPDK driver", "driver", driver, "module", moduleName)
		if err := h.LoadKernelModule(moduleName); err != nil {
			h.log.Error(err, "EnsureDpdkModuleLoaded(): failed to load module", "driver", driver, "module", moduleName)
			errors = append(errors, fmt.Errorf("failed to load module %s: %w", moduleName, err))
			continue
		}

		// Verify module was loaded successfully
		if !h.IsKernelModuleLoaded(moduleName) {
			err := fmt.Errorf("module %s was not loaded after LoadKernelModule call", moduleName)
			h.log.Error(err, "EnsureDpdkModuleLoaded(): module verification failed", "driver", driver, "module", moduleName)
			errors = append(errors, err)
		} else {
			h.log.Info("EnsureDpdkModuleLoaded(): successfully loaded kernel module", "driver", driver, "module", moduleName)
		}
	}

	// If we encountered any errors, return them
	if len(errors) > 0 {
		return fmt.Errorf("failed to load %d out of %d required kernel modules for DPDK driver %s: %v", len(errors), len(modulesToLoad), driver, errors)
	}
	return nil
}

// EnsureVhostModulesLoaded ensures that the tun and vhost_net kernel modules are loaded
func (h *Host) EnsureVhostModulesLoaded() error {
	// Modules required for vhost functionality
	modulesNames := []string{"tun", "vhost_net"}

	// Check which modules need to be loaded
	var modulesToLoad []string
	for _, moduleName := range modulesNames {
		if h.IsKernelModuleLoaded(moduleName) {
			h.log.V(2).Info("EnsureVhostModulesLoaded(): kernel module already loaded", "module", moduleName)
		} else {
			modulesToLoad = append(modulesToLoad, moduleName)
		}
	}

	// If all modules are already loaded, return early
	if len(modulesToLoad) == 0 {
		h.log.V(2).Info("EnsureVhostModulesLoaded(): all required vhost modules already loaded")
		return nil
	}

	// Load missing modules
	var errors []error
	for _, moduleName := range modulesToLoad {
		h.log.Info("EnsureVhostModulesLoaded(): loading kernel module for vhost functionality", "module", moduleName)
		if err := h.LoadKernelModule(moduleName); err != nil {
			h.log.Error(err, "EnsureVhostModulesLoaded(): failed to load module", "module", moduleName)
			errors = append(errors, fmt.Errorf("failed to load module %s: %w", moduleName, err))
			continue
		}

		// Verify module was loaded successfully
		if !h.IsKernelModuleLoaded(moduleName) {
			err := fmt.Errorf("module %s was not loaded after LoadKernelModule call", moduleName)
			h.log.Error(err, "EnsureVhostModulesLoaded(): module verification failed", "module", moduleName)
			errors = append(errors, err)
		} else {
			h.log.Info("EnsureVhostModulesLoaded(): successfully loaded kernel module", "module", moduleName)
		}
	}

	// If we encountered any errors, return them
	if len(errors) > 0 {
		return fmt.Errorf("failed to load %d out of %d required kernel modules for vhost functionality: %v", len(errors), len(modulesToLoad), errors)
	}
	return nil
}

// RDMA Device Functions

// GetRDMADevicesForPCI returns the RDMA device names associated with a PCI address
// Uses the rdmamap library from Mellanox for RDMA device detection
func (h *Host) GetRDMADevicesForPCI(pciAddr string) []string {
	h.log.V(2).Info("GetRDMADevicesForPCI(): getting RDMA devices for PCI address", "device", pciAddr)

	// Use rdmaProvider to get RDMA devices for this PCI address
	rdmaDevices := h.rdmaProvider.GetRdmaDevicesForPcidev(pciAddr)

	if len(rdmaDevices) > 0 {
		h.log.Info("GetRDMADevicesForPCI(): found RDMA devices",
			"pciAddress", pciAddr, "rdmaDevices", rdmaDevices)
	}
	return rdmaDevices
}

// VerifyRDMACapability checks if a device supports RDMA by looking for associated RDMA devices
func (h *Host) VerifyRDMACapability(pciAddr string) bool {
	h.log.V(2).Info("VerifyRDMACapability(): checking RDMA capability", "device", pciAddr)

	rdmaDevices := h.GetRDMADevicesForPCI(pciAddr)

	hasRDMA := len(rdmaDevices) > 0
	h.log.Info("VerifyRDMACapability(): RDMA capability check result",
		"device", pciAddr, "rdmaCapable", hasRDMA)

	return hasRDMA
}

// GetRDMACharDevices returns the character device paths for an RDMA device
// These are the actual device nodes (e.g., /dev/infiniband/uverbs0) that need to be
// exposed to containers for RDMA functionality
func (h *Host) GetRDMACharDevices(rdmaDeviceName string) ([]string, error) {
	// Validate input
	if rdmaDeviceName == "" {
		return nil, fmt.Errorf("rdmaDeviceName cannot be empty")
	}

	h.log.Info("GetRDMACharDevices(): getting character devices for RDMA device", "rdmaDevice", rdmaDeviceName)

	// Use rdmaProvider to get character devices for this RDMA device
	charDevices := h.rdmaProvider.GetRdmaCharDevices(rdmaDeviceName)

	if len(charDevices) == 0 {
		h.log.Info("GetRDMACharDevices(): no character devices found", "rdmaDevice", rdmaDeviceName)
		return []string{}, nil
	}

	h.log.Info("GetRDMACharDevices(): found character devices",
		"rdmaDevice", rdmaDeviceName, "charDevices", charDevices)
	return charDevices, nil
}

// Native VF Attribute Configuration

// ConfigureVF applies the requested native VF link attributes on the given PF
// interface via netlink. Only non-nil fields of cfg are applied. VLAN/QoS/proto
// and min/max rate are each applied as complete groups. Attributes are applied
// before the link state so that link_state is programmed last, matching
// sriov-cni ordering. A nil cfg is a no-op.
//
// ConfigureVF reads the attributes it is about to change first and returns that
// snapshot. The snapshot is the rollback target on failure. Callers persist it
// and pass it to ResetVF at unprepare time. Defaults such as spoofchk differ per
// driver, so the driver never assumes one.
func (h *Host) ConfigureVF(pfName string, vfIndex *int, cfg *configapi.VFLinkConfig) (*configapi.VFLinkConfig, error) {
	if cfg == nil {
		return nil, nil
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	resolvedVFIndex, err := validateVFConfigInput("configure", pfName, vfIndex)
	if err != nil {
		return nil, err
	}
	original, err := h.snapshotVFAttributes(pfName, resolvedVFIndex, cfg)
	if err != nil {
		return nil, err
	}

	type rollbackAction struct {
		name string
		fn   func() error
	}
	var rollbackActions []rollbackAction
	rollbackCompleted := func(cause error) error {
		var rollbackErrs []error
		for index := len(rollbackActions) - 1; index >= 0; index-- {
			action := rollbackActions[index]
			if err := action.fn(); err != nil {
				rollbackErrs = append(rollbackErrs, fmt.Errorf("rollback %s: %w", action.name, err))
			}
		}
		if len(rollbackErrs) == 0 {
			return cause
		}
		return fmt.Errorf("%w; additionally failed to roll back VF attributes: %w", cause, errors.Join(rollbackErrs...))
	}
	apply := func(name string, setter, rollback func() error) error {
		if err := setter(); err != nil {
			return rollbackCompleted(err)
		}
		rollbackActions = append(rollbackActions, rollbackAction{name: name, fn: rollback})
		return nil
	}

	// VLAN/QoS/proto are programmed together because netlink applies them via a
	// single message. Only issue the call when at least one of them is requested.
	if original.VLAN != nil {
		vlan := valueOrZero(cfg.VLAN)
		qos := valueOrZero(cfg.Qos)
		proto := valueOrEmpty(cfg.VlanProto)
		if err := apply(
			"vlan",
			func() error {
				return h.setVFVlan(pfName, resolvedVFIndex, vlan, qos, proto)
			},
			func() error {
				return h.setVFVlan(pfName, resolvedVFIndex, *original.VLAN, *original.Qos, *original.VlanProto)
			},
		); err != nil {
			return nil, err
		}
	}

	if original.SpoofChk != nil {
		if err := apply(
			"spoofchk",
			func() error {
				return h.setVFSpoofChk(pfName, resolvedVFIndex, *cfg.SpoofChk)
			},
			func() error {
				return h.setVFSpoofChk(pfName, resolvedVFIndex, *original.SpoofChk)
			},
		); err != nil {
			return nil, err
		}
	}

	if original.Trust != nil {
		if err := apply(
			"trust",
			func() error {
				return h.setVFTrust(pfName, resolvedVFIndex, *cfg.Trust)
			},
			func() error {
				return h.setVFTrust(pfName, resolvedVFIndex, *original.Trust)
			},
		); err != nil {
			return nil, err
		}
	}

	if original.MinTxRate != nil {
		minRate := valueOrZero(cfg.MinTxRate)
		maxRate := valueOrZero(cfg.MaxTxRate)
		if err := apply(
			"tx rate",
			func() error {
				return h.setVFRate(pfName, resolvedVFIndex, minRate, maxRate)
			},
			func() error {
				return h.setVFRate(pfName, resolvedVFIndex, *original.MinTxRate, *original.MaxTxRate)
			},
		); err != nil {
			return nil, err
		}
	}

	// link_state is applied last.
	if original.LinkState != nil {
		if err := apply(
			"link state",
			func() error {
				return h.setVFLinkState(pfName, resolvedVFIndex, *cfg.LinkState)
			},
			func() error {
				return h.setVFLinkState(pfName, resolvedVFIndex, *original.LinkState)
			},
		); err != nil {
			return nil, err
		}
	}

	return original, nil
}

// SnapshotVFAttributes reads the current values of the VF attribute groups that
// cfg would change. Callers persist the snapshot before any host mutation and
// pass it to ResetVF at unprepare time.
func (h *Host) SnapshotVFAttributes(pfName string, vfIndex *int, cfg *configapi.VFLinkConfig) (*configapi.VFLinkConfig, error) {
	if cfg == nil {
		return nil, nil
	}
	resolvedVFIndex, err := validateVFConfigInput("snapshot", pfName, vfIndex)
	if err != nil {
		return nil, err
	}
	return h.snapshotVFAttributes(pfName, resolvedVFIndex, cfg)
}

func (h *Host) snapshotVFAttributes(pfName string, vfIndex int, cfg *configapi.VFLinkConfig) (*configapi.VFLinkConfig, error) {
	current, err := h.netlinkProvider.GetVfLinkConfig(pfName, vfIndex)
	if err != nil {
		return nil, fmt.Errorf("failed to read current attributes of VF %d of %s: %w", vfIndex, pfName, err)
	}
	return ownedVFAttributes(cfg, current), nil
}

// ownedVFAttributes picks from current the attribute groups that cfg changes.
// VLAN/QoS/proto and min/max rate are whole groups because netlink programs each
// group with a single message.
func ownedVFAttributes(cfg, current *configapi.VFLinkConfig) *configapi.VFLinkConfig {
	owned := &configapi.VFLinkConfig{}
	if cfg.VLAN != nil || cfg.Qos != nil || cfg.VlanProto != nil {
		owned.VLAN = current.VLAN
		owned.Qos = current.Qos
		owned.VlanProto = current.VlanProto
	}
	if cfg.SpoofChk != nil {
		owned.SpoofChk = current.SpoofChk
	}
	if cfg.Trust != nil {
		owned.Trust = current.Trust
	}
	if cfg.MinTxRate != nil || cfg.MaxTxRate != nil {
		owned.MinTxRate = current.MinTxRate
		owned.MaxTxRate = current.MaxTxRate
	}
	if cfg.LinkState != nil {
		owned.LinkState = current.LinkState
	}
	return owned
}

// ResetVF restores the native VF attributes captured by ConfigureVF. Only
// non-nil fields of restore are written back. Errors are aggregated and returned
// so callers can report a device that is stuck in a modified state.
func (h *Host) ResetVF(pfName string, vfIndex *int, restore *configapi.VFLinkConfig) error {
	if restore == nil {
		return nil
	}
	resolvedVFIndex, err := validateVFConfigInput("reset", pfName, vfIndex)
	if err != nil {
		return err
	}
	if err := validateVFAttributeGroups(restore); err != nil {
		return err
	}

	var errs []error
	if restore.VLAN != nil {
		if err := h.setVFVlan(pfName, resolvedVFIndex, *restore.VLAN, *restore.Qos, *restore.VlanProto); err != nil {
			errs = append(errs, fmt.Errorf("reset vlan: %w", err))
		}
	}
	if restore.SpoofChk != nil {
		if err := h.setVFSpoofChk(pfName, resolvedVFIndex, *restore.SpoofChk); err != nil {
			errs = append(errs, fmt.Errorf("reset spoofchk: %w", err))
		}
	}
	if restore.Trust != nil {
		if err := h.setVFTrust(pfName, resolvedVFIndex, *restore.Trust); err != nil {
			errs = append(errs, fmt.Errorf("reset trust: %w", err))
		}
	}
	if restore.MinTxRate != nil {
		if err := h.setVFRate(pfName, resolvedVFIndex, *restore.MinTxRate, *restore.MaxTxRate); err != nil {
			errs = append(errs, fmt.Errorf("reset rate: %w", err))
		}
	}
	if restore.LinkState != nil {
		if err := h.setVFLinkState(pfName, resolvedVFIndex, *restore.LinkState); err != nil {
			errs = append(errs, fmt.Errorf("reset link state: %w", err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("failed to reset VF %d of %s: %w", resolvedVFIndex, pfName, errors.Join(errs...))
	}
	return nil
}

func validateVFAttributeGroups(cfg *configapi.VFLinkConfig) error {
	vlanFieldsSet := cfg.VLAN != nil || cfg.Qos != nil || cfg.VlanProto != nil
	if vlanFieldsSet && (cfg.VLAN == nil || cfg.Qos == nil || cfg.VlanProto == nil) {
		return fmt.Errorf("vlan, qos and vlanProto must be set together")
	}
	rateFieldsSet := cfg.MinTxRate != nil || cfg.MaxTxRate != nil
	if rateFieldsSet && (cfg.MinTxRate == nil || cfg.MaxTxRate == nil) {
		return fmt.Errorf("minTxRate and maxTxRate must be set together")
	}
	return nil
}

func validateVFConfigInput(action, pfName string, vfIndex *int) (int, error) {
	if vfIndex == nil {
		return 0, fmt.Errorf("cannot %s VF: missing VF index", action)
	}
	if pfName == "" {
		return 0, fmt.Errorf("cannot %s VF %d: empty PF interface name", action, *vfIndex)
	}
	return *vfIndex, nil
}

func (h *Host) setVFVlan(pfName string, vfIndex, vlan, qos int, proto string) error {
	h.log.V(2).Info("setting VF vlan", "pf", pfName, "vf", vfIndex, "vlan", vlan, "qos", qos, "proto", proto)
	if err := h.netlinkProvider.SetVfVlanQosProto(pfName, vfIndex, vlan, qos, proto); err != nil {
		return fmt.Errorf("failed to set vlan on VF %d of %s: %w", vfIndex, pfName, err)
	}
	return nil
}

func (h *Host) setVFSpoofChk(pfName string, vfIndex int, enabled bool) error {
	h.log.V(2).Info("setting VF spoofchk", "pf", pfName, "vf", vfIndex, "spoofchk", enabled)
	if err := h.netlinkProvider.SetVfSpoofchk(pfName, vfIndex, enabled); err != nil {
		return fmt.Errorf("failed to set spoofchk on VF %d of %s: %w", vfIndex, pfName, err)
	}
	return nil
}

func (h *Host) setVFTrust(pfName string, vfIndex int, enabled bool) error {
	h.log.V(2).Info("setting VF trust", "pf", pfName, "vf", vfIndex, "trust", enabled)
	if err := h.netlinkProvider.SetVfTrust(pfName, vfIndex, enabled); err != nil {
		return fmt.Errorf("failed to set trust on VF %d of %s: %w", vfIndex, pfName, err)
	}
	return nil
}

func (h *Host) setVFRate(pfName string, vfIndex, minRate, maxRate int) error {
	h.log.V(2).Info("setting VF rate", "pf", pfName, "vf", vfIndex, "minTxRate", minRate, "maxTxRate", maxRate)
	if err := h.netlinkProvider.SetVfRate(pfName, vfIndex, minRate, maxRate); err != nil {
		return fmt.Errorf("failed to set tx rate on VF %d of %s: %w", vfIndex, pfName, err)
	}
	return nil
}

func (h *Host) setVFLinkState(pfName string, vfIndex int, state string) error {
	h.log.V(2).Info("setting VF link state", "pf", pfName, "vf", vfIndex, "linkState", state)
	if err := h.netlinkProvider.SetVfState(pfName, vfIndex, state); err != nil {
		return fmt.Errorf("failed to set link state on VF %d of %s: %w", vfIndex, pfName, err)
	}
	return nil
}

// valueOrZero dereferences an int pointer, returning 0 when nil.
func valueOrZero(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// valueOrEmpty dereferences a string pointer, returning "" when nil.
func valueOrEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

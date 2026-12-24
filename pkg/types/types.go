package types

import (
	"encoding/json"
	"fmt"
	"regexp"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1beta1"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager/checksum"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
)

// AllocatableDevices is a map of device pci address to dra device objects
type AllocatableDevices map[string]resourceapi.Device

// PreparedDevices is a slice of prepared devices
type PreparedDevices []*PreparedDevice

// PreparedDevicesByClaimID is a map of claim ID to prepared devices
type PreparedDevicesByClaimID map[k8stypes.UID]PreparedDevices

// PreparedClaimsByPodUID is a map of pod uid to map of claim ID to prepared devices
type PreparedClaimsByPodUID map[k8stypes.UID]PreparedDevicesByClaimID

var pciAddress = regexp.MustCompile(`(?i)^[0-9a-f]{4}:[0-9a-f]{2}:[01][0-9a-f]\.[0-7]$`)

// IsPCIAddress reports whether address is a full PCI domain:bus:device.function address.
func IsPCIAddress(address string) bool { return pciAddress.MatchString(address) }

// AddDeviceIDToNetConf adds the deviceID (PCI address) to the netconf
func AddDeviceIDToNetConf(originalConfig, deviceID string) (string, error) {
	// Unmarshal the existing configuration into a raw map
	var rawConfig map[string]interface{}
	if err := json.Unmarshal([]byte(originalConfig), &rawConfig); err != nil {
		return "", fmt.Errorf("failed to unmarshal existing config: %w", err)
	}
	if rawConfig == nil {
		return "", fmt.Errorf("network configuration must be a JSON object, got null")
	}

	// Set the deviceID (PCI address)
	rawConfig["deviceID"] = deviceID

	// Marshal the modified configuration back to a JSON string
	modifiedConfig, err := json.Marshal(rawConfig)
	if err != nil {
		return "", fmt.Errorf("failed to marshal modified config: %w", err)
	}

	return string(modifiedConfig), nil
}

type OpaqueDeviceConfig struct {
	Requests []string
	Config   runtime.Object
}

// MultusNetwork is the administrator-selected NAD, checkpointed across kubelet
// prepare retries. Like Multus on CNI DEL, a retry resolves the NAD by this
// identity instead of tracking the object's UID.
type MultusNetwork struct {
	Name      string
	Namespace string
}

// DevicePreparation holds the resolved network inputs for a VF before binding.
type DevicePreparation struct {
	NetAttachDefRawConfig string
	MultusNetwork         *MultusNetwork
	MultusResourceName    string
	MultusDeviceID        string
}

type PreparedDevice struct {
	Device              drapbv1.Device
	ClaimNamespacedName kubeletplugin.NamespacedObject
	ContainerEdits      *cdiapi.ContainerEdits
	Config              *configapi.VfConfig
	IfName              string
	PciAddress          string
	MultusDeviceID      string
	MultusResourceName  string
	DeviceAttributes    map[string]resourceapi.DeviceAttribute
	NetworkDeviceData   *resourceapi.NetworkDeviceData
	// NetworkDataSeq orders NetworkDeviceData. It restarts with the plugin, so it is not saved.
	NetworkDataSeq     uint64 `json:"-"`
	PodUID             string
	NetAttachDefConfig string
	OriginalDriver     string // Store original driver for restoration during unprepare
	// PreparedDefaultDriver records which kernel driver satisfied a "default" request.
	PreparedDefaultDriver string `json:",omitempty"`
	// ReservedRDMADevice freezes the device-info RDMA field before a VF can move namespaces.
	ReservedRDMADevice *string `json:",omitempty"`
	// OriginalDriverInspected records a successful check before rebinding.
	// An empty OriginalDriver then means the VF was unbound. Omit the zero
	// value so older checkpoint payloads retain their original checksum.
	OriginalDriverInspected bool `json:",omitempty"`
	// ShareID is nil for an unshared device; omitempty keeps old checkpoints verifiable.
	ShareID       *string        `json:",omitempty"`
	MultusNetwork *MultusNetwork `json:",omitempty"`
}

// OriginalBinding returns the recorded driver and whether the binding is known.
// Older records with a driver name already identify a known binding.
func (p *PreparedDevice) OriginalBinding() (driver string, known bool) {
	return p.OriginalDriver, p.OriginalDriverInspected || p.OriginalDriver != ""
}

// NetworkStatus builds the Kubernetes status patch for one observed CNI result.
// On a marshaling error, callers can still use the network fields.
func (p *PreparedDevice) NetworkStatus(network *resourceapi.NetworkDeviceData, cniConfig, cniResult map[string]any) (resourceapi.AllocatedDeviceStatus, error) {
	// ShareID matches a device allocated more than once to its own share.
	status := resourceapi.AllocatedDeviceStatus{
		Driver:      consts.DriverName,
		Pool:        p.Device.PoolName,
		Device:      p.Device.DeviceName,
		ShareID:     p.ShareID,
		NetworkData: network.DeepCopy(),
	}
	combined := map[string]any{
		"vfConfig":  p.Config,
		"cniConfig": cniConfig,
		"cniResult": cniResult,
	}
	raw, err := json.Marshal(combined)
	if err != nil {
		return status, err
	}
	status.Data = &runtime.RawExtension{Raw: raw}
	return status, nil
}

// AllocatedDeviceStatus returns the device's entry for ResourceClaim.status.devices.
// If Config does not marshal, Data is "{}" and the error is returned for logging.
func (p *PreparedDevice) AllocatedDeviceStatus() (resourceapi.AllocatedDeviceStatus, error) {
	status := resourceapi.AllocatedDeviceStatus{
		Device:  p.Device.GetDeviceName(),
		Pool:    p.Device.GetPoolName(),
		Driver:  consts.DriverName,
		ShareID: p.ShareID,
		Data:    &runtime.RawExtension{Raw: []byte("{}")},
	}
	raw, err := json.Marshal(p.Config)
	if err != nil {
		return status, fmt.Errorf("marshaling config for device %s: %w", status.Device, err)
	}
	status.Data = &runtime.RawExtension{Raw: raw}
	return status, nil
}

func (p *PreparedDevice) ToKubeletPluginDevice() kubeletplugin.Device {
	return kubeletplugin.Device{
		Requests:     p.Device.GetRequestNames(),
		PoolName:     p.Device.GetPoolName(),
		DeviceName:   p.Device.GetDeviceName(),
		CDIDeviceIDs: p.Device.GetCdiDeviceIds(),
		Metadata: &kubeletplugin.DeviceMetadata{
			Attributes:  p.MetadataAttributes(),
			NetworkData: p.NetworkDeviceData,
		},
	}
}

func (p *PreparedDevice) SetNetworkDeviceData(networkData *resourceapi.NetworkDeviceData) {
	if networkData == nil {
		p.NetworkDeviceData = nil
		return
	}
	p.NetworkDeviceData = networkData.DeepCopy()
}

func (p *PreparedDevice) MetadataAttributes() map[string]resourceapi.DeviceAttribute {
	return p.DeviceAttributes
}

type Checkpoint struct {
	Checksum checksum.Checksum `json:"checksum"`
	V1       *CheckpointV1     `json:"v1,omitempty"`
}

type CheckpointV1 struct {
	PreparedClaimsByPodUID PreparedClaimsByPodUID `json:"preparedClaimsByPodUID,omitempty"`
	ClaimsPendingCleanup   map[k8stypes.UID]bool  `json:"claimsPendingCleanup,omitempty"`
}

func (cp *Checkpoint) VerifyChecksum() error {
	ck := cp.Checksum
	cp.Checksum = 0
	defer func() {
		cp.Checksum = ck
	}()
	out, err := json.Marshal(*cp)
	if err != nil {
		return err
	}
	return ck.Verify(out)
}

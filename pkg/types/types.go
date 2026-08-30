package types

import (
	"encoding/json"
	"fmt"
	"strings"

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

const sriovPluginType = "sriov"

// AllocatableDevices is a map of device pci address to dra device objects
type AllocatableDevices map[string]resourceapi.Device

// PreparedDevices is a slice of prepared devices
type PreparedDevices []*PreparedDevice

// PreparedDevicesByClaimID is a map of claim ID to prepared devices
type PreparedDevicesByClaimID map[k8stypes.UID]PreparedDevices

// PreparedClaimsByPodUID is a map of pod uid to map of claim ID to prepared devices
type PreparedClaimsByPodUID map[k8stypes.UID]PreparedDevicesByClaimID

type NetworkDataChanStruct struct {
	PreparedDevice    *PreparedDevice
	NetworkDeviceData *resourceapi.NetworkDeviceData
	CNIConfig         map[string]interface{}
	CNIResult         map[string]interface{}
	// Seq orders the observations of a device; an update is stale once a later one is recorded.
	Seq uint64
	// Checkpointed is set once the observation is saved, so a status retry skips the disk write.
	Checkpointed bool
	// Requeues counts how often the update was requeued after a failed claim status write.
	Requeues int
}
type NetworkDataChanStructList []*NetworkDataChanStruct

// AddDeviceIDToNetConf adds the deviceID (PCI address) to the netconf
func AddDeviceIDToNetConf(originalConfig, deviceID string) (string, error) {
	// Unmarshal the existing configuration into a raw map
	var rawConfig map[string]interface{}
	if err := json.Unmarshal([]byte(originalConfig), &rawConfig); err != nil {
		return "", fmt.Errorf("failed to unmarshal existing config: %w", err)
	}
	if rawConfig == nil {
		return "", fmt.Errorf("network configuration must be a JSON object")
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

// RemoveOwnedVFAttributesFromNetConf removes native VF attributes from the
// sriov CNI configuration when those attributes are owned by DRA. This keeps
// the DRA and CNI paths from programming the same VF attribute in sequence.
func RemoveOwnedVFAttributesFromNetConf(originalConfig string, vfConfig *configapi.VFLinkConfig) (string, error) {
	if vfConfig == nil {
		return originalConfig, nil
	}

	keys := ownedVFNetConfKeys(vfConfig)
	if len(keys) == 0 {
		return originalConfig, nil
	}

	var rawConfig map[string]interface{}
	if err := json.Unmarshal([]byte(originalConfig), &rawConfig); err != nil {
		return "", fmt.Errorf("failed to unmarshal existing config: %w", err)
	}

	if pluginType, ok := rawConfig["type"].(string); ok && pluginType == sriovPluginType {
		deleteOwnedVFNetConfKeys(rawConfig, keys)
	}
	removeOwnedVFAttributesFromPlugins(rawConfig["plugins"], keys)
	removeOwnedVFAttributesFromPlugins(rawConfig["delegate"], keys)

	modifiedConfig, err := json.Marshal(rawConfig)
	if err != nil {
		return "", fmt.Errorf("failed to marshal modified config: %w", err)
	}
	return string(modifiedConfig), nil
}

func ownedVFNetConfKeys(vfConfig *configapi.VFLinkConfig) map[string]struct{} {
	keys := make(map[string]struct{})
	if vfConfig.VLAN != nil || vfConfig.Qos != nil || vfConfig.VlanProto != nil {
		keys["vlan"] = struct{}{}
		keys["vlanQoS"] = struct{}{}
		keys["vlanProto"] = struct{}{}
	}
	if vfConfig.SpoofChk != nil {
		keys["spoofchk"] = struct{}{}
	}
	if vfConfig.Trust != nil {
		keys["trust"] = struct{}{}
	}
	if vfConfig.MinTxRate != nil || vfConfig.MaxTxRate != nil {
		keys["min_tx_rate"] = struct{}{}
		keys["max_tx_rate"] = struct{}{}
	}
	if vfConfig.LinkState != nil {
		keys["link_state"] = struct{}{}
	}
	return keys
}

func removeOwnedVFAttributesFromPlugins(value interface{}, keys map[string]struct{}) {
	switch typed := value.(type) {
	case []interface{}:
		for _, item := range typed {
			removeOwnedVFAttributesFromPlugins(item, keys)
		}
	case map[string]interface{}:
		if pluginType, ok := typed["type"].(string); ok && pluginType == sriovPluginType {
			deleteOwnedVFNetConfKeys(typed, keys)
		}
		removeOwnedVFAttributesFromPlugins(typed["plugins"], keys)
		removeOwnedVFAttributesFromPlugins(typed["delegate"], keys)
	}
}

func deleteOwnedVFNetConfKeys(config map[string]interface{}, keys map[string]struct{}) {
	for actualKey := range config {
		for ownedKey := range keys {
			if strings.EqualFold(actualKey, ownedKey) {
				delete(config, actualKey)
				break
			}
		}
	}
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

// DevicePreparation holds the allocation and resolved network inputs for a VF before binding.
type DevicePreparation struct {
	Result                resourceapi.DeviceRequestAllocationResult
	Device                resourceapi.Device
	Config                *configapi.VfConfig
	PCIAddress            string
	NetAttachDefName      string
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
	// ShareID is nil for an unshared device; omitempty keeps old checkpoints verifiable.
	ShareID       *string        `json:",omitempty"`
	MultusNetwork *MultusNetwork `json:",omitempty"`
	// NativeVFAttributesOwned records that this prepared device owns native VF
	// attributes, independent of the configuration mode used after a restart.
	NativeVFAttributesOwned bool `json:"nativeVFAttributesOwned,omitempty"`
	// OriginalVFConfig holds the native VF attributes read before prepare changed
	// them. Unprepare writes these values back. Defaults such as spoofchk differ
	// per driver, so the driver restores the observed state and assumes nothing.
	OriginalVFConfig *configapi.VFLinkConfig `json:"originalVFConfig,omitempty"`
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

func (p *PreparedDevice) ToKubeletPluginDevice(networkData *resourceapi.NetworkDeviceData) kubeletplugin.Device {
	if networkData == nil {
		networkData = p.NetworkDeviceData
	}
	return kubeletplugin.Device{
		Requests:     p.Device.GetRequestNames(),
		PoolName:     p.Device.GetPoolName(),
		DeviceName:   p.Device.GetDeviceName(),
		CDIDeviceIDs: p.Device.GetCdiDeviceIds(),
		Metadata: &kubeletplugin.DeviceMetadata{
			Attributes:  p.MetadataAttributes(),
			NetworkData: networkData,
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

func NewCheckpoint() *Checkpoint {
	pc := &Checkpoint{
		Checksum: 0,
		V1: &CheckpointV1{
			PreparedClaimsByPodUID: make(PreparedClaimsByPodUID),
		},
	}
	return pc
}

func (cp *Checkpoint) MarshalCheckpoint() ([]byte, error) {
	cp.Checksum = 0
	out, err := json.Marshal(*cp)
	if err != nil {
		return nil, err
	}
	cp.Checksum = checksum.New(out)
	return json.Marshal(*cp)
}

func (cp *Checkpoint) UnmarshalCheckpoint(data []byte) error {
	return json.Unmarshal(data, cp)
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

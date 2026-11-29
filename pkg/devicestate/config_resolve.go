package devicestate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	vfapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// allocationKey uniquely identifies one local allocation result for this driver.
type allocationKey struct {
	Request string
	Driver  string
	Pool    string
	Device  string
	ShareID string
}

// String formats allocation identity for diagnostics and canonical sorting.
func (k allocationKey) String() string {
	return fmt.Sprintf("%s|%s|%s|%s|%s", k.Request, k.Driver, k.Pool, k.Device, k.ShareID)
}

// ResolvedDeviceConfiguration holds the trusted class-sourced config for one allocation result.
type ResolvedDeviceConfiguration struct {
	ClassName string
	Config    *vfapi.VfConfig
}

// ResolvedClaimConfiguration is the output of successful claim configuration resolution.
type ResolvedClaimConfiguration struct {
	ClaimUID            k8stypes.UID
	ConfigPolicyVersion string
	ConfigurationMode   string
	ByKey               map[allocationKey]ResolvedDeviceConfiguration
	// ExistingIfNames maps reserved names to their claim owners, shared per Pod.
	ExistingIfNames map[string]k8stypes.UID
}

// VerifyPreparedClaim checks saved provenance and device identity against freshly resolved configuration.
func VerifyPreparedClaim(claim *resourceapi.ResourceClaim, resolved *ResolvedClaimConfiguration, devices types.PreparedDevices, meta types.PreparedClaimMeta) error {
	invalid := func() error {
		return fmt.Errorf("migration: prepared state not trusted for claim %s/%s", claim.Namespace, claim.Name)
	}
	if meta.LegacyCleanupOnly || meta.ConfigPolicyVersion != resolved.ConfigPolicyVersion || claim.UID != resolved.ClaimUID || len(devices) != len(resolved.ByKey) {
		return invalid()
	}
	seen := make(map[allocationKey]bool, len(devices))
	for _, device := range devices {
		if device == nil || len(claim.Status.ReservedFor) != 1 || device.PodUID != string(claim.Status.ReservedFor[0].UID) || device.ClaimNamespacedName.UID != claim.UID || device.ClaimNamespacedName.Name != claim.Name || device.ClaimNamespacedName.Namespace != claim.Namespace || len(device.Device.RequestNames) != 1 || device.Config == nil {
			return invalid()
		}
		key := allocationKey{Request: device.Device.RequestNames[0], Driver: consts.DriverName, Pool: device.Device.PoolName, Device: device.Device.DeviceName, ShareID: ptr.Deref(device.ShareID, "")}
		entry, ok := resolved.ByKey[key]
		if !ok || seen[key] || vfConfigFingerprintFields(device.Config) != vfConfigFingerprintFields(entry.Config) {
			return invalid()
		}
		seen[key] = true
		if entry.Config.IfName != "" && device.IfName != entry.Config.IfName {
			return invalid()
		}
	}
	fingerprint, err := resolved.Fingerprint()
	if err != nil {
		return fmt.Errorf("claim %s/%s: %w", claim.Namespace, claim.Name, err)
	}
	if meta.ConfigFingerprint != fingerprint {
		return invalid()
	}
	return nil
}

// ResolveClaimConfiguration validates class-only allocation snapshots and resolves independent per-device configurations.
func ResolveClaimConfiguration(
	claim *resourceapi.ResourceClaim,
	configurationMode string,
) (*ResolvedClaimConfiguration, error) {
	if claim == nil {
		return nil, fmt.Errorf("claim is nil")
	}
	configurationMode, err := NormalizeConfigurationMode(configurationMode)
	if err != nil {
		return nil, err
	}
	if err := rejectClaimSpecSRIOVConfig(claim.Spec.Devices.Config); err != nil {
		return nil, fmt.Errorf("claim %s/%s: %w", claim.Namespace, claim.Name, err)
	}
	if claim.Status.Allocation == nil {
		return nil, fmt.Errorf("claim %s/%s: not allocated", claim.Namespace, claim.Name)
	}

	configsByRequest, err := collectAllocatedClassVFConfigs(claim.Status.Allocation.Devices.Config, claim.Status.Allocation.Devices.Results, configurationMode)
	if err != nil {
		return nil, fmt.Errorf("claim %s/%s: %w", claim.Namespace, claim.Name, err)
	}

	byKey := make(map[allocationKey]ResolvedDeviceConfiguration)
	selectedRequests := make(map[string]string)
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != consts.DriverName {
			continue
		}
		className, err := classForRequest(claim, result.Request)
		if err != nil {
			return nil, fmt.Errorf("claim %s/%s request %q: %w", claim.Namespace, claim.Name, result.Request, err)
		}
		parent, _, _ := strings.Cut(result.Request, "/")
		if selected, exists := selectedRequests[parent]; exists && selected != result.Request {
			return nil, fmt.Errorf("claim %s/%s request %q: allocation selects multiple firstAvailable subrequests", claim.Namespace, claim.Name, parent)
		}
		selectedRequests[parent] = result.Request
		if result.Pool == "" || result.Device == "" {
			return nil, fmt.Errorf("claim %s/%s request %q: empty allocation pool or device", claim.Namespace, claim.Name, result.Request)
		}
		cfg := configsByRequest[result.Request].DeepCopy()
		if err := cfg.Validate(configurationMode); err != nil {
			return nil, fmt.Errorf("claim %s/%s request %q: %w", claim.Namespace, claim.Name, result.Request, err)
		}
		key := allocationKeyFromResult(&result)
		if _, duplicate := byKey[key]; duplicate {
			return nil, fmt.Errorf("claim %s/%s: duplicate allocation %s", claim.Namespace, claim.Name, key)
		}
		byKey[key] = ResolvedDeviceConfiguration{
			ClassName: className,
			Config:    cfg,
		}
	}

	if err := validateFixedIfNameUniqueness(byKey); err != nil {
		return nil, fmt.Errorf("claim %s/%s: %w", claim.Namespace, claim.Name, err)
	}

	return &ResolvedClaimConfiguration{
		ClaimUID:            claim.UID,
		ConfigPolicyVersion: consts.DeviceClassAdminConfigPolicyVersion,
		ConfigurationMode:   configurationMode,
		ByKey:               byKey,
	}, nil
}

// classForRequest returns the class selected by an exact or parent/subrequest allocation reference.
func classForRequest(claim *resourceapi.ResourceClaim, reference string) (string, error) {
	parts := strings.Split(reference, "/")
	if len(parts) > 2 || parts[0] == "" || (len(parts) == 2 && parts[1] == "") {
		return "", fmt.Errorf("malformed request reference")
	}
	for _, request := range claim.Spec.Devices.Requests {
		if request.Name != parts[0] {
			continue
		}
		if len(parts) == 1 && request.Exactly != nil && request.Exactly.DeviceClassName != "" {
			return request.Exactly.DeviceClassName, nil
		}
		if len(parts) == 2 && request.Exactly == nil {
			for _, sub := range request.FirstAvailable {
				if sub.Name == parts[1] && sub.DeviceClassName != "" {
					return sub.DeviceClassName, nil
				}
			}
		}
		return "", fmt.Errorf("allocation does not identify an exact request or a selected firstAvailable subrequest")
	}
	return "", fmt.Errorf("allocation references an unknown claim request")
}

// rejectClaimSpecSRIOVConfig rejects this driver's claim configuration regardless of request scope.
func rejectClaimSpecSRIOVConfig(configs []resourceapi.DeviceClaimConfiguration) error {
	for _, c := range configs {
		if c.Opaque == nil {
			continue
		}
		if c.Opaque.Driver == consts.DriverName {
			return fmt.Errorf("opaque configuration for driver %s is not allowed in claim spec (source %q, requests %v)", consts.DriverName, resourceapi.AllocationConfigSourceClaim, c.Requests)
		}
	}
	return nil
}

type decodedClassConfig struct {
	requests []string
	config   *vfapi.VfConfig
}

// collectAllocatedClassVFConfigs validates class configurations and resolves one config per allocated SR-IOV request.
func collectAllocatedClassVFConfigs(
	configs []resourceapi.DeviceAllocationConfiguration,
	results []resourceapi.DeviceRequestAllocationResult,
	configurationMode string,
) (map[string]*vfapi.VfConfig, error) {
	var classConfigs []decodedClassConfig
	for _, cfg := range configs {
		if cfg.Opaque == nil {
			return nil, fmt.Errorf("allocation configuration source %q requires opaque parameters for requests %v", cfg.Source, cfg.Requests)
		}
		if cfg.Opaque.Driver != consts.DriverName {
			continue
		}
		switch cfg.Source {
		case resourceapi.AllocationConfigSourceClass:
		case resourceapi.AllocationConfigSourceClaim:
			return nil, fmt.Errorf("allocation configuration source FromClaim is not allowed for driver %s for requests %v", consts.DriverName, cfg.Requests)
		case "":
			return nil, fmt.Errorf("allocation configuration for driver %s has empty source for requests %v", consts.DriverName, cfg.Requests)
		default:
			return nil, fmt.Errorf("allocation configuration for driver %s has unknown source %q for requests %v", consts.DriverName, cfg.Source, cfg.Requests)
		}

		decoded, err := runtime.Decode(vfapi.Decoder, cfg.Opaque.Parameters.Raw)
		if err != nil {
			// Kubernetes decoder errors can embed the entire opaque payload.
			return nil, fmt.Errorf("invalid VfConfig payload from source %q for requests %v: check apiVersion, kind and schema", cfg.Source, cfg.Requests)
		}
		vfConfig, ok := decoded.(*vfapi.VfConfig)
		if !ok {
			return nil, fmt.Errorf("decoded config from source %q for requests %v is not a VfConfig", cfg.Source, cfg.Requests)
		}
		classConfigs = append(classConfigs, decodedClassConfig{
			requests: append([]string(nil), cfg.Requests...),
			config:   vfConfig.DeepCopy(),
		})
	}
	for _, entry := range classConfigs {
		if err := entry.config.Validate(configurationMode); err != nil {
			return nil, fmt.Errorf("class configuration source %q for requests %v: %w", resourceapi.AllocationConfigSourceClass, entry.requests, err)
		}
	}

	configsByRequest := make(map[string]*vfapi.VfConfig)
	for _, result := range results {
		if result.Driver != consts.DriverName || configsByRequest[result.Request] != nil {
			continue
		}
		cfg, err := resolveConfigForResult(result.Request, classConfigs)
		if err != nil {
			return nil, fmt.Errorf("request %q: %w", result.Request, err)
		}
		configsByRequest[result.Request] = cfg
	}
	return configsByRequest, nil
}

// resolveConfigForResult returns one complete matching config or fresh defaults, rejecting overlaps.
func resolveConfigForResult(resultRequest string, classConfigs []decodedClassConfig) (*vfapi.VfConfig, error) {
	var matched []decodedClassConfig
	for _, entry := range classConfigs {
		if configAppliesToRequest(entry.requests, resultRequest) {
			matched = append(matched, entry)
		}
	}
	switch len(matched) {
	case 0:
		return vfapi.DefaultVfConfig(), nil
	case 1:
		return matched[0].config.DeepCopy(), nil
	default:
		return nil, fmt.Errorf("overlapping class configuration entries for request %q", resultRequest)
	}
}

// configAppliesToRequest matches global, parent-request, or exact subrequest scopes.
func configAppliesToRequest(entryRequests []string, resultRequest string) bool {
	if len(entryRequests) == 0 {
		return true
	}
	parent, _, _ := strings.Cut(resultRequest, "/")
	for _, r := range entryRequests {
		if r == resultRequest {
			return true
		}
		if parent != "" && r == parent {
			return true
		}
	}
	return false
}

// allocationKeyFromResult builds the request/driver/pool/device/share identity for an allocation.
func allocationKeyFromResult(result *resourceapi.DeviceRequestAllocationResult) allocationKey {
	share := ""
	if result.ShareID != nil {
		share = string(*result.ShareID)
	}
	return allocationKey{
		Request: result.Request,
		Driver:  result.Driver,
		Pool:    result.Pool,
		Device:  result.Device,
		ShareID: share,
	}
}

// validateFixedIfNameUniqueness rejects duplicate explicit interface names within a claim.
func validateFixedIfNameUniqueness(byKey map[allocationKey]ResolvedDeviceConfiguration) error {
	seen := make(map[string]allocationKey)
	for key, resolved := range byKey {
		name := resolved.Config.IfName
		if name == "" {
			continue
		}
		if prev, ok := seen[name]; ok {
			return fmt.Errorf("interface name %q used by %s and %s", name, prev, key)
		}
		seen[name] = key
	}
	return nil
}

type fingerprintDevice struct {
	Key       allocationKey           `json:"key"`
	ClassName string                  `json:"className"`
	Config    configFingerprintFields `json:"config"`
}

type configFingerprintFields struct {
	Driver                string `json:"driver,omitempty"`
	AddVhostMount         bool   `json:"addVhostMount,omitempty"`
	IfName                string `json:"ifName,omitempty"`
	NetAttachDefName      string `json:"netAttachDefName,omitempty"`
	NetAttachDefNamespace string `json:"netAttachDefNamespace,omitempty"`
}

// vfConfigFingerprintFields extracts policy fields, excluding generated names and runtime state.
func vfConfigFingerprintFields(cfg *vfapi.VfConfig) configFingerprintFields {
	if cfg == nil {
		return configFingerprintFields{}
	}
	return configFingerprintFields{
		Driver:                cfg.Driver,
		AddVhostMount:         cfg.AddVhostMount,
		IfName:                cfg.IfName,
		NetAttachDefName:      cfg.NetAttachDefName,
		NetAttachDefNamespace: cfg.NetAttachDefNamespace,
	}
}

// Fingerprint computes the canonical allocation and configuration hash on demand for comparison or checkpoint persistence.
func (resolved *ResolvedClaimConfiguration) Fingerprint() (string, error) {
	keys := make([]allocationKey, 0, len(resolved.ByKey))
	for k := range resolved.ByKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return keys[i].String() < keys[j].String()
	})

	devices := make([]fingerprintDevice, 0, len(keys))
	for _, k := range keys {
		entry := resolved.ByKey[k]
		devices = append(devices, fingerprintDevice{
			Key:       k,
			ClassName: entry.ClassName,
			Config:    vfConfigFingerprintFields(entry.Config),
		})
	}

	payload := struct {
		PolicyVersion string              `json:"policyVersion"`
		Mode          string              `json:"mode"`
		ClaimUID      k8stypes.UID        `json:"claimUID"`
		Devices       []fingerprintDevice `json:"devices"`
	}{
		PolicyVersion: resolved.ConfigPolicyVersion,
		Mode:          resolved.ConfigurationMode,
		ClaimUID:      resolved.ClaimUID,
		Devices:       devices,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("fingerprint marshal: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

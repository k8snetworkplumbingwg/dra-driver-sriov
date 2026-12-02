package devicestate

import (
	"fmt"
	"slices"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/dynamic-resource-allocation/resourceclaim"
	"k8s.io/klog/v2"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
)

// GetOpaqueDeviceConfigs returns an ordered list of the configs contained in possibleConfigs for this driver.
//
// Configs can either come from the resource claim itself or from the device
// class associated with the request. Configs coming directly from the resource
// claim take precedence over configs coming from the device class. Moreover,
// configs found later in the list of configs attached to its source take
// precedence over configs found earlier in the list for that source.
//
// All of the configs relevant to the driver from the list of possibleConfigs
// will be returned in order of precedence (from lowest to highest). If no
// configs are found, nil is returned.
func getMapOfOpaqueDeviceConfigForDevice(
	decoder runtime.Decoder,
	possibleConfigs []resourceapi.DeviceAllocationConfiguration,
	autoAttach bool, results []resourceapi.DeviceRequestAllocationResult,
) (map[string]*configapi.VfConfig, error) {
	// Collect all configs in order of reverse precedence.
	var classConfigs []resourceapi.DeviceAllocationConfiguration
	var claimConfigs []resourceapi.DeviceAllocationConfiguration
	var candidateConfigs []resourceapi.DeviceAllocationConfiguration

	for _, config := range possibleConfigs {
		switch config.Source {
		case resourceapi.AllocationConfigSourceClass:
			classConfigs = append(classConfigs, config)
		case resourceapi.AllocationConfigSourceClaim:
			claimConfigs = append(claimConfigs, config)
		default:
			return nil, fmt.Errorf("invalid config source: %v", config.Source)
		}
	}
	candidateConfigs = append(candidateConfigs, classConfigs...)
	candidateConfigs = append(candidateConfigs, claimConfigs...)

	// Decode all configs that are relevant for the driver.
	resultConfigs := make(map[string]*configapi.VfConfig)

	for _, config := range candidateConfigs {
		// If this is nil, the driver doesn't support some future API extension
		// and needs to be updated.
		if config.DeviceConfiguration.Opaque == nil {
			return nil, fmt.Errorf("only opaque parameters are supported by this driver")
		}

		// Configs for different drivers may have been specified because a
		// single request can be satisfied by different drivers. This is not
		// an error -- drivers must skip over other driver's configs in order
		// to support this.
		if config.DeviceConfiguration.Opaque.Driver != consts.DriverName {
			continue
		}

		decodedConfig, err := runtime.Decode(decoder, config.DeviceConfiguration.Opaque.Parameters.Raw)
		if err != nil {
			return nil, fmt.Errorf("error decoding config parameters: %w", err)
		}
		vfConfig, ok := decodedConfig.(*configapi.VfConfig)
		if !ok {
			return nil, fmt.Errorf("decoded config is not a VfConfig")
		}
		if config.Source == resourceapi.AllocationConfigSourceClaim && vfConfig.RequireAutoAttach {
			return nil, fmt.Errorf("requireAutoAttach must come from a DeviceClass")
		}
		requests := sets.New(config.Requests...)
		if len(results) > 0 {
			requests = sets.New[string]()
			for _, result := range results {
				if result.Driver == consts.DriverName && (len(config.Requests) == 0 || slices.Contains(config.Requests, result.Request) || slices.Contains(config.Requests, resourceclaim.BaseRequestRef(result.Request))) {
					requests.Insert(result.Request)
				}
			}
		} else if len(requests) == 0 {
			requests.Insert("")
		}
		for request := range requests {
			resultConfig, found := resultConfigs[request]
			if !found {
				resultConfig = configapi.DefaultVfConfig()
			}
			// Legacy claims may repeat the class reference. Only the class can choose the network.
			if autoAttach && config.Source == resourceapi.AllocationConfigSourceClaim &&
				((vfConfig.NetAttachDefName != "" && vfConfig.NetAttachDefName != resultConfig.NetAttachDefName) ||
					(vfConfig.NetAttachDefNamespace != "" && vfConfig.NetAttachDefNamespace != resultConfig.NetAttachDefNamespace)) {
				return nil, fmt.Errorf("automatic network selection must come from a DeviceClass or device attributes")
			}
			resultConfig.Override(vfConfig)
			resultConfigs[request] = resultConfig
		}
	}

	klog.V(3).InfoS("Result configs", "resultConfigs", resultConfigs)
	return resultConfigs, nil
}

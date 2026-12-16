package devicestate

import (
	"context"
	"fmt"
	"slices"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/dynamic-resource-allocation/resourceclaim"
	"k8s.io/klog/v2"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	drasriovtypes "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// getMapOfOpaqueDeviceConfigForDevice merges this driver's configs for each request.
//
// Configs can either come from the resource claim itself or from the device
// class associated with the request. Configs coming directly from the resource
// claim take precedence over configs coming from the device class. Moreover,
// configs found later in the list of configs attached to its source take
// precedence over configs found earlier in the list for that source.
//
// An eligible Multus request cannot redirect the network selected by its class.
func getMapOfOpaqueDeviceConfigForDevice(
	ctx context.Context,
	decoder runtime.Decoder,
	possibleConfigs []resourceapi.DeviceAllocationConfiguration,
	eligibleRequests sets.Set[string], results []resourceapi.DeviceRequestAllocationResult,
	claimNamespace string,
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
	classNetworks := make(map[string]drasriovtypes.MultusNetwork)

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
		if err := vfConfig.Validate(); err != nil {
			return nil, fmt.Errorf("invalid VfConfig from %s: %w", config.Source, err)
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
			// A claim may repeat the NAD its DeviceClass selected, or name one
			// when the class names none, but must not redirect it. Compare the
			// resolved references: an omitted namespace resolves to the claim's.
			if classRef, ok := classNetworks[request]; ok && config.Source == resourceapi.AllocationConfigSourceClaim && vfConfig.NetAttachDefName != "" {
				claimRefName, claimRefNamespace := vfConfig.NetAttachDefName, vfConfig.NetAttachDefNamespace
				if claimRefNamespace == "" {
					claimRefNamespace = claimNamespace
				}

				if claimRefName != classRef.Name || claimRefNamespace != classRef.Namespace {
					klog.FromContext(ctx).V(2).Info("Rejecting claim NAD redirect", "request", request,
						"claimNADName", claimRefName, "claimNADNamespace", claimRefNamespace,
						"deviceClassNADName", classRef.Name, "deviceClassNADNamespace", classRef.Namespace)
					return nil, fmt.Errorf("claim network conflicts with the DeviceClass network for request %q", request)
				}
			}

			resultConfig.Override(vfConfig)
			if config.Source == resourceapi.AllocationConfigSourceClass && eligibleRequests.Has(request) && resultConfig.NetAttachDefName != "" {
				namespace := resultConfig.NetAttachDefNamespace
				if namespace == "" {
					namespace = claimNamespace
				}
				classNetworks[request] = drasriovtypes.MultusNetwork{Name: resultConfig.NetAttachDefName, Namespace: namespace}
			}
			resultConfigs[request] = resultConfig
		}
	}

	klog.FromContext(ctx).V(3).Info("Result configs", "resultConfigs", resultConfigs)
	return resultConfigs, nil
}

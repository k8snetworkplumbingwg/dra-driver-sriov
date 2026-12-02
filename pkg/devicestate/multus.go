package devicestate

import (
	"context"
	"fmt"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	resourceapi "k8s.io/api/resource/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// resolveMultusNetwork validates and pins the network before binding the VF or checkpointing it.
func (s *Manager) resolveMultusNetwork(ctx context.Context, namespace string, device resourceapi.Device, config *configapi.VfConfig, resourceName, deviceID string) (*types.MultusNetwork, error) {
	if !s.multusAutoAttach {
		if config.RequireAutoAttach {
			return nil, fmt.Errorf("DeviceClass requires automatic Multus attachment to be enabled")
		}
		return nil, nil
	}
	ref := client.ObjectKey{Namespace: namespace, Name: config.NetAttachDefName}
	if config.NetAttachDefNamespace != "" {
		if ref.Name == "" {
			return nil, fmt.Errorf("DeviceClass network namespace requires a NAD name")
		}
		ref.Namespace = config.NetAttachDefNamespace
	}
	name, hasName := device.Attributes[consts.AttributeNetAttachDefName]
	ns, hasNamespace := device.Attributes[consts.AttributeNetAttachDefNamespace]
	// Standalone and VFIO classes may carry a local NAD name on VFs outside Multus.
	_, hasResource := device.Attributes[consts.AttributeMultusResourceName]
	if !config.RequireAutoAttach && config.NetAttachDefNamespace == "" && !hasName && !hasNamespace && !hasResource && resourceName == "" {
		return nil, nil
	}
	if hasName || hasNamespace {
		if name.StringValue == nil || *name.StringValue == "" || ns.StringValue == nil || *ns.StringValue == "" {
			return nil, fmt.Errorf("device attributes must specify both a non-empty NAD name and namespace")
		}
		mapped := client.ObjectKey{Namespace: *ns.StringValue, Name: *name.StringValue}
		if ref.Name != "" && ref != mapped {
			return nil, fmt.Errorf("DeviceClass network %s conflicts with device network %s", ref, mapped)
		}
		ref = mapped
	}
	if ref.Name == "" {
		if config.RequireAutoAttach {
			return nil, fmt.Errorf("required automatic network mapping is missing")
		}
		return nil, nil
	}
	if resourceName == "" || deviceID == "" {
		return nil, fmt.Errorf("network %s requires Multus resourceName and deviceID attributes", ref)
	}
	driver := config.Driver
	if driver == "" {
		current, err := host.GetHelpers().GetDriverByBusAndDevice(deviceID)
		if err != nil {
			return nil, fmt.Errorf("read driver for VF %s: %w", deviceID, err)
		}
		driver = current
	}
	if driver == "" || host.GetHelpers().IsDpdkDriver(driver) {
		return nil, fmt.Errorf("network %s requires a kernel VF driver", ref)
	}
	nad := &nadv1.NetworkAttachmentDefinition{}
	if err := s.k8sClient.Get(ctx, ref, nad); err != nil {
		return nil, fmt.Errorf("get NAD %s: %w", ref, err)
	}
	if !nad.DeletionTimestamp.IsZero() || nad.Annotations[consts.MultusResourceNameAnnotation] != resourceName {
		return nil, fmt.Errorf("NAD %s must be active and advertise %s=%s", ref, consts.MultusResourceNameAnnotation, resourceName)
	}
	return &types.MultusNetwork{Name: nad.Name, Namespace: nad.Namespace, UID: nad.UID}, nil
}

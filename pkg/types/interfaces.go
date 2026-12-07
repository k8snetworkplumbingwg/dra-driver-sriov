package types

import (
	"context"

	resourceapi "k8s.io/api/resource/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
)

// MetadataUpdater updates kubelet plugin request metadata for a claim request.
type MetadataUpdater interface {
	UpdateRequestMetadata(
		ctx context.Context,
		claimNamespace, claimName string,
		claimUID k8stypes.UID,
		requestName string,
		devices []kubeletplugin.Device,
	) error
}

// DeviceStore is the part of the pod manager the NRI plugin uses.
type DeviceStore interface {
	GetClaimsByPodUID(podUID k8stypes.UID) PreparedDevicesByClaimID
	ClaimProvenance(podUID, claimID k8stypes.UID) (PreparedClaimMeta, bool)
	GetDevicesByPodUID(podUID k8stypes.UID) (PreparedDevices, bool)
	UpdatePreparedDeviceNetworkData(device *PreparedDevice, networkData *resourceapi.NetworkDeviceData, seq uint64) error
}

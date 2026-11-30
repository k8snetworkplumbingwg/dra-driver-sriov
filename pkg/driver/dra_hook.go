package driver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	resourceapi "k8s.io/api/resource/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// statusWriteReserve is left before the kubelet's deadline for the rest of the call.
const statusWriteReserve = time.Second

func (d *Driver) PrepareResourceClaims(ctx context.Context, claims []*resourceapi.ResourceClaim) (map[k8stypes.UID]kubeletplugin.PrepareResult, error) {
	result := make(map[k8stypes.UID]kubeletplugin.PrepareResult)
	if len(claims) == 0 {
		return result, nil
	}
	logger := klog.FromContext(ctx).WithName("PrepareResourceClaims")
	logger.V(3).Info("claims", "claims", claims)

	// The claims' status writes share one budget; preparing the devices does not use it.
	statusBudget := cmp.Or(d.prepareStatusTimeout, consts.DefaultPrepareStatusTimeout)

	// we share this between all the claims so we can enumerate network interfaces
	ifNameIndex := 0
	// let's prepare the claims
	for _, claim := range claims {
		logger.V(1).Info("Preparing claim", "claim", claim.UID)
		logger.V(3).Info("Claim", "claim", claim)
		result[claim.UID] = d.prepareResourceClaim(ctx, &statusBudget, &ifNameIndex, claim)
		logger.V(1).Info("Prepared claim", "claim", claim.UID, "result", result[claim.UID])
		if result[claim.UID].Err != nil {
			logger.Error(result[claim.UID].Err, "failed to prepare resource claim", "claim", claim)
		}
	}

	var podUID k8stypes.UID
	for _, claim := range claims {
		if claim != nil && len(claim.Status.ReservedFor) > 0 {
			podUID = claim.Status.ReservedFor[0].UID
			break
		}
	}
	if podUID == "" {
		return result, fmt.Errorf("no pod info found for prepared claims")
	}

	preparedDevices, exists := d.podManager.GetDevicesByPodUID(podUID)
	if !exists && len(claims) > 0 {
		logger.Error(fmt.Errorf("no prepared devices found for pod %s", podUID), "Error preparing devices for claim")
		return result, fmt.Errorf("no prepared devices found for pod %s", podUID)
	}
	// create a global spec file for the pod level environment variables
	pciAddresses := []string{}
	for _, preparedDevice := range preparedDevices {
		device, exist := d.deviceStateManager.GetAllocatableDeviceByName(preparedDevice.Device.DeviceName)
		if !exist {
			baseErr := fmt.Errorf("device not found for device name %s", preparedDevice.Device.DeviceName)
			logger.Error(baseErr, "Error preparing devices for claim")
			if cleanupErr := d.rollbackPreparedClaims(ctx, claims); cleanupErr != nil {
				return result, errors.Join(baseErr, fmt.Errorf("cleanup failed after prepare error: %w", cleanupErr))
			}
			return result, baseErr
		}
		pciAddresses = append(pciAddresses, *device.Attributes[consts.AttributePciAddress].StringValue)
	}

	err := d.cdi.CreateGlobalPodSpecFile(string(podUID), pciAddresses)
	if err != nil {
		logger.Error(err, "Error creating global spec file for pod", "pod", podUID)
		baseErr := fmt.Errorf("error creating global spec file for pod: %w", err)
		if cleanupErr := d.rollbackPreparedClaims(ctx, claims); cleanupErr != nil {
			return result, errors.Join(baseErr, fmt.Errorf("cleanup failed after global spec error: %w", cleanupErr))
		}
		return result, baseErr
	}

	logger.V(3).Info("Prepared claims", "result", result)
	return result, nil
}

// rollbackPreparedClaims rolls back successful claim preparations that were stored in pod manager state.
func (d *Driver) rollbackPreparedClaims(ctx context.Context, claims []*resourceapi.ResourceClaim) error {
	var errs []error
	for _, claim := range claims {
		if claim == nil {
			continue
		}
		var consumer *resourceapi.ResourceClaimConsumerReference
		if refs := claim.Status.ReservedFor; len(refs) == 1 && refs[0].Resource == consts.PodResource && refs[0].APIGroup == "" {
			consumer = &refs[0]
		}
		if err := d.unprepareResourceClaim(ctx, kubeletplugin.NamespacedObject{
			NamespacedName: k8stypes.NamespacedName{
				Name:      claim.Name,
				Namespace: claim.Namespace,
			},
			UID: claim.UID,
		}, consumer); err != nil {
			errs = append(errs, fmt.Errorf("failed to rollback claim %s: %w", claim.UID, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// prepareResourceClaim prepares one claim's devices; its status write draws on statusBudget.
func (d *Driver) prepareResourceClaim(ctx context.Context, statusBudget *time.Duration, ifNameIndex *int, claim *resourceapi.ResourceClaim) kubeletplugin.PrepareResult {
	logger := klog.FromContext(ctx).WithName("prepareResourceClaim")

	// Get pod info from claim
	if len(claim.Status.ReservedFor) == 0 {
		logger.Error(fmt.Errorf("no pod info found for claim %s/%s/%s", claim.Namespace, claim.Name, claim.UID), "Error preparing devices for claim")
		return kubeletplugin.PrepareResult{
			Err: fmt.Errorf("no pod info found for claim %s/%s/%s", claim.Namespace, claim.Name, claim.UID),
		}
	} else if len(claim.Status.ReservedFor) > 1 {
		logger.Error(fmt.Errorf("multiple pods found for claim %s/%s/%s not supported", claim.Namespace, claim.Name, claim.UID), "Error preparing devices for claim")
		return kubeletplugin.PrepareResult{
			Err: fmt.Errorf("multiple pods found for claim %s/%s/%s not supported", claim.Namespace, claim.Name, claim.UID),
		}
	}

	consumer := claim.Status.ReservedFor[0]
	multusAutoAttach := false
	if d.config != nil {
		multusAutoAttach = d.config.Flags.MultusAutoAttach
	}
	if multusAutoAttach && (consumer.Resource != consts.PodResource || consumer.APIGroup != "") {
		return kubeletplugin.PrepareResult{Err: fmt.Errorf("claim %s/%s requires a Pod consumer", claim.Namespace, claim.Name)}
	}

	if claim.Status.Allocation == nil {
		logger.Error(fmt.Errorf("claim not yet allocated"), "Prepare failed", "claim", claim.UID)
		return kubeletplugin.PrepareResult{Err: fmt.Errorf("claim not yet allocated")}
	}

	podUID := consumer.UID

	// check if the pod claim is already prepared and return the prepared devices
	preparedDevices, isAlreadyPrepared := d.podManager.Get(podUID, claim.UID)
	if isAlreadyPrepared {
		if multusAutoAttach {
			if err := d.ensureMultusAttachments(ctx, claim, consumer, preparedDevices); err != nil {
				return kubeletplugin.PrepareResult{Err: err}
			}
		}
		var prepared []kubeletplugin.Device
		for _, preparedDevice := range preparedDevices {
			prepared = append(prepared, preparedDevice.ToKubeletPluginDevice(nil))
		}
		return kubeletplugin.PrepareResult{Devices: prepared}
	}

	// if the pod claim is not prepared, prepare the devices for the claim
	preparedDevices, err := d.deviceStateManager.PrepareDevicesForClaim(ctx, ifNameIndex, claim)
	if err != nil {
		logger.Error(err, "Error preparing devices for claim", "claim", claim.UID)
		return kubeletplugin.PrepareResult{
			Err: fmt.Errorf("error preparing devices for claim %v: %w", claim.UID, err),
		}
	}

	var prepared []kubeletplugin.Device
	for _, preparedDevice := range preparedDevices {
		prepared = append(prepared, preparedDevice.ToKubeletPluginDevice(nil))
	}

	err = d.podManager.Set(podUID, claim.UID, preparedDevices)
	if err != nil {
		logger.Error(err, "Error setting prepared devices for pod into pod manager", "pod", podUID)
		if cleanupErr := d.deviceStateManager.Unprepare(string(claim.UID), preparedDevices); cleanupErr != nil {
			return kubeletplugin.PrepareResult{
				Err: fmt.Errorf("error setting prepared devices for pod %s into pod manager: %w; cleanup failed: %v", podUID, err, cleanupErr),
			}
		}
		return kubeletplugin.PrepareResult{
			Err: fmt.Errorf("error setting prepared devices for pod %s into pod manager: %w", podUID, err),
		}
	}

	deviceStatuses := make([]resourceapi.AllocatedDeviceStatus, 0, len(preparedDevices))
	for _, preparedDevice := range preparedDevices {
		status, statusErr := preparedDevice.AllocatedDeviceStatus()
		if statusErr != nil {
			logger.Error(statusErr, "recording device status with empty config", "device", preparedDevice.Device.GetDeviceName())
		}
		deviceStatuses = append(deviceStatuses, status)
	}

	// Upsert only the prepared devices onto the latest claim, so other entries
	// survive a conflict. The write is best-effort: on failure, log and go on.
	timeout := *statusBudget
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline)-statusWriteReserve)
	}
	start := time.Now()
	statusCtx, cancelStatus := context.WithTimeout(ctx, timeout)
	err = types.UpdateClaimStatusWithRetry(
		statusCtx,
		d.client.ResourceV1().ResourceClaims(claim.Namespace),
		claim.Name,
		claim.UID,
		consts.Backoff,
		types.UpsertDeviceStatuses(deviceStatuses),
	)
	cancelStatus()
	*statusBudget -= time.Since(start)
	if err != nil {
		logger.Error(err, "Failed to update claim status after retries", "claim", claim.UID, "timeout", timeout)
	} else {
		logger.V(2).Info("Updated claim status", "claim", claim.UID, "deviceCount", len(deviceStatuses))
	}

	if multusAutoAttach {
		if err := d.ensureMultusAttachments(ctx, claim, consumer, preparedDevices); err != nil {
			return kubeletplugin.PrepareResult{Err: err}
		}
	}
	logger.V(3).Info("Returning prepared devices for claim", "claim", claim.UID, "prepared", prepared)
	return kubeletplugin.PrepareResult{Devices: prepared}
}

func (d *Driver) UnprepareResourceClaims(ctx context.Context, claims []kubeletplugin.NamespacedObject) (map[k8stypes.UID]error, error) {
	logger := klog.FromContext(ctx).WithName("UnprepareResourceClaims")
	logger.V(1).Info("UnprepareResourceClaims is called", "number of claims", len(claims))
	logger.V(3).Info("claims", "claims", claims)
	result := make(map[k8stypes.UID]error)

	for _, claim := range claims {
		result[claim.UID] = d.unprepareResourceClaim(ctx, claim, nil)
	}

	logger.V(3).Info("Unprepared claims", "result", result)
	return result, nil
}

func (d *Driver) unprepareResourceClaim(ctx context.Context, claim kubeletplugin.NamespacedObject, rollbackConsumer *resourceapi.ResourceClaimConsumerReference) error {
	logger := klog.FromContext(ctx).WithName("unprepareResourceClaim")
	logger.V(1).Info("Unpreparing resource claim", "claim", claim.UID)
	logger.V(3).Info("claim", "claim", claim)

	preparedDevices, found := d.podManager.GetByClaim(claim)
	if !found {
		return nil
	}

	multusAutoAttach := false
	if d.config != nil {
		multusAutoAttach = d.config.Flags.MultusAutoAttach
	}

	if multusAutoAttach && rollbackConsumer != nil {
		if err := d.deleteMultusAttachments(ctx, claim.Namespace, claim.UID, rollbackConsumer); err != nil {
			return err
		}
	}

	if err := d.deviceStateManager.Unprepare(string(claim.UID), preparedDevices); err != nil {
		return fmt.Errorf("error unpreparing devices for claim %v: %w", claim.UID, err)
	}

	if multusAutoAttach && rollbackConsumer == nil {
		if err := d.deleteMultusAttachments(ctx, claim.Namespace, claim.UID, nil); err != nil {
			return err
		}
	}

	// delete the claim from the pod manager
	err := d.podManager.DeleteClaim(claim)
	if err != nil {
		logger.Error(err, "Error deleting claim from pod manager", "claim", claim.UID)
		return fmt.Errorf("error deleting claim %s from pod manager: %w", claim.UID, err)
	}
	return nil
}

func (d *Driver) HandleError(ctx context.Context, err error, msg string) {
	utilruntime.HandleErrorWithContext(ctx, err, msg)
	if !errors.Is(err, kubeletplugin.ErrRecoverable) && d.cancelCtx != nil {
		d.cancelCtx(fmt.Errorf("fatal background error: %w", err))
	}
}

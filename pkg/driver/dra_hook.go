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
	logger := klog.FromContext(ctx).WithName("PrepareResourceClaims")
	if len(claims) == 0 {
		logger.V(1).Info("No claims to prepare")
		return map[k8stypes.UID]kubeletplugin.PrepareResult{}, nil
	}

	logger.V(3).Info("claims", "claims", claims)
	result, err := validatePodConsumer(claims)
	if err != nil {
		logger.Error(err, "Failed to validate claim consumers")
		return result, err
	}

	// The claims' status writes share one budget; preparing the devices does not use it.
	statusBudget := cmp.Or(d.prepareStatusTimeout, consts.DefaultPrepareStatusTimeout)

	// we share this between all the claims so we can enumerate network interfaces
	ifNameIndex := 0

	// prepare the claims
	for _, claim := range claims {
		logger.V(1).Info("Preparing claim", "claim", claim.UID)
		logger.V(3).Info("Claim", "claim", claim)

		result[claim.UID] = d.prepareResourceClaim(ctx, &statusBudget, &ifNameIndex, claim)
		logger.V(1).Info("Prepared claim", "claim", claim.UID, "result", result[claim.UID])
		if result[claim.UID].Err != nil {
			logger.Error(result[claim.UID].Err, "failed to prepare resource claim", "claim", claim)
			// One failed claim invalidates the whole Pod: roll back every claim of
			// the batch, including ones an earlier call prepared, so the kubelet's
			// retry starts from a clean state. The Pod's Multus annotation is the
			// only step that cannot be rolled back, which is why it is published
			// last, after every allocation and the CDI spec succeeded.
			if cleanupErr := d.rollbackPreparedClaims(ctx, claims); cleanupErr != nil {
				return result, errors.Join(result[claim.UID].Err, fmt.Errorf("cleanup failed after prepare error: %w", cleanupErr))
			}
			return result, result[claim.UID].Err
		}
	}

	podUID := claims[0].Status.ReservedFor[0].UID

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

	if err := d.cdi.CreateGlobalPodSpecFile(string(podUID), pciAddresses); err != nil {
		logger.Error(err, "Error creating global spec file for pod", "pod", podUID)
		baseErr := fmt.Errorf("error creating global spec file for pod: %w", err)
		if cleanupErr := d.rollbackPreparedClaims(ctx, claims); cleanupErr != nil {
			return result, errors.Join(baseErr, fmt.Errorf("cleanup failed after global spec error: %w", cleanupErr))
		}
		return result, baseErr
	}

	// Publish the Pod selection after CDI preparation. Rollback leaves existing
	// selections intact, including a patch the API applied before a lost response.
	if d.config != nil && d.config.Flags.MultusAutoAttach {
		if err := d.ensureMultusAttachments(ctx, claims[0].Namespace, claims[0].Status.ReservedFor[0], preparedDevices); err != nil {
			if cleanupErr := d.rollbackPreparedClaims(ctx, claims); cleanupErr != nil {
				return result, errors.Join(err, fmt.Errorf("cleanup failed after Multus reconciliation error: %w", cleanupErr))
			}
			return result, err
		}
	}

	logger.V(3).Info("Prepared claims", "result", result)
	return result, nil
}

// validatePodConsumer requires exactly one Pod reservation per claim, all for the
// same Pod, and reports all violations in the batch. Only Pods are supported in
// every mode: STANDALONE's NRI flow and MULTUS's Pod patch both need the actual
// Pod behind the reservation.
func validatePodConsumer(claims []*resourceapi.ResourceClaim) (map[k8stypes.UID]kubeletplugin.PrepareResult, error) {
	result := make(map[k8stypes.UID]kubeletplugin.PrepareResult)
	var errs []error
	var podUID k8stypes.UID

	seenPod := false
	for _, claim := range claims {
		var err error
		switch len(claim.Status.ReservedFor) {
		case 0:
			err = fmt.Errorf("no pod info found for claim %s/%s/%s", claim.Namespace, claim.Name, claim.UID)
		case 1:
			consumer := claim.Status.ReservedFor[0]
			switch {
			case consumer.Resource != consts.PodResource || consumer.APIGroup != "":
				err = fmt.Errorf("claim %s/%s requires a Pod consumer", claim.Namespace, claim.Name)
			case consumer.UID == "":
				err = fmt.Errorf("no pod info found for claim %s/%s/%s", claim.Namespace, claim.Name, claim.UID)
			case seenPod && consumer.UID != podUID:
				err = fmt.Errorf("claims %s and %s/%s are reserved for different pods", podUID, claim.Namespace, claim.Name)
			}
			if consumer.UID != "" {
				podUID, seenPod = consumer.UID, true
			}
		default:
			err = fmt.Errorf("multiple pods found for claim %s/%s/%s not supported", claim.Namespace, claim.Name, claim.UID)
		}

		if err != nil {
			result[claim.UID] = kubeletplugin.PrepareResult{Err: err}
			errs = append(errs, err)
		}
	}

	return result, errors.Join(errs...)
}

// rollbackPreparedClaims rolls back successful claim preparations that were stored in pod manager state.
func (d *Driver) rollbackPreparedClaims(ctx context.Context, claims []*resourceapi.ResourceClaim) error {
	var errs []error
	for _, claim := range claims {
		if claim == nil {
			continue
		}
		if err := d.unprepareResourceClaim(ctx, kubeletplugin.NamespacedObject{
			NamespacedName: k8stypes.NamespacedName{
				Name:      claim.Name,
				Namespace: claim.Namespace,
			},
			UID: claim.UID,
		}); err != nil {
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

	if claim.Status.Allocation == nil {
		logger.Error(fmt.Errorf("claim not yet allocated"), "Prepare failed", "claim", claim.UID)
		return kubeletplugin.PrepareResult{Err: fmt.Errorf("claim not yet allocated")}
	}

	podUID := claim.Status.ReservedFor[0].UID

	if d.podManager.ClaimCleanupPending(claim.UID) {
		if err := d.unprepareResourceClaim(ctx, kubeletplugin.NamespacedObject{
			NamespacedName: k8stypes.NamespacedName{Namespace: claim.Namespace, Name: claim.Name},
			UID:            claim.UID,
		}); err != nil {
			return kubeletplugin.PrepareResult{Err: fmt.Errorf("finish pending claim cleanup: %w", err)}
		}
	}

	// check if the pod claim is already prepared and return the prepared devices
	preparedDevices, isAlreadyPrepared := d.podManager.Get(podUID, claim.UID)
	if isAlreadyPrepared {
		// Refresh the CDI spec for a still-prepared claim before reusing its IDs.
		if err := d.cdi.CreateClaimSpecFile(preparedDevices); err != nil {
			logger.Error(err, "Error refreshing CDI spec for prepared claim", "claim", claim.UID)
			return kubeletplugin.PrepareResult{Err: fmt.Errorf("error refreshing CDI spec for claim %v: %w", claim.UID, err)}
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

	logger.V(3).Info("Returning prepared devices for claim", "claim", claim.UID, "prepared", prepared)
	return kubeletplugin.PrepareResult{Devices: prepared}
}

func (d *Driver) UnprepareResourceClaims(ctx context.Context, claims []kubeletplugin.NamespacedObject) (map[k8stypes.UID]error, error) {
	logger := klog.FromContext(ctx).WithName("UnprepareResourceClaims")
	logger.V(1).Info("UnprepareResourceClaims is called", "number of claims", len(claims))
	logger.V(3).Info("claims", "claims", claims)
	result := make(map[k8stypes.UID]error)

	for _, claim := range claims {
		result[claim.UID] = d.unprepareResourceClaim(ctx, claim)
	}

	logger.V(3).Info("Unprepared claims", "result", result)
	return result, nil
}

func (d *Driver) unprepareResourceClaim(ctx context.Context, claim kubeletplugin.NamespacedObject) error {
	logger := klog.FromContext(ctx).WithName("unprepareResourceClaim")
	logger.V(1).Info("Unpreparing resource claim", "claim", claim.UID)
	logger.V(3).Info("claim", "claim", claim)

	preparedDevices, found, err := d.podManager.BeginClaimCleanup(claim.UID)
	if err != nil {
		return fmt.Errorf("mark claim %s pending cleanup: %w", claim.UID, err)
	}
	if !found {
		return nil
	}

	if err := d.deviceStateManager.Unprepare(string(claim.UID), preparedDevices); err != nil {
		return fmt.Errorf("error unpreparing devices for claim %v: %w", claim.UID, err)
	}

	// delete the claim from the pod manager
	err = d.podManager.DeleteClaim(claim)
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

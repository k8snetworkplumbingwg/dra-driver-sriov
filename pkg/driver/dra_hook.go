package driver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/devicestate"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// statusWriteReserve is left before the kubelet's deadline for the rest of the call.
const (
	statusWriteReserve   = time.Second
	statusCleanupTimeout = time.Second
)

// PrepareResourceClaims validates claims before cache reuse, device preparation, and Pod CDI publication.
func (d *Driver) PrepareResourceClaims(ctx context.Context, claims []*resourceapi.ResourceClaim) (map[k8stypes.UID]kubeletplugin.PrepareResult, error) {
	logger := klog.FromContext(ctx).WithName("PrepareResourceClaims")
	if len(claims) == 0 {
		return map[k8stypes.UID]kubeletplugin.PrepareResult{}, nil
	}
	result, err := validatePodConsumer(claims)
	if err != nil {
		return result, err
	}
	resolvedByClaim := make(map[k8stypes.UID]*devicestate.ResolvedClaimConfiguration, len(claims))
	batchClaimsByPod := make(map[k8stypes.UID][]*resourceapi.ResourceClaim)
	for _, claim := range claims {
		podUID := claim.Status.ReservedFor[0].UID
		batchClaimsByPod[podUID] = append(batchClaimsByPod[podUID], claim)
		if d.podManager != nil && d.podManager.ClaimCleanupPending(claim.UID) {
			key := kubeletplugin.NamespacedObject{NamespacedName: k8stypes.NamespacedName{Namespace: claim.Namespace, Name: claim.Name}, UID: claim.UID}
			if err := d.unprepareResourceClaim(ctx, key, true); err != nil {
				result[claim.UID] = kubeletplugin.PrepareResult{Err: fmt.Errorf("finish pending claim cleanup: %w", err)}
				continue
			}
		}
		resolved, err := d.resolveResourceClaimConfiguration(claim)
		if err != nil {
			logger.Error(err, "failed to resolve resource claim configuration", "claim", claim.UID)
			result[claim.UID] = kubeletplugin.PrepareResult{Err: err}
			continue
		}
		resolvedByClaim[claim.UID] = resolved
	}
	newlyPrepared := make(map[k8stypes.UID]bool)
	for podUID, podClaims := range batchClaimsByPod {
		var validClaims []*resourceapi.ResourceClaim
		for _, claim := range podClaims {
			if resolvedByClaim[claim.UID] != nil {
				validClaims = append(validClaims, claim)
			}
		}
		if len(validClaims) == 0 {
			continue
		}
		prepared := d.podManager.GetClaimsByPodUID(podUID)
		err := reservePodInterfaceNames(podUID, validClaims, resolvedByClaim, prepared)
		for _, claim := range validClaims {
			if err != nil {
				result[claim.UID] = kubeletplugin.PrepareResult{Err: err}
				continue
			}
			_, cached := prepared[claim.UID]
			newlyPrepared[claim.UID] = !cached
		}
	}
	ifNameIndex := 0
	freshDevices := make(map[k8stypes.UID]types.PreparedDevices)
	var prepareErrors []error
	for _, claim := range claims {
		if result[claim.UID].Err != nil {
			continue
		}
		result[claim.UID], freshDevices[claim.UID] = d.prepareResourceClaim(ctx, &ifNameIndex, claim, resolvedByClaim[claim.UID])
		if result[claim.UID].Err != nil {
			prepareErrors = append(prepareErrors, result[claim.UID].Err)
		}
	}
	for podUID, podClaims := range batchClaimsByPod {
		var failed bool
		var freshClaims []*resourceapi.ResourceClaim
		for _, claim := range podClaims {
			failed = failed || result[claim.UID].Err != nil
			if newlyPrepared[claim.UID] {
				freshClaims = append(freshClaims, claim)
			}
		}
		if failed {
			// Roll back this call's work; rejected cached records are retained for cleanup.
			if err := d.rollbackPreparedClaims(ctx, freshClaims); err != nil {
				return result, err
			}
			for _, claim := range freshClaims {
				if result[claim.UID].Err == nil {
					result[claim.UID] = kubeletplugin.PrepareResult{Err: fmt.Errorf("preparation rolled back after another claim failed")}
				}
			}
		}
		if err := d.publishPodCDI(ctx, podUID, podClaims, result, newlyPrepared); err != nil {
			return result, err
		}
	}
	statusBudget := cmp.Or(d.prepareStatusTimeout, consts.DefaultPrepareStatusTimeout)
	for _, claim := range claims {
		if result[claim.UID].Err == nil && len(freshDevices[claim.UID]) > 0 {
			d.writePreparedClaimStatus(ctx, &statusBudget, claim, freshDevices[claim.UID])
		}
	}
	return result, errors.Join(prepareErrors...)
}

// reservePodInterfaceNames reserves saved and fixed interface names across the Pod's claims.
func reservePodInterfaceNames(podUID k8stypes.UID, claims []*resourceapi.ResourceClaim, resolved map[k8stypes.UID]*devicestate.ResolvedClaimConfiguration, prepared types.PreparedDevicesByClaimID) error {
	owners := make(map[string]k8stypes.UID)
	reserve := func(name string, claimUID k8stypes.UID) error {
		if name == "" {
			return nil
		}
		if owner, exists := owners[name]; exists && owner != claimUID {
			return fmt.Errorf("preflight Pod %s: interface name %q conflicts between claims %s and %s", podUID, name, owner, claimUID)
		}
		owners[name] = claimUID
		return nil
	}
	for claimUID, devices := range prepared {
		for _, device := range devices {
			if device == nil {
				continue
			}
			if err := reserve(device.IfName, claimUID); err != nil {
				return err
			}
		}
	}
	for _, claim := range claims {
		for _, device := range resolved[claim.UID].ByKey {
			if err := reserve(device.Config.IfName, claim.UID); err != nil {
				return err
			}
		}
		// Share one reservation map per Pod; preflight excludes the claim's own names.
		resolved[claim.UID].ExistingIfNames = owners
	}
	return nil
}

// publishPodCDI publishes verified devices and rolls back only new preparations on publication failure.
func (d *Driver) publishPodCDI(ctx context.Context, podUID k8stypes.UID, claims []*resourceapi.ResourceClaim, result map[k8stypes.UID]kubeletplugin.PrepareResult, newlyPrepared map[k8stypes.UID]bool) (err error) {
	// Publish from all currently verified Pod claims, including earlier prepare batches.
	// A rejected record is retained for cleanup and excluded from this publication.
	hasSuccess := false
	successful := make([]*resourceapi.ResourceClaim, 0, len(claims))
	for _, claim := range claims {
		if result[claim.UID].Err == nil {
			hasSuccess = true
			if newlyPrepared[claim.UID] {
				successful = append(successful, claim)
			}
		}
	}
	if !hasSuccess {
		return nil
	}
	var retainedPCI []string
	published := false
	defer func() {
		if err != nil {
			if cleanupErr := d.rollbackPreparedClaims(ctx, successful); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("cleanup failed after Pod CDI publication error: %w", cleanupErr))
			}
			if published {
				var restoreErr error
				if len(retainedPCI) == 0 {
					restoreErr = d.cdi.DeleteSpecFile(string(podUID))
				} else {
					sort.Strings(retainedPCI)
					restoreErr = d.cdi.CreateGlobalPodSpecFile(string(podUID), retainedPCI)
				}
				if restoreErr != nil {
					err = errors.Join(err, fmt.Errorf("restore retained Pod CDI: %w", restoreErr))
				}
			}
		}
	}()
	pciAddresses := []string{}
	var verifiedDevices types.PreparedDevices
	allSucceeded := true
	for _, claim := range claims {
		allSucceeded = allSucceeded && result[claim.UID].Err == nil
	}
	for uid, devices := range d.podManager.GetClaimsByPodUID(podUID) {
		if res, inBatch := result[uid]; inBatch {
			if res.Err != nil {
				continue
			}
			// Fresh and cached batch successes were already verified by prepareResourceClaim.
		} else {
			if len(devices) == 0 {
				continue
			}
			if d.client == nil {
				return fmt.Errorf("cannot verify Pod claim %s: Kubernetes client unavailable", uid)
			}
			claim, err := d.client.ResourceV1().ResourceClaims(devices[0].ClaimNamespacedName.Namespace).Get(ctx, devices[0].ClaimNamespacedName.Name, metav1.GetOptions{})
			if err != nil {
				return fmt.Errorf("cannot verify Pod claim %s: %w", uid, err)
			}
			mode, err := devicestate.NormalizeConfigurationMode(d.config.Flags.ConfigurationMode)
			if err != nil {
				return err
			}
			resolved, err := devicestate.ResolveClaimConfiguration(claim, mode)
			if err != nil {
				return fmt.Errorf("cannot verify Pod claim %s: %w", uid, err)
			}
			meta, _ := d.podManager.ClaimProvenance(podUID, uid)
			if err := devicestate.VerifyPreparedClaim(claim, resolved, devices, meta); err != nil {
				return err
			}
		}
		verifiedDevices = append(verifiedDevices, devices...)
		for _, device := range devices {
			pciAddresses = append(pciAddresses, device.PciAddress)
			if !newlyPrepared[uid] {
				retainedPCI = append(retainedPCI, device.PciAddress)
			}
		}
	}
	sort.Strings(pciAddresses)
	if err := d.cdi.CreateGlobalPodSpecFile(string(podUID), pciAddresses); err != nil {
		return fmt.Errorf("error creating global spec file for pod: %w", err)
	}

	published = true
	if allSucceeded && d.config != nil && consts.IsMultusMode(d.config.Flags.ConfigurationMode) {
		if err := d.ensureMultusAttachments(ctx, claims[0].Namespace, claims[0].Status.ReservedFor[0], verifiedDevices); err != nil {
			return err
		}
	}
	return nil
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
		}, true); err != nil {
			errs = append(errs, fmt.Errorf("failed to rollback claim %s: %w", claim.UID, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// resolveResourceClaimConfiguration checks the Pod reservation and resolves trusted allocation configuration.
func (d *Driver) resolveResourceClaimConfiguration(claim *resourceapi.ResourceClaim) (*devicestate.ResolvedClaimConfiguration, error) {
	if len(claim.Status.ReservedFor) == 0 {
		return nil, fmt.Errorf("no pod info found for claim %s/%s/%s", claim.Namespace, claim.Name, claim.UID)
	}
	if len(claim.Status.ReservedFor) > 1 {
		return nil, fmt.Errorf("multiple pods found for claim %s/%s/%s not supported", claim.Namespace, claim.Name, claim.UID)
	}
	if claim.Status.Allocation == nil {
		return nil, fmt.Errorf("claim not yet allocated")
	}
	if d.config == nil || d.config.Flags == nil {
		return nil, fmt.Errorf("driver configuration is not initialized")
	}
	mode, err := devicestate.NormalizeConfigurationMode(d.config.Flags.ConfigurationMode)
	if err != nil {
		return nil, fmt.Errorf("configuration mode: %w", err)
	}
	resolved, err := devicestate.ResolveClaimConfiguration(claim, mode)
	if err != nil {
		return nil, fmt.Errorf("configuration policy: %w", err)
	}
	return resolved, nil
}

// prepareResourceClaim verifies cached provenance or prepares and checkpoints a resolved claim.
func (d *Driver) prepareResourceClaim(ctx context.Context, ifNameIndex *int, claim *resourceapi.ResourceClaim, resolved *devicestate.ResolvedClaimConfiguration) (kubeletplugin.PrepareResult, types.PreparedDevices) {
	logger := klog.FromContext(ctx).WithName("prepareResourceClaim")

	if resolved == nil {
		var err error
		resolved, err = d.resolveResourceClaimConfiguration(claim)
		if err != nil {
			return kubeletplugin.PrepareResult{Err: err}, nil
		}
	}

	podUID := claim.Status.ReservedFor[0].UID

	if d.podManager.ClaimCleanupPending(claim.UID) {
		if err := d.unprepareResourceClaim(ctx, kubeletplugin.NamespacedObject{
			NamespacedName: k8stypes.NamespacedName{Namespace: claim.Namespace, Name: claim.Name},
			UID:            claim.UID,
		}, false); err != nil {
			return kubeletplugin.PrepareResult{Err: fmt.Errorf("finish pending claim cleanup: %w", err)}, nil
		}
	}

	// check if the pod claim is already prepared and return the prepared devices
	preparedDevices, isAlreadyPrepared := d.podManager.Get(podUID, claim.UID)
	if isAlreadyPrepared {
		meta, known := d.podManager.ClaimProvenance(podUID, claim.UID)
		if !known {
			meta.LegacyCleanupOnly = true
		}
		if err := devicestate.VerifyPreparedClaim(claim, resolved, preparedDevices, meta); err != nil {
			return kubeletplugin.PrepareResult{Err: err}, nil
		}

		if err := d.cdi.EnsureClaimSpecFile(preparedDevices); err != nil {
			logger.Error(err, "Error refreshing CDI spec for prepared claim", "claim", claim.UID)
			return kubeletplugin.PrepareResult{Err: fmt.Errorf("error refreshing CDI spec for claim %v: %w", claim.UID, err)}, nil
		}

		var prepared []kubeletplugin.Device
		for _, preparedDevice := range preparedDevices {
			prepared = append(prepared, preparedDevice.ToKubeletPluginDevice(nil))
		}
		return kubeletplugin.PrepareResult{Devices: prepared}, nil
	}

	if err := d.checkClaimVFAvailability(claim); err != nil {
		return kubeletplugin.PrepareResult{Err: err}, nil
	}

	if resolved.ExistingIfNames == nil {
		resolved.ExistingIfNames = make(map[string]k8stypes.UID)
	}
	for uid, devices := range d.podManager.GetClaimsByPodUID(podUID) {
		meta, _ := d.podManager.ClaimProvenance(podUID, uid)
		if meta.LegacyCleanupOnly || meta.ConfigPolicyVersion != resolved.ConfigPolicyVersion || meta.ConfigFingerprint == "" {
			return kubeletplugin.PrepareResult{Err: fmt.Errorf("migration: legacy prepared state blocks new preparation for Pod %s", podUID)}, nil
		}
		for _, device := range devices {
			if device != nil && device.IfName != "" {
				resolved.ExistingIfNames[device.IfName] = uid
			}
		}
	}

	// if the pod claim is not prepared, prepare the devices for the claim
	checkpointed := false
	checkpointFunc := func(devices types.PreparedDevices) error {
		if err := d.podManager.CheckpointPreparation(podUID, claim.UID, devices); err != nil {
			return err
		}
		checkpointed = true
		return nil
	}

	preparedDevices, err := d.deviceStateManager.PrepareDevicesForClaimWithCheckpoint(ctx, ifNameIndex, claim, resolved, checkpointFunc)
	if err != nil {
		logger.Error(err, "Error preparing devices for claim", "claim", claim.UID)
		return kubeletplugin.PrepareResult{
			Err: fmt.Errorf("error preparing devices for claim %v: %w", claim.UID, err),
		}, nil
	}

	var prepared []kubeletplugin.Device
	for _, preparedDevice := range preparedDevices {
		prepared = append(prepared, preparedDevice.ToKubeletPluginDevice(nil))
	}

	fingerprint, err := resolved.Fingerprint()
	if err == nil {
		meta := &types.PreparedClaimMeta{ConfigPolicyVersion: resolved.ConfigPolicyVersion, ConfigFingerprint: fingerprint}
		if checkpointed {
			err = d.podManager.CompletePreparation(podUID, claim.UID, preparedDevices, meta)
		} else {
			err = d.podManager.Set(podUID, claim.UID, preparedDevices, meta)
		}
	}

	if err != nil {
		logger.Error(err, "Error setting prepared devices for pod into pod manager", "pod", podUID)
		if !checkpointed {
			if cleanupErr := d.deviceStateManager.Unprepare(string(claim.UID), preparedDevices); cleanupErr != nil {
				return kubeletplugin.PrepareResult{
					Err: fmt.Errorf("error setting prepared devices for pod %s into pod manager: %w; cleanup failed: %v", podUID, err, cleanupErr),
				}, nil
			}
		}
		return kubeletplugin.PrepareResult{
			Err: fmt.Errorf("error setting prepared devices for pod %s into pod manager: %w", podUID, err),
		}, nil
	}

	logger.V(3).Info("Returning prepared devices for claim", "claim", claim.UID, "prepared", prepared)
	return kubeletplugin.PrepareResult{Devices: prepared}, preparedDevices
}

func (d *Driver) UnprepareResourceClaims(ctx context.Context, claims []kubeletplugin.NamespacedObject) (map[k8stypes.UID]error, error) {
	logger := klog.FromContext(ctx).WithName("UnprepareResourceClaims")
	logger.V(1).Info("UnprepareResourceClaims is called", "number of claims", len(claims))
	logger.V(3).Info("claims", "claims", claims)
	result := make(map[k8stypes.UID]error)

	for _, claim := range claims {
		result[claim.UID] = d.unprepareResourceClaim(ctx, claim, false)
	}

	logger.V(3).Info("Unprepared claims", "result", result)
	return result, nil
}

// unprepareResourceClaim cleans saved state, removing shared Pod CDI only for the last claim.
func (d *Driver) unprepareResourceClaim(ctx context.Context, claim kubeletplugin.NamespacedObject, rollback bool) error {
	logger := klog.FromContext(ctx).WithName("unprepareResourceClaim")
	logger.V(1).Info("Unpreparing resource claim", "claim", claim.UID)
	logger.V(3).Info("claim", "claim", claim)

	clearDeletingClaim := rollback
	if !rollback {
		clearDeletingClaim = d.podManager.ClaimCleanupPending(claim.UID)
	}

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

	if len(preparedDevices) > 0 && d.client != nil {
		// Status is best effort once the hardware has been released.
		statusCtx, cancel := context.WithTimeout(ctx, statusCleanupTimeout)
		removeStatuses := types.RemovePreparedDeviceStatuses(preparedDevices)
		_ = types.UpdateClaimStatusWithConflictRetry(statusCtx, d.client.ResourceV1().ResourceClaims(claim.Namespace),
			claim.Name, claim.UID, func(latest *resourceapi.ResourceClaim) (bool, error) {
				if !clearDeletingClaim && latest.DeletionTimestamp != nil {
					return false, nil
				}
				return removeStatuses(latest)
			})
		cancel()
	}

	// Keep shared CDI until the last claim is released, including rollback retries.
	if len(preparedDevices) > 0 && preparedDevices[0] != nil {
		podUID := k8stypes.UID(preparedDevices[0].PodUID)
		if podUID != "" && len(d.podManager.GetClaimsByPodUID(podUID)) == 1 {
			if err := d.cdi.DeleteSpecFile(string(podUID)); err != nil {
				return fmt.Errorf("error deleting CDI spec file for Pod %s: %w", podUID, err)
			}
		}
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

func validatePodConsumer(claims []*resourceapi.ResourceClaim) (map[k8stypes.UID]kubeletplugin.PrepareResult, error) {
	result := make(map[k8stypes.UID]kubeletplugin.PrepareResult)
	var errs []error
	var podUID k8stypes.UID

	seenPod := false
	for _, claim := range claims {
		if claim == nil {
			return result, fmt.Errorf("nil ResourceClaim")
		}
		var err error
		switch len(claim.Status.ReservedFor) {
		case 0:
			err = fmt.Errorf("claim %s/%s/%s has no reservations", claim.Namespace, claim.Name, claim.UID)
		case 1:
			consumer := claim.Status.ReservedFor[0]
			switch {
			case consumer.Resource != consts.PodResource || consumer.APIGroup != "":
				err = fmt.Errorf("claim %s/%s requires a Pod consumer", claim.Namespace, claim.Name)
			case consumer.UID == "":
				err = fmt.Errorf("claim %s/%s/%s Pod reservation is missing a UID", claim.Namespace, claim.Name, claim.UID)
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

func (d *Driver) checkClaimVFAvailability(claim *resourceapi.ResourceClaim) error {
	requestedPCI := sets.New[string]()
	for _, allocation := range claim.Status.Allocation.Devices.Results {
		if allocation.Driver != consts.DriverName {
			continue
		}

		device, found := d.deviceStateManager.GetAllocatableDeviceByName(allocation.Device)
		if !found {
			return fmt.Errorf("device %s not found in allocatable devices", allocation.Device)
		}

		pci := device.Attributes[consts.AttributePciAddress].StringValue
		if pci == nil || *pci == "" {
			return fmt.Errorf("device %s has no PCI address", allocation.Device)
		}
		requestedPCI.Insert(*pci)
	}
	return d.podManager.CheckVFAvailability(claim.UID, requestedPCI)
}

func (d *Driver) writePreparedClaimStatus(ctx context.Context, statusBudget *time.Duration, claim *resourceapi.ResourceClaim, preparedDevices types.PreparedDevices) {
	logger := klog.FromContext(ctx)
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
	err := types.UpdateClaimStatusWithRetry(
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
}

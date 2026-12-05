package driver

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	resourceapi "k8s.io/api/resource/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/preparedstate"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// PrepareResourceClaims keeps the store open for the entire kubelet
// callback, including host operations and the final write for each claim.
func (d *Driver) PrepareResourceClaims(ctx context.Context, claims []*resourceapi.ResourceClaim) (map[k8stypes.UID]kubeletplugin.PrepareResult, error) {
	result := make(map[k8stypes.UID]kubeletplugin.PrepareResult)
	finish, err := d.store.BeginOperation()
	if err != nil {
		return nil, err
	}
	defer finish()
	if len(claims) == 0 {
		return result, nil
	}
	if err := d.store.ReadyForWrite(); err != nil {
		return nil, err
	}
	for _, claim := range claims {
		if claim == nil {
			return nil, errors.New("missing ResourceClaim")
		}
	}
	result, err = validatePodConsumer(claims)
	if err != nil {
		return result, err
	}
	// Keep the pod snapshot stable through the final Multus patch. A failed
	// callback can resume the durable reservations on the kubelet's next retry.
	consumer := claims[0].Status.ReservedFor[0]
	locks := d.store.PodOperationLocks()
	locks.LockKey(string(consumer.UID))
	defer func() { _ = locks.UnlockKey(string(consumer.UID)) }()
	failed := false
	for _, claim := range claims {
		result[claim.UID] = d.prepareReserved(ctx, claim)
		failed = failed || result[claim.UID].Err != nil
	}
	if !failed && d.config != nil && consts.IsMultusMode(d.config.Flags.ConfigurationMode) {
		records, err := d.store.ClaimsForPod(consumer.UID)
		if err != nil {
			return result, err
		}
		var devices types.PreparedDevices
		var pending []preparedstate.ClaimSnapshot
		for _, record := range records {
			if err := d.store.ClaimReady(record); err != nil {
				return result, err
			}
			if record.Phase != preparedstate.Prepared {
				return result, fmt.Errorf("claim %q is still %s", record.ClaimUID, record.Phase)
			}
			devices = append(devices, record.Devices...)
			if record.MultusPending {
				pending = append(pending, record.Snapshot())
			}
		}
		if err := d.ensureMultusAttachments(ctx, claims[0].Namespace, consumer, devices); err != nil {
			return result, err
		}
		if err := d.store.FinishMultusPrepare(pending); err != nil {
			return result, err
		}
	}
	return result, nil
}

// prepareReserved resumes the recorded preparation when kubelet retries. The
// pod lock spans host operations so NRI cannot change the snapshot meanwhile.
func (d *Driver) prepareReserved(ctx context.Context, claim *resourceapi.ResourceClaim) kubeletplugin.PrepareResult {
	if claim.UID == "" || claim.Status.Allocation == nil || len(claim.Status.ReservedFor) != 1 || claim.Status.ReservedFor[0].UID == "" {
		return kubeletplugin.PrepareResult{Err: errors.New("expected an allocated claim with a UID and one reserved pod")}
	}
	record, err := d.store.Get(claim.UID)
	fresh := errors.Is(err, preparedstate.ErrClaimNotFound)
	if fresh {
		local := false
		for _, allocation := range claim.Status.Allocation.Devices.Results {
			if allocation.Driver == consts.DriverName {
				local = true
				break
			}
		}
		if !local {
			return kubeletplugin.PrepareResult{}
		}
		if err := d.deviceStateManager.InspectAndReserveClaim(ctx, d.store, claim); err != nil {
			return kubeletplugin.PrepareResult{Err: err}
		}
		record, err = d.store.Get(claim.UID)
	}
	if err != nil {
		return kubeletplugin.PrepareResult{Err: err}
	}
	if fresh {
		err = d.deviceStateManager.PrepareReservedClaim(ctx, d.store, record.Snapshot())
	} else {
		if err := d.store.ClaimReady(record); err != nil {
			return kubeletplugin.PrepareResult{Err: err}
		}
		err = d.deviceStateManager.ResumeReservation(ctx, d.store, claim, record)
	}
	if err != nil {
		return kubeletplugin.PrepareResult{Err: err}
	}
	result := kubeletplugin.PrepareResult{}
	for _, vf := range record.Devices {
		if vf == nil {
			return kubeletplugin.PrepareResult{Err: fmt.Errorf("claim %q contains a missing VF", claim.UID)}
		}
		result.Devices = append(result.Devices, vf.ToKubeletPluginDevice())
	}
	return result
}

func (d *Driver) unprepareReserved(ctx context.Context, claim kubeletplugin.NamespacedObject) error {
	record, err := d.store.Get(claim.UID)
	if errors.Is(err, preparedstate.ErrClaimNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	pod := string(record.PodUID)
	locks := d.store.PodOperationLocks()
	locks.LockKey(pod)
	defer func() { _ = locks.UnlockKey(pod) }()
	current, err := d.store.Get(claim.UID)
	if errors.Is(err, preparedstate.ErrClaimNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if current.Incarnation != record.Incarnation {
		return preparedstate.ErrStalePreparation
	}
	if current.Phase != preparedstate.Unpreparing {
		if err := d.store.BeginUnprepare(current.Snapshot()); err != nil {
			return err
		}
		current, err = d.store.Get(claim.UID)
		if err != nil {
			return err
		}
	}
	return d.deviceStateManager.ResumeTeardown(ctx, d.store, current)
}

// RecoverPreparedClaims retries each startup reservation under the same pod lock
// as kubelet and NRI. Only the pending incarnations wait for verification.
// Their durable reservations keep the VFs unavailable to other claims.
func (d *Driver) RecoverPreparedClaims(ctx context.Context) error {
	claims, err := d.store.Claims()
	if err != nil {
		return err
	}
	d.store.StartClaimRecovery(claims)
	delay := 3 * time.Second
	for len(claims) > 0 {
		pending := claims[:0]
		for _, snapshot := range claims {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := d.recoverClaim(ctx, snapshot); err != nil {
				klog.FromContext(ctx).Error(err, "Retrying prepared-claim recovery", "claim", snapshot.ClaimUID, "phase", snapshot.Phase, "retryAfter", delay)
				pending = append(pending, snapshot)
				continue
			}
			d.store.FinishClaimRecovery(snapshot)
		}
		claims = pending
		if len(claims) > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
				delay = min(2*delay, time.Minute)
			}
		}
	}
	return nil
}

func (d *Driver) recoverClaim(ctx context.Context, snapshot *preparedstate.ClaimRecord) error {
	key := string(snapshot.PodUID)
	locks := d.store.PodOperationLocks()
	locks.LockKey(key)
	defer func() { _ = locks.UnlockKey(key) }()
	current, err := d.store.Get(snapshot.ClaimUID)
	if errors.Is(err, preparedstate.ErrClaimNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if current.Incarnation != snapshot.Incarnation {
		return nil
	}
	if current.Phase == preparedstate.Unpreparing {
		return d.deviceStateManager.ResumeTeardown(ctx, d.store, current)
	}
	// Bound API and NAD reads while holding the pod lock so an unreachable
	// apiserver cannot starve kubelet teardown or NRI Stop callbacks.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	claim, err := d.client.ResourceV1().ResourceClaims(current.ClaimNamespace).Get(ctx, current.ClaimName, metav1.GetOptions{})
	// A deleted UID cannot come back. Keep the reservation until kubelet
	// unprepares it, even if another claim now has the same name.
	if apierrors.IsNotFound(err) || (err == nil && claim.UID != current.ClaimUID) {
		d.store.AwaitUnprepare(current)
		klog.FromContext(ctx).Info("Original ResourceClaim is gone, awaiting unprepare", "claim", current.ClaimUID, "pod", current.PodUID)
		return nil
	}
	if err != nil {
		return err
	}
	return d.deviceStateManager.ResumeReservation(ctx, d.store, claim, current)
}

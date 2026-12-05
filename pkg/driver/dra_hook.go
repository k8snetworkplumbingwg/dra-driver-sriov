package driver

import (
	"context"
	"errors"
	"fmt"

	resourceapi "k8s.io/api/resource/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
)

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

func (d *Driver) UnprepareResourceClaims(ctx context.Context, claims []kubeletplugin.NamespacedObject) (map[k8stypes.UID]error, error) {
	logger := klog.FromContext(ctx).WithName("UnprepareResourceClaims")
	logger.V(1).Info("UnprepareResourceClaims is called", "number of claims", len(claims))
	logger.V(3).Info("claims", "claims", claims)
	result := make(map[k8stypes.UID]error)
	finish, err := d.store.BeginOperation()
	if err != nil {
		return nil, err
	}
	defer finish()
	for _, claim := range claims {
		result[claim.UID] = d.unprepareReserved(ctx, claim)
	}
	logger.V(3).Info("Unprepared claims", "result", result)
	return result, nil
}

func (d *Driver) HandleError(ctx context.Context, err error, msg string) {
	utilruntime.HandleErrorWithContext(ctx, err, msg)
	if !errors.Is(err, kubeletplugin.ErrRecoverable) && d.cancelCtx != nil {
		d.cancelCtx(fmt.Errorf("fatal background error: %w", err))
	}
}

package preparedstate

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	resourceclient "k8s.io/client-go/kubernetes/typed/resource/v1"
	"k8s.io/klog/v2"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// RunStatusPublisher publishes queued ResourceClaim updates until ctx ends.
// Start one publisher per open store in either deployment mode.
func (s *Store) RunStatusPublisher(ctx context.Context, client resourceclient.ResourceV1Interface) {
	retry := time.NewTicker(15 * time.Second)
	defer retry.Stop()
	for ctx.Err() == nil {
		s.publishPendingStatuses(ctx, client)
		select {
		case <-ctx.Done():
			return
		case <-s.publicationWake:
		case <-retry.C:
		}
	}
}

// publishPendingStatuses processes each claim in generation order. A retryable failure
// leaves that claim's backlog intact and lets other claims make progress.
func (s *Store) publishPendingStatuses(ctx context.Context, client resourceclient.ResourceV1Interface) {
	claims, err := s.ClaimsWithPendingPublications()
	if err != nil {
		klog.FromContext(ctx).Error(err, "Reading pending claim status updates")
		return
	}
	for _, claim := range claims {
		for _, update := range claim.PendingPublications {
			if ctx.Err() != nil {
				return
			}
			if err := s.publishClaimStatus(ctx, client, claim, update); err != nil {
				klog.FromContext(ctx).Error(err, "Claim status update remains pending", "claim", claim.ClaimUID, "generation", update.Generation)
				break
			}
		}
	}
}

// publishClaimStatus retries one queued device or network status update while
// the claim remains reserved for the pod. It acknowledges the update locally
// on success, permanent rejection, or loss of the claim, reservation, or allocation.
// Other errors leave the update pending for the next publisher pass.
func (s *Store) publishClaimStatus(ctx context.Context, client resourceclient.ResourceV1Interface, claim *ClaimRecord, update PendingPublication) error {
	var apply types.ClaimStatusMutation
	switch update.Kind {
	case UpsertDeviceStatus:
		apply = types.UpsertAllocatedDeviceStatuses(update.Devices)
	case PatchNetworkStatus:
		apply = types.PatchDeviceNetworkStatuses(update.Devices)
	default:
		return fmt.Errorf("unknown claim status publication kind %q", update.Kind)
	}
	err := s.applyCurrentPublication(ctx, client, claim, update, apply)
	if errors.Is(err, ErrStalePreparation) {
		return nil
	}
	if err != nil {
		switch {
		case apierrors.IsNotFound(err), errors.Is(err, types.ErrClaimReleased), errors.Is(err, types.ErrDeviceNotAllocated):
			klog.FromContext(ctx).V(2).Info("Discarding obsolete claim status", "claim", claim.ClaimUID, "generation", update.Generation, "reason", err)
		case types.IsPermanentStatusUpdateError(err):
			klog.FromContext(ctx).Error(err, "Discarding rejected claim status", "claim", claim.ClaimUID, "generation", update.Generation)
		default:
			return err
		}
	}

	// Acknowledgement advances the claim revision. Serialize that local write
	// with sandbox callbacks so it cannot invalidate an in-flight CNI result.
	// The API request above runs outside both this lock and the bbolt transaction.
	pod := string(claim.PodUID)
	s.podOperationLocks.LockKey(pod)
	defer func() { _ = s.podOperationLocks.UnlockKey(pod) }()
	err = s.CompletePublication(claim.ClaimUID, claim.Incarnation, update.Generation)
	// Teardown may have superseded the update while we waited for the pod lock.
	if errors.Is(err, ErrClaimNotFound) || errors.Is(err, ErrStalePreparation) {
		return nil
	}
	return err
}

// Recheck the queue under the teardown lock. The scan may predate unprepare
// or even a new preparation of the same UID. Bound the time teardown can wait
// for an in-flight request without holding the pod lock across API calls.
func (s *Store) applyCurrentPublication(ctx context.Context, client resourceclient.ResourceV1Interface, claim *ClaimRecord, update PendingPublication, apply types.ClaimStatusMutation) error {
	key := string(claim.ClaimUID)
	s.publicationLocks.LockKey(key)
	defer func() { _ = s.publicationLocks.UnlockKey(key) }()
	current, err := s.Get(claim.ClaimUID)
	if errors.Is(err, ErrClaimNotFound) {
		return ErrStalePreparation
	}
	if err != nil {
		return err
	}
	if current.Phase != Prepared || current.Incarnation != claim.Incarnation ||
		len(current.PendingPublications) == 0 || current.PendingPublications[0].Generation != update.Generation {
		return ErrStalePreparation
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return types.UpdateClaimStatusWithRetry(ctx, client.ResourceClaims(claim.ClaimNamespace), claim.ClaimName,
		claim.ClaimUID, consts.Backoff, types.WhileReservedForPod(claim.PodUID, apply))
}

// wakeStatusPublisher runs after a transaction that queued an update commits.
// One signal prompts a scan of all pending records, so a second commit can
// leave an existing signal in the channel and return immediately.
func (s *Store) wakeStatusPublisher() {
	select {
	case s.publicationWake <- struct{}{}:
	default:
	}
}

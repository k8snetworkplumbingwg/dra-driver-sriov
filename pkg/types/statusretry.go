/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package types

import (
	"context"
	"fmt"

	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

// conflictRetries is how often a conflict is retried at once, within one backoff step.
const conflictRetries = 5

// IsPermanentStatusUpdateError reports whether a failed status update will keep
// failing the same way, so retrying the same request only burns the backoff and
// hides the real error. An invalid (for example a duplicate device key), forbidden
// or not-found response is permanent. Everything else, including conflicts (which
// the caller handles by refetching and merging) and transient failures such as
// server timeouts, throttling and network errors, is worth retrying, so callers
// treat a non-permanent error as retryable rather than enumerate every one.
func IsPermanentStatusUpdateError(err error) bool {
	return apierrors.IsInvalid(err) ||
		apierrors.IsForbidden(err) ||
		apierrors.IsNotFound(err)
}

// ResourceClaimStatusClient is the subset of the generated ResourceClaim client
// that UpdateClaimStatusWithRetry needs. Both the typed client returned by
// ResourceV1().ResourceClaims(namespace) and the fake client used in tests
// satisfy it.
type ResourceClaimStatusClient interface {
	UpdateStatus(ctx context.Context, resourceClaim *resourceapi.ResourceClaim, opts metav1.UpdateOptions) (*resourceapi.ResourceClaim, error)
	Get(ctx context.Context, name string, opts metav1.GetOptions) (*resourceapi.ResourceClaim, error)
}

// ClaimStatusMutation changes a fetched claim. It reruns on every attempt, so no side effects.
type ClaimStatusMutation func(claim *resourceapi.ResourceClaim) (changed bool, err error)

// UpdateClaimStatusWithConflictRetry applies a status mutation, retrying conflicts and logging unexpected failures.
func UpdateClaimStatusWithConflictRetry(ctx context.Context, claims ResourceClaimStatusClient, name string, uid k8stypes.UID, mutate ClaimStatusMutation) error {
	attempt, err := claimStatusUpdateAttempt(claims, name, uid, mutate)
	if err == nil {
		_, err = retryClaimStatusConflicts(ctx, attempt)
	}

	if err != nil && !apierrors.IsNotFound(err) {
		klog.FromContext(ctx).Error(err, "Failed to update claim status", "claim", uid, "name", name)
	}

	return err
}

// UpdateClaimStatusWithRetry gets the claim, applies mutate and updates the
// status, retrying a conflict at once and a transient error after a backoff
// step. It stops on a permanent error, a mutation error or a recreated claim,
// and returns the last API error rather than the backoff's timeout.
func UpdateClaimStatusWithRetry(
	ctx context.Context,
	claims ResourceClaimStatusClient,
	name string,
	uid k8stypes.UID,
	backoff wait.Backoff,
	mutate ClaimStatusMutation,
) error {
	attempt, err := claimStatusUpdateAttempt(claims, name, uid, mutate)
	if err != nil {
		return err
	}
	logger := klog.FromContext(ctx).WithName("UpdateClaimStatusWithRetry")

	var lastErr error
	err = wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		mutationFailed, err := retryClaimStatusConflicts(ctx, attempt)
		if err == nil {
			return true, nil
		}
		// The request itself was cut short; there is nothing left to retry.
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		lastErr = err
		if mutationFailed || IsPermanentStatusUpdateError(err) {
			return false, err
		}
		logger.V(2).Info("Retrying claim status update", "claim", uid, "error", err.Error())
		return false, nil
	})

	// ExponentialBackoff reports its own timeout once the steps are exhausted;
	// surface the last real error instead so the caller can see what failed.
	// A context cancellation is itself the reason the loop ended (for example the
	// NRI runner shutting down), so leave it in place rather than masking it.
	if err != nil && lastErr != nil && ctx.Err() == nil {
		return lastErr
	}
	return err
}

// retryClaimStatusConflicts refetches the claim after a conflict within the retry limit and context budget.
func retryClaimStatusConflicts(ctx context.Context, attempt func(context.Context) (bool, error)) (bool, error) {
	var err error
	for range conflictRetries {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}

		var mutationFailed bool
		mutationFailed, err = attempt(ctx)
		// A mutation is deterministic, so a failed one is not retried.
		if mutationFailed || !apierrors.IsConflict(err) {
			return mutationFailed, err
		}
	}
	return false, err
}

// claimStatusUpdateAttempt builds an attempt that distinguishes mutation failures from API errors.
func claimStatusUpdateAttempt(claims ResourceClaimStatusClient, name string, uid k8stypes.UID, mutate ClaimStatusMutation) (func(context.Context) (bool, error), error) {
	if name == "" || uid == "" {
		return nil, fmt.Errorf("claim status update needs the claim name and UID, got name %q and UID %q", name, uid)
	}

	if mutate == nil {
		return nil, fmt.Errorf("claim status update for %s needs a mutation", name)
	}

	return func(ctx context.Context) (bool, error) {
		claim, err := claims.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}

		// A claim recreated under the same name is a different object.
		if claim.UID != uid {
			return false, fmt.Errorf("claim %s was replaced (UID %s is now %s): %w",
				name, uid, claim.UID,
				apierrors.NewNotFound(resourceapi.Resource("resourceclaims"), name))
		}

		changed, err := mutate(claim)
		if err != nil {
			return true, err
		}
		if !changed {
			klog.FromContext(ctx).V(2).Info("Claim status already up to date", "claim", uid)
			return false, nil
		}

		_, err = claims.UpdateStatus(ctx, claim, metav1.UpdateOptions{})
		return false, err
	}, nil
}

package preparedstate

import (
	"errors"
	"fmt"

	bolt "go.etcd.io/bbolt"
)

// Claims returns independent snapshots for startup reconciliation.
func (s *Store) Claims() ([]*ClaimRecord, error) {
	return s.matchingClaims(func(*ClaimRecord) bool { return true })
}

// BeginRecovery checks ownership before registering callbacks. Never assume a
// copied database or a record from another network mode belongs to this node.
func (s *Store) BeginRecovery(node, owner string) error {
	s.recovering.Store(true)
	s.awaitingRuntime.Store(owner == OwnerNRI)
	claims, err := s.Claims()
	if err != nil {
		return err
	}
	for _, claim := range claims {
		id := claim.Identity
		if id.Fingerprint == "" {
			return fmt.Errorf("claim %q has no allocation fingerprint", claim.ClaimUID)
		}
		if id.NodeName != node || id.AttachmentOwner != owner {
			return fmt.Errorf("claim %q belongs to node %q and network owner %q (configured %q, %q)", claim.ClaimUID, id.NodeName, id.AttachmentOwner, node, owner)
		}
	}
	return nil
}

// RuntimeSynchronized admits standalone operations after NRI has supplied its
// sandbox inventory. Orphans retain their reservations until cleanup succeeds.
func (s *Store) RuntimeSynchronized() { s.awaitingRuntime.Store(false) }

type recoveryState int

const (
	verifying recoveryState = iota
	awaitingUnprepare
)

// StartClaimRecovery opens admission for unrelated work once every startup
// reservation is individually gated. A replacement gets a new incarnation.
func (s *Store) StartClaimRecovery(claims []*ClaimRecord) {
	for _, claim := range claims {
		s.claimRecovery.Store(claim.Incarnation, verifying)
	}
	s.recovering.Store(false)
}

// FinishClaimRecovery releases the gate after verification or removal.
func (s *Store) FinishClaimRecovery(claim *ClaimRecord) {
	s.claimRecovery.CompareAndDelete(claim.Incarnation, verifying)
}

// AwaitUnprepare keeps a missing claim fenced from prepare and NRI ADD
// without delaying startup. Only kubelet teardown may release its VFs.
func (s *Store) AwaitUnprepare(claim *ClaimRecord) {
	s.claimRecovery.Store(claim.Incarnation, awaitingUnprepare)
}

// ClaimReady guards reuse and attachment until startup verifies the claim.
func (s *Store) ClaimReady(claim *ClaimRecord) error {
	state, pending := s.claimRecovery.Load(claim.Incarnation)
	if !pending {
		return nil
	}
	if state == awaitingUnprepare {
		return fmt.Errorf("claim %q is awaiting unprepare", claim.ClaimUID)
	}
	return fmt.Errorf("claim %q recovery in progress", claim.ClaimUID)
}

// Ready checks startup gates and store access without committing a probe write.
func (s *Store) Ready() error {
	if err := s.db.View(s.checkReady); err != nil {
		return err
	}
	// Claims awaiting unprepare still block reuse but need no further verification.
	var pending error
	s.claimRecovery.Range(func(_, state any) bool {
		if state == awaitingUnprepare {
			return true
		}
		pending = errors.New("prepared-claim recovery in progress")
		return false
	})
	return pending
}

// ReadyForWrite checks global admission and verifies a commit before host changes.
func (s *Store) ReadyForWrite() error {
	return s.db.Update(s.checkReady)
}

func (s *Store) checkReady(tx *bolt.Tx) error {
	if s.recovering.Load() || s.awaitingRuntime.Load() {
		return errors.New("prepared-claim recovery in progress")
	}
	if tx.Bucket([]byte(claimsBucket)) == nil {
		return errors.New("missing claims bucket")
	}
	return nil
}

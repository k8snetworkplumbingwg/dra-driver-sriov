package preparedstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	bolt "go.etcd.io/bbolt"
	resourceapi "k8s.io/api/resource/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

var (
	ErrClaimExists = errors.New("claim already has a preparation")
	ErrDeviceInUse = errors.New("VF is reserved by another claim")
)

// Reserve records the VFs requested by one claim. An existing preparation, including one
// being torn down, holds its VFs until its record is removed. The driver
// advertises exclusive VFs; ShareID is retained as allocation metadata.
func (s *Store) Reserve(identity ReservationIdentity, claim kubeletplugin.NamespacedObject, podUID k8stypes.UID, claimDevices types.PreparedDevices) error {
	requested, err := validateReservation(claim, podUID, claimDevices)
	if err != nil {
		return err
	}
	if identity.NodeName == "" || (identity.AttachmentOwner != OwnerNRI && identity.AttachmentOwner != OwnerMultus) || identity.Fingerprint == "" {
		return errors.New("reservation requires the node name, network owner and allocation fingerprint")
	}
	record := newPreparingRecord(claim, podUID, claimDevices)
	record.Identity = identity
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode reservation for claim %q: %w", claim.UID, err)
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		return reserveInTx(tx, record, requested, data)
	})
}

// validateReservation checks the identity and devices of one claim and returns
// its PCI addresses for the ownership check. Reserve and startup use the same rules.
func validateReservation(claim kubeletplugin.NamespacedObject, podUID k8stypes.UID, claimDevices types.PreparedDevices) (map[string]struct{}, error) {
	switch {
	case claim.UID == "":
		return nil, errors.New("reservation requires a claim UID")
	case claim.Namespace == "":
		return nil, errors.New("reservation requires a claim namespace")
	case claim.Name == "":
		return nil, errors.New("reservation requires a claim name")
	case podUID == "":
		return nil, errors.New("reservation requires a pod UID")
	}
	requested, err := deviceAddresses(claimDevices)
	if err != nil {
		return nil, err
	}
	// A VF may carry its own claim and pod identity. When populated, those
	// fields must agree with the reservation that contains it.
	for _, device := range claimDevices {
		if err := validateDeviceOwner(device, claim, podUID); err != nil {
			return nil, err
		}
	}
	return requested, nil
}

// validateDeviceOwner checks that each populated claim or pod identity field
// on the VF matches the reservation. Empty identity fields are allowed.
func validateDeviceOwner(device *types.PreparedDevice, claim kubeletplugin.NamespacedObject, podUID k8stypes.UID) error {
	owner := device.ClaimNamespacedName
	switch {
	case owner.UID != "" && owner.UID != claim.UID:
		return fmt.Errorf("VF %s has claim UID %q, expected %q", device.PciAddress, owner.UID, claim.UID)
	case owner.Name != "" && owner.Name != claim.Name:
		return fmt.Errorf("VF %s has claim name %q, expected %q", device.PciAddress, owner.Name, claim.Name)
	case owner.Namespace != "" && owner.Namespace != claim.Namespace:
		return fmt.Errorf("VF %s has claim namespace %q, expected %q", device.PciAddress, owner.Namespace, claim.Namespace)
	case device.PodUID != "" && device.PodUID != string(podUID):
		return fmt.Errorf("VF %s has pod UID %q, expected %q", device.PciAddress, device.PodUID, podUID)
	}
	return nil
}

// newPreparingRecord assigns each new reservation a fresh Incarnation UUID.
// Retries and restarts reuse the stored incarnation. If the same claim UID is
// prepared again after cleanup, Revision starts at 1 again. The new incarnation
// lets us reject stale updates from the previous reservation even when revisions match.
func newPreparingRecord(claim kubeletplugin.NamespacedObject, podUID k8stypes.UID, claimDevices types.PreparedDevices) ClaimRecord {
	return ClaimRecord{
		Version:        RecordVersion,
		ClaimUID:       claim.UID,
		ClaimNamespace: claim.Namespace,
		ClaimName:      claim.Name,
		PodUID:         podUID,
		Devices:        claimDevices,
		Incarnation:    string(uuid.NewUUID()),
		Revision:       1,
		Phase:          Preparing,
	}
}

// reserveInTx writes a new claim record after checking that the claim UID is
// unused and every requested VF is free. tx is the bbolt write transaction
// opened by DB.Update. Using it for both the checks and the write prevents
// another reservation from taking a VF between those steps.
func reserveInTx(tx *bolt.Tx, record ClaimRecord, requested map[string]struct{}, data []byte) error {
	bucket := tx.Bucket([]byte(claimsBucket))
	claimUID := record.ClaimUID
	key := []byte(claimUID)
	if bucket.Get(key) != nil {
		return fmt.Errorf("%w: %s", ErrClaimExists, claimUID)
	}
	// The claims bucket is keyed by claim UID. To look up ownership by PCI
	// address, scan each claim's VFs and stop at the first conflict or error.
	err := bucket.ForEach(func(key, value []byte) error {
		owner, err := decodeClaim(k8stypes.UID(key), value)
		if err != nil {
			return err
		}
		owned, err := deviceAddresses(owner.Devices)
		if err != nil {
			return fmt.Errorf("check devices for claim %q: %w", owner.ClaimUID, err)
		}
		for addr := range owned {
			if _, exists := requested[addr]; exists {
				return fmt.Errorf("%w: %s belongs to claim %q", ErrDeviceInUse, addr, owner.ClaimUID)
			}
		}
		if owner.Identity.NodeName != record.Identity.NodeName || (owner.PodUID == record.PodUID && owner.Identity.AttachmentOwner != record.Identity.AttachmentOwner) {
			return fmt.Errorf("claim %q conflicts with the node or network owner of existing claim %q", claimUID, owner.ClaimUID)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return bucket.Put(key, data)
}

// deviceAddresses returns the set of lowercase PCI addresses for one claim's
// VFs. It rejects an empty list, missing devices, malformed addresses and
// duplicates, including addresses that differ only in letter case.
func deviceAddresses(claimDevices types.PreparedDevices) (map[string]struct{}, error) {
	if len(claimDevices) == 0 {
		return nil, errors.New("reservation requires at least one VF")
	}
	addresses := make(map[string]struct{}, len(claimDevices))
	for _, device := range claimDevices {
		if device == nil || !types.IsPCIAddress(device.PciAddress) {
			return nil, errors.New("reservation requires a full PCI address for each VF")
		}
		addr := strings.ToLower(device.PciAddress)
		if _, exists := addresses[addr]; exists {
			return nil, fmt.Errorf("duplicate VF %s", addr)
		}
		addresses[addr] = struct{}{}
	}
	return addresses, nil
}

// ErrStalePreparation means the caller observed a different incarnation or revision.
var ErrStalePreparation = errors.New("stale preparation")

// MarkPrepared commits the host preparation. Multus still needs to validate
// and patch the Pod before the initial status can be published.
func (s *Store) MarkPrepared(snapshot ClaimSnapshot, devices types.PreparedDevices) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		return s.changePhaseInTx(tx, snapshot, Prepared, devices, false)
	})
}

// MarkAdopted imports a completed preparation. Multus already reconciled the
// Pod, while standalone adoption supplies status from the cached ADD result.
func (s *Store) MarkAdopted(record *ClaimRecord) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		return s.changePhaseInTx(tx, record.Snapshot(), Prepared, record.Devices, true)
	})
}

// FinishMultusPrepare queues initial status for the reconciled Pod in one
// transaction. Repeated prepares must not overwrite runtime network data.
func (s *Store) FinishMultusPrepare(snapshots []ClaimSnapshot) error {
	if len(snapshots) == 0 {
		return nil
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		for _, snapshot := range snapshots {
			record, err := getClaimForSnapshot(tx, snapshot)
			if err != nil {
				return err
			}
			if err := record.RequirePhase(Prepared); err != nil {
				return err
			}
			if !record.MultusPending {
				continue
			}
			if err := record.queuePreparedDeviceStatus(); err != nil {
				return err
			}
			record.MultusPending = false
			if err := saveUpdatedClaim(tx, record); err != nil {
				return err
			}
		}
		tx.OnCommit(s.wakeStatusPublisher)
		return nil
	})
}

// BeginUnprepare records cleanup intent before teardown starts. A preparing
// claim may need cleanup after partial setup. Its VFs remain reserved in
// Unpreparing, and a caller with a current snapshot can resume cleanup.
func (s *Store) BeginUnprepare(snapshot ClaimSnapshot) error {
	// Wait for any in-flight API write before superseding this queue.
	// Publishers release this lock before acquiring the pod lock to acknowledge.
	s.publicationLocks.LockKey(string(snapshot.uid))
	defer func() { _ = s.publicationLocks.UnlockKey(string(snapshot.uid)) }()
	return s.db.Update(func(tx *bolt.Tx) error {
		return s.changePhaseInTx(tx, snapshot, Unpreparing, nil, false)
	})
}

// changePhaseInTx checks the snapshot and the transition in the same
// bbolt write transaction that records the change.
func (s *Store) changePhaseInTx(tx *bolt.Tx, snapshot ClaimSnapshot, next Phase, devices types.PreparedDevices, adopted bool) error {
	uid := snapshot.uid
	record, err := getClaimForSnapshot(tx, snapshot)
	if err != nil {
		return fmt.Errorf("mark claim %q %s: %w", uid, next, err)
	}
	if !record.Phase.canTransitionTo(next) {
		return fmt.Errorf("claim %q cannot transition from %q to %q", uid, record.Phase, next)
	}
	if record.Phase == next && len(record.PendingPublications) == 0 {
		return nil
	}
	if next == Unpreparing {
		// Teardown removes device status, superseding prepare and ADD updates.
		record.MultusPending = false
		record.PendingPublications = nil
	}
	if next == Prepared {
		if err := record.savePreparedDevices(devices, s.bootID); err != nil {
			return err
		}
		switch {
		case record.Identity.AttachmentOwner == OwnerMultus && !adopted:
			record.MultusPending = true
		case record.Identity.AttachmentOwner == OwnerNRI && adopted:
			// RecoverAdd queues the full status during migration.
		default:
			if err := record.queuePreparedDeviceStatus(); err != nil {
				return err
			}
			tx.OnCommit(s.wakeStatusPublisher)
		}
	}
	record.Phase = next
	return saveUpdatedClaim(tx, record)
}

// RefreshPrepared commits boot-specific artifacts without replaying the initial
// status publication or changing the reservation, attachments or original drivers.
func (s *Store) RefreshPrepared(prepared *ClaimRecord) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		record, err := getClaimForSnapshot(tx, prepared.Snapshot())
		if err != nil {
			return err
		}
		if err := record.RequirePhase(Prepared); err != nil {
			return err
		}
		if err := record.savePreparedDevices(prepared.Devices, s.bootID); err != nil {
			return err
		}
		return saveUpdatedClaim(tx, record)
	})
}

func (r *ClaimRecord) savePreparedDevices(devices types.PreparedDevices, bootID string) error {
	if len(devices) != len(r.Devices) {
		return errors.New("device count changed during preparation")
	}
	for i, vf := range devices {
		saved := r.Devices[i]
		if vf == nil || saved == nil || saved.PciAddress != vf.PciAddress {
			return errors.New("VF identity changed during preparation")
		}
		saved.ContainerEdits = vf.ContainerEdits
		saved.PreparedDefaultDriver = vf.PreparedDefaultDriver
		saved.ReservedRDMADevice = vf.ReservedRDMADevice
	}
	r.PreparedBootID = bootID
	return nil
}

// queuePreparedDeviceStatus builds the initial ResourceClaim status from the
// reserved VFs. Subsequent CNI ADD results are queued after this generation.
func (r *ClaimRecord) queuePreparedDeviceStatus() error {
	statuses := make([]resourceapi.AllocatedDeviceStatus, 0, len(r.Devices))
	for _, vf := range r.Devices {
		if vf == nil {
			return fmt.Errorf("claim %q contains a missing VF", r.ClaimUID)
		}
		status, err := vf.AllocatedDeviceStatus()
		if err != nil {
			return err
		}
		statuses = append(statuses, status)
	}
	r.PendingPublications = append(r.PendingPublications, PendingPublication{
		Generation: r.Revision + 1, Kind: UpsertDeviceStatus, Devices: statuses,
	})
	return nil
}

// saveUpdatedClaim advances the revision in the transaction that saves the change.
func saveUpdatedClaim(tx *bolt.Tx, record *ClaimRecord) error {
	// Zero is invalid, and reusing a revision within this incarnation could
	// make an old caller's snapshot appear current.
	if record.Revision == math.MaxUint64 {
		return fmt.Errorf("claim %q revision exhausted", record.ClaimUID)
	}
	record.Revision++
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode claim %q in phase %q: %w", record.ClaimUID, record.Phase, err)
	}
	return tx.Bucket([]byte(claimsBucket)).Put([]byte(record.ClaimUID), data)
}

// FinishUnprepare releases the claim's VFs after the caller has detached them,
// restored their drivers and removed their artifacts. A missing claim returns
// ErrClaimNotFound. A failed commit is reported to the caller for retry.
func (s *Store) FinishUnprepare(snapshot ClaimSnapshot) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		tx.OnCommit(func() { s.claimRecovery.Delete(snapshot.incarnation) })
		return finishUnprepareInTx(tx, snapshot)
	})
}

// finishUnprepareInTx checks the caller's snapshot and outstanding work in
// the same write transaction that deletes the target claim's record.
func finishUnprepareInTx(tx *bolt.Tx, snapshot ClaimSnapshot) error {
	uid := snapshot.uid
	record, err := getClaimForSnapshot(tx, snapshot)
	if err != nil {
		return fmt.Errorf("finish cleanup for claim %q: %w", uid, err)
	}
	if err := record.RequirePhase(Unpreparing); err != nil {
		return fmt.Errorf("finish cleanup: %w", err)
	}
	if err := record.RequireNoAttachments(); err != nil {
		return err
	}
	if len(record.PendingPublications) > 0 {
		return fmt.Errorf("claim %q still has %d pending publications", uid, len(record.PendingPublications))
	}
	return tx.Bucket([]byte(claimsBucket)).Delete([]byte(uid))
}

// getClaimForSnapshot reads the stored claim in tx and checks that the caller
// observed this incarnation and revision before acting on the claim.
func getClaimForSnapshot(tx *bolt.Tx, snapshot ClaimSnapshot) (*ClaimRecord, error) {
	value, err := claimValue(tx, snapshot.uid)
	if err != nil {
		return nil, err
	}
	record, err := decodeClaim(snapshot.uid, value)
	if err != nil {
		return nil, err
	}
	if err := record.CheckSnapshot(snapshot); err != nil {
		return nil, err
	}
	return record, nil
}

// CompletePublication removes the oldest update after publication or confirmation
// that its Kubernetes target is gone. Concurrent appends advance the claim
// revision, so match the queued generation and preparation incarnation instead.
func (s *Store) CompletePublication(uid k8stypes.UID, incarnation string, generation uint64) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		return completePublicationInTx(tx, uid, incarnation, generation)
	})
}

func completePublicationInTx(tx *bolt.Tx, uid k8stypes.UID, incarnation string, generation uint64) error {
	value, err := claimValue(tx, uid)
	if err != nil {
		return err
	}
	record, err := decodeClaim(uid, value)
	if err != nil {
		return err
	}
	if incarnation == "" || record.Incarnation != incarnation || generation == 0 ||
		len(record.PendingPublications) == 0 || record.PendingPublications[0].Generation != generation {
		return fmt.Errorf("claim %q publication generation %d is no longer current: %w", uid, generation, ErrStalePreparation)
	}
	record.PendingPublications = record.PendingPublications[1:]
	return saveUpdatedClaim(tx, record)
}

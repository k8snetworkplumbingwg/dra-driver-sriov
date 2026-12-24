// Package preparedstate defines the driver's persistent per-claim state.
package preparedstate

import (
	"encoding/json"
	"errors"
	"fmt"

	resourceapi "k8s.io/api/resource/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// RecordVersion identifies the JSON format of a claim record.
const RecordVersion = 1

// ErrUnsupportedVersion means the stored record declares an unknown format.
var ErrUnsupportedVersion = errors.New("unsupported claim record version")

// Phase describes how far the driver has progressed with the claim's devices.
type Phase string

const (
	Preparing   Phase = "preparing"
	Prepared    Phase = "prepared"
	Unpreparing Phase = "unpreparing"
)

// canTransitionTo reports whether an existing claim may enter next.
// Cleanup can start after partial preparation and can resume once started.
func (current Phase) canTransitionTo(next Phase) bool {
	switch current {
	case Preparing:
		return next == Prepared || next == Unpreparing
	case Prepared, Unpreparing:
		return next == Unpreparing
	default:
		return false
	}
}

// ReservationIdentity pins the node, network owner and resolved allocation at prepare time.
type ReservationIdentity struct {
	NodeName        string `json:"nodeName"`
	AttachmentOwner string `json:"attachmentOwner"`
	Fingerprint     string `json:"fingerprint"`
}

const (
	OwnerNRI    = "nri"
	OwnerMultus = "multus"
)

// ClaimRecord holds one claim's devices. ClaimUID is also its storage key.
type ClaimRecord struct {
	Identity       ReservationIdentity `json:"identity"`
	Version        int                 `json:"version"`
	ClaimUID       k8stypes.UID        `json:"claimUID"`
	ClaimNamespace string              `json:"claimNamespace"`
	ClaimName      string              `json:"claimName"`
	PodUID         k8stypes.UID        `json:"podUID"`
	// Incarnation is fresh for each new preparation of this claim and stable across retries.
	Incarnation string `json:"incarnation"`
	// Revision advances with each committed change within an incarnation.
	Revision uint64                `json:"revision"`
	Phase    Phase                 `json:"phase"`
	Devices  types.PreparedDevices `json:"devices"`
	// PreparedBootID identifies the boot in which bindings and CDI edits were
	// last verified.
	PreparedBootID string `json:"preparedBootID,omitempty"`
	// Attachments tracks standalone CNI operations for this preparation.
	// A successful DEL removes the entry when its result is committed.
	Attachments []Attachment `json:"attachments,omitempty"`
	// MultusPending defers initial status until the Pod's network selections succeed.
	MultusPending bool `json:"multusPending,omitempty"`
	// PendingPublications holds status updates awaiting acknowledgement, oldest first.
	PendingPublications []PendingPublication `json:"pendingPublications,omitempty"`
}

// ClaimSnapshot identifies the claim, preparation and revision observed
// before host or CNI work. The store checks it again when committing the result.
type ClaimSnapshot struct {
	uid         k8stypes.UID
	incarnation string
	revision    uint64
}

// Snapshot captures the current identity without retaining mutable claim data.
func (r *ClaimRecord) Snapshot() ClaimSnapshot {
	return ClaimSnapshot{uid: r.ClaimUID, incarnation: r.Incarnation, revision: r.Revision}
}

// UID identifies the claim to load for this snapshot.
func (s ClaimSnapshot) UID() k8stypes.UID { return s.uid }

// CheckSnapshot verifies that the caller observed this claim, incarnation and revision.
// A mismatch returns an error wrapping ErrStalePreparation.
func (r *ClaimRecord) CheckSnapshot(snapshot ClaimSnapshot) error {
	if snapshot.uid != r.ClaimUID {
		return fmt.Errorf("%w: claim %q does not match snapshot for %q", ErrStalePreparation, r.ClaimUID, snapshot.uid)
	}
	if snapshot.incarnation == "" || snapshot.incarnation != r.Incarnation {
		return fmt.Errorf("%w: claim %q incarnation mismatch", ErrStalePreparation, r.ClaimUID)
	}
	if snapshot.revision == 0 || snapshot.revision != r.Revision {
		return fmt.Errorf("%w: claim %q has revision %d, caller observed %d", ErrStalePreparation, r.ClaimUID, r.Revision, snapshot.revision)
	}
	return nil
}

// RequireNoAttachments checks that all network attachments have been removed.
func (r *ClaimRecord) RequireNoAttachments() error {
	if n := len(r.Attachments); n > 0 {
		return fmt.Errorf("claim %q still has %d attachments", r.ClaimUID, n)
	}
	return nil
}

// RequirePhase verifies the claim is in the phase needed for an operation.
func (r *ClaimRecord) RequirePhase(expected Phase) error {
	if r.Phase != expected {
		return fmt.Errorf("claim %q: expected phase %q, found %q", r.ClaimUID, expected, r.Phase)
	}
	return nil
}

// AttachmentPhase is recorded on either side of an external CNI call.
type AttachmentPhase string

const (
	AddPending    AttachmentPhase = "add-pending"
	Attached      AttachmentPhase = "attached"
	DeletePending AttachmentPhase = "delete-pending"
	DeleteFailed  AttachmentPhase = "delete-failed" // DEL returned an error, so no call is in flight.
)

// Attachment describes one VF's CNI operation in one pod sandbox.
// Claim and preparation identity come from the enclosing ClaimRecord.
type Attachment struct {
	PCIAddress string          `json:"pciAddress"`
	BootID     string          `json:"bootID"`
	SandboxID  string          `json:"sandboxID"` // CNI container ID
	Phase      AttachmentPhase `json:"phase"`
	NetNS      string          `json:"netNS"`
	IfName     string          `json:"ifName"`
	Args       [][2]string     `json:"args"`
	// Config is the exact plugin configuration supplied to libcni.
	Config string `json:"config"`
	// DeleteLockBootID identifies the boot on which DEL took the VF lock.
	// BootID identifies the original sandbox, which may be from an earlier boot.
	DeleteLockBootID string `json:"deleteLockBootID,omitempty"`
	// Result holds the successful ADD result once recorded.
	Result json.RawMessage `json:"result,omitempty"`
}

// PublicationKind identifies the merge to apply to ResourceClaim.status.devices.
type PublicationKind string

const (
	// UpsertDeviceStatus publishes the full device status produced by prepare.
	UpsertDeviceStatus PublicationKind = "upsert-device-status"
	// PatchNetworkStatus updates network fields on devices for the reserved pod.
	PatchNetworkStatus PublicationKind = "patch-network-status"
)

// PendingPublication describes one claim status update. The enclosing record
// identifies the claim, pod and preparation to which the update belongs.
type PendingPublication struct {
	// Generation is the claim record revision that queued this update.
	// A publisher uses it to acknowledge the specific update it applied.
	Generation uint64                              `json:"generation"`
	Kind       PublicationKind                     `json:"kind"`
	Devices    []resourceapi.AllocatedDeviceStatus `json:"devices"`
}

// UnmarshalJSON checks the format before interpreting version-specific fields.
// A failed read leaves the receiver intact.
func (r *ClaimRecord) UnmarshalJSON(data []byte) error {
	var header struct {
		Version *int `json:"version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return fmt.Errorf("decode claim record version: %w", err)
	}
	if header.Version == nil {
		return errors.New("claim record requires a version")
	}
	if *header.Version != RecordVersion {
		return fmt.Errorf("%w: %d", ErrUnsupportedVersion, *header.Version)
	}

	// A distinct type uses the default JSON decoder for the current fields.
	type currentRecord ClaimRecord
	var decoded currentRecord
	if err := json.Unmarshal(data, &decoded); err != nil {
		return fmt.Errorf("decode claim record: %w", err)
	}
	*r = ClaimRecord(decoded)
	return nil
}

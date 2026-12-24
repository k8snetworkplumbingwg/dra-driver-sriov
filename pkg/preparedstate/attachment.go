package preparedstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"

	bolt "go.etcd.io/bbolt"
	resourceapi "k8s.io/api/resource/v1"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// LockCNI takes a nonblocking flock shared with ADD and DEL subprocesses via
// ExtraFiles. Close the descriptor without LOCK_UN so an inherited copy
// continues to hold the lock after a driver crash. Keep one stable inode per
// VF beside the database. Recovery must never create a missing lock file.
func (s *Store) LockCNI(address string, create bool) (*os.File, error) {
	if !types.IsPCIAddress(address) {
		return nil, fmt.Errorf("invalid VF address %q", address)
	}
	flags := os.O_RDONLY | syscall.O_NOFOLLOW
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(s.db.Path()+".add-"+strings.ToLower(address)+".lock", flags, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("lock CNI operation for VF %s: %w", address, err), f.Close())
	}
	return f, nil
}

// BeginAdd saves the exact inputs for one standalone CNI ADD before the caller
// invokes the plugin. An existing entry requires reconciliation because ADD may
// already have run, even if its result was never recorded. Use the committed
// snapshot for either FinishAdd or cleanup of a failed ADD.
func (s *Store) BeginAdd(snapshot ClaimSnapshot, input Attachment) (ClaimSnapshot, error) {
	var committed ClaimSnapshot
	err := s.db.Update(func(tx *bolt.Tx) error {
		record, err := getClaimForSnapshot(tx, snapshot)
		if err != nil {
			return err
		}
		if err := record.RequirePhase(Prepared); err != nil {
			return err
		}
		if err := record.validateAdd(input); err != nil {
			return err
		}
		input.Phase = AddPending
		record.Attachments = append(record.Attachments, input)
		if err := saveUpdatedClaim(tx, record); err != nil {
			return err
		}
		committed = record.Snapshot()
		return nil
	})
	if err != nil {
		return ClaimSnapshot{}, err
	}
	return committed, nil
}

// validateAdd checks the runtime inputs against the prepared claim and any
// attachments that still occupy its VFs or belong to an earlier sandbox.
func (r *ClaimRecord) validateAdd(input Attachment) error {
	switch {
	case input.BootID == "":
		return errors.New("CNI ADD requires a boot ID")
	case input.SandboxID == "":
		return errors.New("CNI ADD requires a sandbox ID")
	case input.NetNS == "":
		return errors.New("CNI ADD requires a network namespace")
	case input.IfName == "":
		return errors.New("CNI ADD requires an interface name")
	case input.Phase != "" || input.Result != nil:
		return errors.New("new CNI ADD inputs must have no phase or result")
	}
	var config struct {
		DeviceID string `json:"deviceID"`
	}
	if err := json.Unmarshal([]byte(input.Config), &config); err != nil {
		return fmt.Errorf("decode CNI ADD config: %w", err)
	}
	if !types.IsPCIAddress(input.PCIAddress) || !strings.EqualFold(config.DeviceID, input.PCIAddress) {
		return fmt.Errorf("CNI deviceID %q does not identify VF %q", config.DeviceID, input.PCIAddress)
	}
	podIdentified := false
	for _, arg := range input.Args {
		switch arg[0] {
		case "K8S_POD_UID":
			if arg[1] != string(r.PodUID) || arg[1] == "" {
				return fmt.Errorf("CNI pod UID %q differs from reservation %q", arg[1], r.PodUID)
			}
			podIdentified = true
		case "K8S_POD_INFRA_CONTAINER_ID":
			if arg[1] != input.SandboxID {
				return fmt.Errorf("CNI infra container ID %q differs from sandbox %q", arg[1], input.SandboxID)
			}
		}
	}
	if !podIdentified {
		return errors.New("CNI ADD requires the reserved pod UID in its arguments")
	}
	for _, existing := range r.Attachments {
		if existing.BootID != input.BootID || existing.SandboxID != input.SandboxID {
			return fmt.Errorf("claim %q still has an attachment for another sandbox or boot", r.ClaimUID)
		}
		if strings.EqualFold(existing.PCIAddress, input.PCIAddress) {
			return fmt.Errorf("VF %s already has an attachment in phase %q", input.PCIAddress, existing.Phase)
		}
	}
	device, err := r.GetReservedClaimDevice(input.PCIAddress)
	if err != nil {
		return err
	}
	if device.IfName != input.IfName || device.NetAttachDefConfig == "" {
		return fmt.Errorf("VF %s has no standalone reservation for interface %q", input.PCIAddress, input.IfName)
	}
	return nil
}

// GetReservedClaimDevice finds the VF with the given PCI address among this claim's reserved devices.
func (r *ClaimRecord) GetReservedClaimDevice(address string) (*types.PreparedDevice, error) {
	for _, device := range r.Devices {
		if device != nil && strings.EqualFold(device.PciAddress, address) {
			return device, nil
		}
	}
	return nil, fmt.Errorf("claim %q does not own VF %s", r.ClaimUID, address)
}

// FinishAdd records a successful CNI ADD and queues its Kubernetes status patch
// in one commit. The caller supplies the pending snapshot used for that ADD.
func (s *Store) FinishAdd(snapshot ClaimSnapshot, pending Attachment, network *resourceapi.NetworkDeviceData, result map[string]any) error {
	if network == nil || result == nil {
		return errors.New("CNI ADD completion requires network data and a result")
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		tx.OnCommit(s.wakeStatusPublisher)
		return finishAddInTx(tx, snapshot, pending, network, result)
	})
}

// finishAddInTx checks the pending attachment and saves its result and status
// update together in the bbolt write transaction opened by FinishAdd.
func finishAddInTx(tx *bolt.Tx, snapshot ClaimSnapshot, pending Attachment, network *resourceapi.NetworkDeviceData, result map[string]any) error {
	record, err := getClaimForSnapshot(tx, snapshot)
	if err != nil {
		return err
	}
	if err := record.RequirePhase(Prepared); err != nil {
		return err
	}
	index, err := record.attachmentIndex(pending)
	if err != nil {
		return err
	}
	attachment := &record.Attachments[index]
	if attachment.Phase != AddPending {
		return fmt.Errorf("VF %s attachment is %q, expected %q", pending.PCIAddress, attachment.Phase, AddPending)
	}
	device, err := record.GetReservedClaimDevice(attachment.PCIAddress)
	if err != nil {
		return err
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(device.NetAttachDefConfig), &config); err != nil {
		return fmt.Errorf("decode saved CNI configuration for VF %s: %w", device.PciAddress, err)
	}
	status, err := device.NetworkStatus(network, config, result)
	if err != nil {
		return fmt.Errorf("encode network status for VF %s: %w", device.PciAddress, err)
	}
	attachment.Result, err = json.Marshal(result)
	if err != nil {
		return fmt.Errorf("encode CNI ADD result: %w", err)
	}
	attachment.Phase = Attached
	device.SetNetworkDeviceData(network)
	record.PendingPublications = append(record.PendingPublications, PendingPublication{
		Generation: record.Revision + 1,
		Kind:       PatchNetworkStatus,
		Devices:    []resourceapi.AllocatedDeviceStatus{status},
	})
	return saveUpdatedClaim(tx, record)
}

// attachmentIndex locates a VF in the stored claim and verifies the sandbox
// and boot before an ADD or DEL callback can change its attachment.
func (r *ClaimRecord) attachmentIndex(observed Attachment) (int, error) {
	for i, attachment := range r.Attachments {
		if !strings.EqualFold(attachment.PCIAddress, observed.PCIAddress) {
			continue
		}
		if attachment.BootID != observed.BootID || attachment.SandboxID != observed.SandboxID {
			return -1, fmt.Errorf("VF %s attachment belongs to another sandbox or boot", observed.PCIAddress)
		}
		return i, nil
	}
	return -1, fmt.Errorf("claim %q has no attachment for VF %s", r.ClaimUID, observed.PCIAddress)
}

// BeginDelete commits detach intent and returns the saved CNI inputs and snapshot
// to use for DEL and FinishDelete. A retry of delete-pending returns the same
// inputs. The caller serializes external CNI operations for this VF.
func (s *Store) BeginDelete(snapshot ClaimSnapshot, observed Attachment) (*Attachment, ClaimSnapshot, error) {
	var pending *Attachment
	var committed ClaimSnapshot
	err := s.db.Update(func(tx *bolt.Tx) error {
		var err error
		pending, committed, err = beginDeleteInTx(tx, snapshot, observed)
		return err
	})
	if err != nil {
		return nil, ClaimSnapshot{}, err
	}
	return pending, committed, nil
}

// beginDeleteInTx validates the attachment and records detach intent. A retry
// reads the existing intent and returns its inputs at the current claim revision.
func beginDeleteInTx(tx *bolt.Tx, snapshot ClaimSnapshot, observed Attachment) (*Attachment, ClaimSnapshot, error) {
	record, index, err := getClaimForDetach(tx, snapshot, observed)
	if err != nil {
		return nil, ClaimSnapshot{}, err
	}
	pending := &record.Attachments[index]
	switch pending.Phase {
	case DeletePending:
		if pending.DeleteLockBootID == observed.DeleteLockBootID {
			return pending, record.Snapshot(), nil
		}
		// A retry after reboot must record the new attempt before starting DEL.
		fallthrough
	case Attached, AddPending, DeleteFailed:
		// An interrupted ADD may already have attached the VF. DEL can
		// clean it up using the same saved inputs once ADD is quiescent.
		pending.Phase = DeletePending
		pending.DeleteLockBootID = observed.DeleteLockBootID
		if err := saveUpdatedClaim(tx, record); err != nil {
			return nil, ClaimSnapshot{}, err
		}
		return pending, record.Snapshot(), nil
	default:
		return nil, ClaimSnapshot{}, fmt.Errorf("cannot detach VF %s in attachment phase %q", pending.PCIAddress, pending.Phase)
	}
}

// FailDelete records a returned error separately from a crash during DEL.
// BeginDelete restores DeletePending before each retry.
func (s *Store) FailDelete(snapshot ClaimSnapshot, observed Attachment) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		record, index, err := getClaimForDetach(tx, snapshot, observed)
		if err != nil {
			return err
		}
		a := &record.Attachments[index]
		if a.Phase != DeletePending {
			return fmt.Errorf("VF %s attachment is %q, expected %q", a.PCIAddress, a.Phase, DeletePending)
		}
		a.Phase = DeleteFailed
		return saveUpdatedClaim(tx, record)
	})
}

// FinishDelete removes one attachment after CNI DEL succeeds. The claim keeps
// its VF reservation until driver restoration and artifact cleanup finish.
func (s *Store) FinishDelete(snapshot ClaimSnapshot, observed Attachment) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		return finishDeleteInTx(tx, snapshot, observed)
	})
}

// finishDeleteInTx removes the pending attachment. Like the NRI stop hook,
// detach preserves the VF's last reported network data and pending publications.
func finishDeleteInTx(tx *bolt.Tx, snapshot ClaimSnapshot, observed Attachment) error {
	record, index, err := getClaimForDetach(tx, snapshot, observed)
	if err != nil {
		return err
	}
	attachment := record.Attachments[index]
	if attachment.Phase != DeletePending {
		return fmt.Errorf("VF %s attachment is %q, expected %q", attachment.PCIAddress, attachment.Phase, DeletePending)
	}
	record.Attachments = slices.Delete(record.Attachments, index, index+1)
	return saveUpdatedClaim(tx, record)
}

// getClaimForDetach checks the claim snapshot and the attachment identity.
// Sandbox stop can run before or during kubelet's claim teardown.
func getClaimForDetach(tx *bolt.Tx, snapshot ClaimSnapshot, observed Attachment) (*ClaimRecord, int, error) {
	record, err := getClaimForSnapshot(tx, snapshot)
	if err != nil {
		return nil, -1, err
	}
	if record.Phase != Prepared && record.Phase != Unpreparing {
		return nil, -1, fmt.Errorf("cannot detach VF %s while claim %q is %q", observed.PCIAddress, snapshot.uid, record.Phase)
	}
	index, err := record.attachmentIndex(observed)
	return record, index, err
}

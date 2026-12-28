package podmanager

import (
	"fmt"
	"maps"
	"sync"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	drasriovtypes "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// PodManager provides a thread-safe, centralized store for all prepared network devices
// across multiple Pods. It is indexed by the Pod's UID, and for each Pod, it maps
// claim IDs to their specific PreparedDevices.
type PodManager struct {
	mu                      sync.RWMutex
	preparedClaimsByPodUID  drasriovtypes.PreparedClaimsByPodUID
	claimsPendingCleanup    map[types.UID]bool
	preparedClaimProvenance drasriovtypes.PreparedClaimProvenanceByPodUID
	checkpointManager       checkpointmanager.CheckpointManager
}

func NewPodManager(config *drasriovtypes.Config) (*PodManager, error) {
	checkpointManager, err := checkpointmanager.NewCheckpointManager(config.DriverPluginPath())
	if err != nil {
		return nil, fmt.Errorf("unable to create checkpoint manager: %v", err)
	}
	return newPodManager(checkpointManager)
}

// NewPodManagerWithCheckpointManager constructs a PodManager using the given checkpoint
// manager. It is intended for tests that need to simulate checkpoint persistence failures.
func NewPodManagerWithCheckpointManager(checkpointManager checkpointmanager.CheckpointManager) (*PodManager, error) {
	return newPodManager(checkpointManager)
}

func newPodManager(checkpointManager checkpointmanager.CheckpointManager) (*PodManager, error) {
	checkpoints, err := checkpointManager.ListCheckpoints()
	if err != nil {
		return nil, fmt.Errorf("unable to list checkpoints: %v", err)
	}

	podmManager := &PodManager{
		mu:                      sync.RWMutex{},
		checkpointManager:       checkpointManager,
		preparedClaimsByPodUID:  make(drasriovtypes.PreparedClaimsByPodUID),
		preparedClaimProvenance: make(drasriovtypes.PreparedClaimProvenanceByPodUID),
	}

	for _, c := range checkpoints {
		if c == consts.DriverPluginCheckpointFile {
			klog.Infof("Found checkpoint: %s", c)
			checkpoint := drasriovtypes.NewCheckpoint()
			if err := checkpointManager.GetCheckpoint(consts.DriverPluginCheckpointFile, checkpoint); err != nil {
				return nil, fmt.Errorf("unable to load checkpoint: %v", err)
			}
			podmManager.preparedClaimsByPodUID = checkpoint.V1.PreparedClaimsByPodUID
			podmManager.claimsPendingCleanup = checkpoint.V1.ClaimsPendingCleanup
			if checkpoint.V1.PreparedClaimProvenance != nil {
				podmManager.preparedClaimProvenance = checkpoint.V1.PreparedClaimProvenance
			}
			klog.Infof("Loaded checkpoint with %d pods", len(podmManager.preparedClaimsByPodUID))
			return podmManager, nil
		}
	}

	checkpoint := drasriovtypes.NewCheckpoint()
	if err := checkpointManager.CreateCheckpoint(consts.DriverPluginCheckpointFile, checkpoint); err != nil {
		return nil, fmt.Errorf("unable to sync to checkpoint: %v", err)
	}
	klog.Infof("Created checkpoint: %v", *checkpoint)

	return podmManager, nil
}

// Set stores the configuration for all prepared devices under a given Pod UID.
// If a configuration for the Pod UID or claim ID already exists, it will be overwritten.
// When the checkpoint cannot be written the store is left as it was, so a
// claim whose devices the caller then unprepares is not reported as prepared.
func (s *PodManager) Set(podUID types.UID, claimID types.UID, preparedDevices drasriovtypes.PreparedDevices, meta *drasriovtypes.PreparedClaimMeta) error {
	return s.setClaim(podUID, claimID, preparedDevices, false, false, meta)
}

// CheckpointPreparation saves the devices that must be cleaned up if preparation is interrupted.
func (s *PodManager) CheckpointPreparation(podUID, claimID types.UID, devices drasriovtypes.PreparedDevices) error {
	return s.setClaim(podUID, claimID, devices, true, true, nil)
}

// CompletePreparation replaces the cleanup record with a prepared claim in one write.
func (s *PodManager) CompletePreparation(podUID, claimID types.UID, devices drasriovtypes.PreparedDevices, meta *drasriovtypes.PreparedClaimMeta) error {
	return s.setClaim(podUID, claimID, devices, true, false, meta)
}

// setClaim updates the device record and its cleanup flag in a single checkpoint.
// Only the active prepare path may replace a record that is pending cleanup.
func (s *PodManager) setClaim(podUID, claimID types.UID, devices drasriovtypes.PreparedDevices, preparing, pending bool, meta *drasriovtypes.PreparedClaimMeta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	wasPending := s.claimsPendingCleanup[claimID]
	if wasPending && !preparing {
		return fmt.Errorf("claim %s is pending cleanup", claimID)
	}
	claims, hadPod := s.preparedClaimsByPodUID[podUID]
	if !hadPod {
		claims = make(drasriovtypes.PreparedDevicesByClaimID)
		s.preparedClaimsByPodUID[podUID] = claims
	}
	previous, hadClaim := claims[claimID]
	claims[claimID] = devices
	s.setCleanupPending(claimID, pending)

	// Copy the claim metadata map so persistence failure can restore it intact.
	previousProvenance := s.preparedClaimProvenance[podUID]
	provenance := maps.Clone(previousProvenance)
	if meta == nil {
		delete(provenance, claimID)
	} else {
		if provenance == nil {
			provenance = make(drasriovtypes.PreparedClaimProvenanceByClaim)
		}
		provenance[claimID] = *meta
	}
	if len(provenance) == 0 {
		delete(s.preparedClaimProvenance, podUID)
	} else {
		if s.preparedClaimProvenance == nil {
			s.preparedClaimProvenance = make(drasriovtypes.PreparedClaimProvenanceByPodUID)
		}
		s.preparedClaimProvenance[podUID] = provenance
	}

	if err := s.syncToCheckpoint(); err != nil {
		if previousProvenance == nil {
			delete(s.preparedClaimProvenance, podUID)
		} else {
			s.preparedClaimProvenance[podUID] = previousProvenance
		}
		s.setCleanupPending(claimID, wasPending)
		switch {
		case hadClaim:
			claims[claimID] = previous
		case hadPod:
			delete(claims, claimID)
		default:
			delete(s.preparedClaimsByPodUID, podUID)
		}
		return err
	}
	return nil
}

// setCleanupPending requires the caller to hold mu.
func (s *PodManager) setCleanupPending(claimID types.UID, pending bool) {
	if !pending {
		delete(s.claimsPendingCleanup, claimID)
		return
	}
	if s.claimsPendingCleanup == nil {
		s.claimsPendingCleanup = make(map[types.UID]bool)
	}
	s.claimsPendingCleanup[claimID] = true
}

// Get retrieves the configuration for a specific claim under a given Pod UID.
// It returns the Config and true if found, otherwise an empty Config and false.
func (s *PodManager) Get(podUID types.UID, claimID types.UID) (drasriovtypes.PreparedDevices, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.claimsPendingCleanup[claimID] {
		return nil, false
	}
	if podConfigs, ok := s.preparedClaimsByPodUID[podUID]; ok {
		configs, found := podConfigs[claimID]
		return configs, found
	}
	return drasriovtypes.PreparedDevices{}, false
}

// GetDevicesByPodUID retrieves the configuration for all claims under a given Pod UID.
// It returns the Config and true if found, otherwise an empty Config and false.
func (s *PodManager) GetDevicesByPodUID(podUID types.UID) (drasriovtypes.PreparedDevices, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	claims, exists := s.preparedClaimsByPodUID[podUID]
	if !exists {
		return drasriovtypes.PreparedDevices{}, false
	}
	preparedDevices := drasriovtypes.PreparedDevices{}
	for claimID, devices := range claims {
		if s.claimsPendingCleanup[claimID] {
			return nil, false
		}
		preparedDevices = append(preparedDevices, devices...)
	}
	return preparedDevices, true
}

// DeletePod removes all configurations associated with a given Pod UID.
func (s *PodManager) DeletePod(podUID types.UID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	claims, found := s.preparedClaimsByPodUID[podUID]
	provenance := s.preparedClaimProvenance[podUID]
	delete(s.preparedClaimProvenance, podUID)
	previousPending := maps.Clone(s.claimsPendingCleanup)
	for claimID := range claims {
		delete(s.claimsPendingCleanup, claimID)
	}
	delete(s.preparedClaimsByPodUID, podUID)
	if err := s.syncToCheckpoint(); err != nil {
		if provenance != nil {
			s.preparedClaimProvenance[podUID] = provenance
		}
		s.claimsPendingCleanup = previousPending
		if found {
			s.preparedClaimsByPodUID[podUID] = claims
		}
		return err
	}
	return nil
}

// CheckVFAvailability checks prepared claims and claims whose cleanup can still touch the VF.
func (s *PodManager) CheckVFAvailability(claimID types.UID, requestedPCI sets.Set[string]) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for podUID, claims := range s.preparedClaimsByPodUID {
		for owner, devices := range claims {
			if owner == claimID {
				continue
			}

			for _, device := range devices {
				if device != nil && requestedPCI.Has(device.PciAddress) {
					return fmt.Errorf("cannot prepare claim %s: VF %s is still held by claim UID %s for Pod UID %s in the driver checkpoint. "+
						"Check kubelet unprepare for the owning claim. If kubelet lost its DRA checkpoint, cordon and drain the node before restoring a matching kubelet DRA checkpoint or reprovisioning the node",
						claimID, device.PciAddress, owner, podUID)
				}
			}
		}
	}
	return nil
}

// ClaimCleanupPending reports whether cleanup has started and must be retried.
func (s *PodManager) ClaimCleanupPending(claimID types.UID) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.claimsPendingCleanup[claimID]
}

// BeginClaimCleanup checkpoints the intent before teardown touches the VF or its artifacts.
func (s *PodManager) BeginClaimCleanup(claimID types.UID) (drasriovtypes.PreparedDevices, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, claims := range s.preparedClaimsByPodUID {
		devices, found := claims[claimID]
		if !found {
			continue
		}
		if !s.claimsPendingCleanup[claimID] {
			s.setCleanupPending(claimID, true)
			if err := s.syncToCheckpoint(); err != nil {
				delete(s.claimsPendingCleanup, claimID)
				return nil, false, err
			}
		}
		return devices, true, nil
	}
	return nil, false, nil
}

// GetByClaim retrieves the configuration for a specific claim.
func (s *PodManager) GetByClaim(claim kubeletplugin.NamespacedObject) (drasriovtypes.PreparedDevices, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	preparedDevices := drasriovtypes.PreparedDevices{}
	for _, preparedDevicesByClaimID := range s.preparedClaimsByPodUID {
		devices, found := preparedDevicesByClaimID[claim.UID]
		if found {
			preparedDevices = append(preparedDevices, devices...)
			return preparedDevices, true
		}
	}
	return preparedDevices, false
}

// UpdatePreparedDeviceNetworkData persists runtime network data on an already
// tracked prepared device and syncs the checkpoint. When the checkpoint cannot
// be written the device keeps its previous network data and sequence.
func (s *PodManager) UpdatePreparedDeviceNetworkData(preparedDevice *drasriovtypes.PreparedDevice, networkData *resourceapi.NetworkDeviceData, seq uint64) error {
	if preparedDevice == nil {
		return fmt.Errorf("prepared device is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	previous, previousSeq := preparedDevice.NetworkDeviceData, preparedDevice.NetworkDataSeq
	preparedDevice.SetNetworkDeviceData(networkData)
	preparedDevice.NetworkDataSeq = seq
	if err := s.syncToCheckpoint(); err != nil {
		preparedDevice.NetworkDeviceData, preparedDevice.NetworkDataSeq = previous, previousSeq
		return err
	}
	return nil
}

// DeleteClaim removes the prepared devices of a claim. The pod's other claims
// are kept, and the pod itself is removed once it has no claim left.
// NOTE: for now we only support one pod per claim as VFs are not shared between pods
func (s *PodManager) DeleteClaim(claim kubeletplugin.NamespacedObject) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for podUID, claims := range s.preparedClaimsByPodUID {
		devices, found := claims[claim.UID]
		if !found {
			continue
		}
		provenance := maps.Clone(s.preparedClaimProvenance[podUID])
		delete(s.preparedClaimProvenance[podUID], claim.UID)
		if len(s.preparedClaimProvenance[podUID]) == 0 {
			delete(s.preparedClaimProvenance, podUID)
		}
		delete(claims, claim.UID)
		pending := s.claimsPendingCleanup[claim.UID]
		delete(s.claimsPendingCleanup, claim.UID)
		if len(claims) == 0 {
			delete(s.preparedClaimsByPodUID, podUID)
		}
		if err := s.syncToCheckpoint(); err != nil {
			if provenance != nil {
				s.preparedClaimProvenance[podUID] = provenance
			}
			if pending {
				s.claimsPendingCleanup[claim.UID] = true
			}
			claims[claim.UID] = devices
			s.preparedClaimsByPodUID[podUID] = claims
			return err
		}
		return nil
	}
	return nil
}

func (s *PodManager) syncToCheckpoint() error {
	checkpoint := drasriovtypes.NewCheckpoint()
	checkpoint.V1.PreparedClaimsByPodUID = s.preparedClaimsByPodUID
	checkpoint.V1.ClaimsPendingCleanup = s.claimsPendingCleanup
	checkpoint.V1.PreparedClaimProvenance = s.preparedClaimProvenance
	if err := s.checkpointManager.CreateCheckpoint(consts.DriverPluginCheckpointFile, checkpoint); err != nil {
		return fmt.Errorf("unable to sync to checkpoint: %v", err)
	}
	return nil
}

func (s *PodManager) GetClaimsByPodUID(podUID types.UID) drasriovtypes.PreparedDevicesByClaimID {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return maps.Clone(s.preparedClaimsByPodUID[podUID])
}

func (s *PodManager) ClaimProvenance(podUID, claimID types.UID) (drasriovtypes.PreparedClaimMeta, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.claimsPendingCleanup[claimID] {
		return drasriovtypes.PreparedClaimMeta{LegacyCleanupOnly: true}, true
	}
	podProv, ok := s.preparedClaimProvenance[podUID]
	if !ok {
		if _, prepared := s.preparedClaimsByPodUID[podUID][claimID]; prepared {
			return drasriovtypes.PreparedClaimMeta{LegacyCleanupOnly: true}, true
		}
		return drasriovtypes.PreparedClaimMeta{}, false
	}
	meta, ok := podProv[claimID]
	if !ok {
		if _, prepared := s.preparedClaimsByPodUID[podUID][claimID]; prepared {
			return drasriovtypes.PreparedClaimMeta{LegacyCleanupOnly: true}, true
		}
		return drasriovtypes.PreparedClaimMeta{}, false
	}
	return meta, true
}

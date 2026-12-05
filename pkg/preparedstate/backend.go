package preparedstate

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	bolt "go.etcd.io/bbolt"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	strictjson "sigs.k8s.io/json"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

const databaseFile = "prepared-state.db"

// NodeState holds the state directory lock until shutdown.
type NodeState struct {
	directory *os.File
	Store     *Store
}

func (n *NodeState) Close() error {
	var err error
	if n.Store != nil {
		err = n.Store.Close()
	}
	return errors.Join(err, n.directory.Close())
}

// Migration inspects node state before initializing the authoritative database.
// Adopt may write to the private staging store and must leave host state untouched.
type Migration struct {
	CheckFresh func() error
	Adopt      func(*Store, kubeletplugin.NamespacedObject, k8stypes.UID, types.PreparedDevices) error
}

// OpenNodeState imports a legacy checkpoint before admitting callbacks.
// The old driver must have stopped before the first upgrade to this binary.
func OpenNodeState(dir string, migration Migration) (*NodeState, error) {
	d, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("lock driver state directory: %w", err), d.Close())
	}
	n := &NodeState{directory: d}
	if err := n.openDatabase(migration); err != nil {
		return nil, errors.Join(err, n.Close())
	}
	return n, nil
}

const migrationBucket = "migration"
const sourceKey = "checkpoint-sha256"

// openDatabase opens and validates the node database. If the database is
// missing, it creates one and imports any legacy checkpoint.
// If both files exist, it removes the checkpoint only if its SHA-256 digest
// matches the recorded migration source.
func (n *NodeState) openDatabase(m Migration) error {
	dir := n.directory.Name()
	path := filepath.Join(dir, databaseFile)
	checkpoint := filepath.Join(dir, consts.DriverPluginCheckpointFile)
	exists, err := regularFileExists(path)
	if err != nil {
		return err
	}
	source, err := regularFileExists(checkpoint)
	if err != nil {
		return err
	}
	var data []byte
	var claims types.PreparedClaimsByPodUID
	if source {
		data, err = os.ReadFile(checkpoint)
		if err != nil {
			return err
		}
		claims, err = decodeCheckpoint(data)
		if err != nil {
			return fmt.Errorf("read checkpoint %q: %w", checkpoint, err)
		}
	}
	digest := sha256.Sum256(data)
	if !exists {
		if !source && m.CheckFresh != nil {
			if err := m.CheckFresh(); err != nil {
				return err
			}
		}
		if err := createDatabase(path, func(store *Store) error {
			if err := m.importClaims(store, claims); err != nil {
				return err
			}
			if !source {
				return nil
			}
			return store.db.Update(func(tx *bolt.Tx) error {
				b, err := tx.CreateBucket([]byte(migrationBucket))
				if err != nil {
					return err
				}
				return b.Put([]byte(sourceKey), digest[:])
			})
		}); err != nil {
			return err
		}
	}
	// Make installation durable even when recovering from a crash after rename.
	if err := n.directory.Sync(); err != nil {
		return err
	}
	n.Store, err = Open(path)
	if err != nil {
		return err
	}
	if err := n.Store.validateDatabase(); err != nil {
		return err
	}
	if !source {
		return nil
	}
	err = n.Store.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(migrationBucket))
		if b == nil || !bytes.Equal(b.Get([]byte(sourceKey)), digest[:]) {
			return errors.New("checkpoint has no matching migration record in the existing database; preserve both files and verify their origin")
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := os.Remove(checkpoint); err != nil {
		return err
	}
	return n.directory.Sync()
}

func (m Migration) importClaims(store *Store, claims types.PreparedClaimsByPodUID) error {
	for pod, byClaim := range claims {
		for uid, devices := range byClaim {
			if err := m.importClaim(store, pod, uid, devices); err != nil {
				return checkpointClaimError(pod, uid, devices, err)
			}
		}
	}
	return nil
}

// importClaim validates one legacy checkpoint entry against its Pod and claim
// UIDs, then calls Adopt to verify live state and write the reservation to the
// staging database. Any error stops the entire checkpoint import.
func (m Migration) importClaim(store *Store, pod, uid k8stypes.UID, devices types.PreparedDevices) error {
	if len(devices) == 0 || devices[0] == nil {
		return errors.New("missing device identity")
	}
	owner := devices[0].ClaimNamespacedName
	if uid != owner.UID {
		return fmt.Errorf("claim key conflicts with saved UID %q", owner.UID)
	}
	if _, err := validateReservation(owner, pod, devices); err != nil {
		return err
	}
	if m.Adopt == nil {
		return errors.New("populated checkpoint requires a claim importer")
	}
	return m.Adopt(store, owner, pod, devices)
}

// Include only identifiers from the checkpoint. A malformed entry may lack
// its first device, and the full device records can contain CNI configuration.
func checkpointClaimError(pod, uid k8stypes.UID, devices types.PreparedDevices, err error) error {
	var name string
	var addresses []string
	for _, vf := range devices {
		if vf == nil {
			continue
		}
		if name == "" && vf.ClaimNamespacedName.Name != "" {
			name = vf.ClaimNamespacedName.NamespacedName.String()
		}
		if vf.PciAddress != "" {
			addresses = append(addresses, vf.PciAddress)
		}
	}
	return fmt.Errorf("import checkpoint claim %q (UID %q, pod UID %q, PCI addresses %q): %w", name, uid, pod, addresses, err)
}

func decodeCheckpoint(data []byte) (types.PreparedClaimsByPodUID, error) {
	var cp types.Checkpoint
	problems, err := strictjson.UnmarshalStrict(data, &cp)
	if err := errors.Join(err, errors.Join(problems...)); err != nil {
		return nil, err
	}
	if cp.V1 == nil {
		return nil, errors.New("checkpoint has no v1 payload")
	}
	if err := cp.VerifyChecksum(); err != nil {
		return nil, fmt.Errorf("verify legacy checkpoint checksum: %w", err)
	}
	// A legacy checkpoint may contain only the pre-bind snapshot for a
	// claim awaiting rollback. It cannot be adopted as a prepared claim.
	for uid, pending := range cp.V1.ClaimsPendingCleanup {
		if pending {
			err := errors.New("pending cleanup in the legacy checkpoint")
			for pod, claims := range cp.V1.PreparedClaimsByPodUID {
				if devices, ok := claims[uid]; ok {
					return nil, checkpointClaimError(pod, uid, devices, err)
				}
			}
			return nil, fmt.Errorf("claim UID %q: %w", uid, err)
		}
	}
	return cp.V1.PreparedClaimsByPodUID, nil
}

func regularFileExists(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("expected a regular file at %q", path)
	}
	return true, nil
}

// createDatabase publishes the staged database only after all imports pass validation.
// OpenNodeState holds the directory lock throughout initialization.
func createDatabase(path string, populate func(*Store) error) error {
	// A killed importer can leave only this unpublished staging file. The
	// directory lock excludes other importers, and the source is still intact.
	tmp := path + ".staging"
	exists, err := regularFileExists(tmp)
	if err != nil {
		return err
	}
	if exists {
		if err := os.Remove(tmp); err != nil {
			return err
		}
	}
	defer os.Remove(tmp)
	db, err := bolt.Open(tmp, 0600, nil)
	if err != nil {
		return err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucket([]byte(claimsBucket))
		return err
	})
	if err := errors.Join(err, db.Close()); err != nil {
		return err
	}
	store, err := Open(tmp)
	if err != nil {
		return err
	}
	err = populate(store)
	if err == nil {
		err = store.validateDatabase()
	}
	if err := errors.Join(err, store.Close()); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// validateDatabase checks the database pages and claim records before serving requests.
func (s *Store) validateDatabase() error {
	return s.db.View(func(tx *bolt.Tx) error {
		var problems error
		for err := range tx.Check() {
			problems = errors.Join(problems, err)
		}
		if problems != nil {
			return problems
		}
		owners := make(map[string]k8stypes.UID)
		return tx.Bucket([]byte(claimsBucket)).ForEach(func(key, data []byte) error {
			record, err := decodeClaim(k8stypes.UID(key), data)
			if err != nil {
				return err
			}
			switch record.Phase {
			case Preparing, Prepared, Unpreparing:
				return checkStoredReservation(record, owners)
			default:
				return fmt.Errorf("claim %q has unsupported phase %q", key, record.Phase)
			}
		})
	})
}

// checkStoredReservation checks one claim against the VF owners seen so far in
// this startup scan. A claim in teardown still owns its VFs until it is removed.
func checkStoredReservation(record *ClaimRecord, owners map[string]k8stypes.UID) error {
	claim := kubeletplugin.NamespacedObject{
		NamespacedName: k8stypes.NamespacedName{Namespace: record.ClaimNamespace, Name: record.ClaimName},
		UID:            record.ClaimUID,
	}
	addresses, err := validateReservation(claim, record.PodUID, record.Devices)
	if err != nil {
		return fmt.Errorf("invalid reservation for claim %q: %w", claim.UID, err)
	}
	for addr := range addresses {
		if previous, found := owners[addr]; found {
			return fmt.Errorf("%w: %s is recorded by claims %q and %q", ErrDeviceInUse, addr, previous, claim.UID)
		}
		owners[addr] = claim.UID
	}
	return nil
}

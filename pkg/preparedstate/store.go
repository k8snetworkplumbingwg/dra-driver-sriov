package preparedstate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	bolt "go.etcd.io/bbolt"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/keymutex"
)

const claimsBucket = "claims"

// ErrClaimNotFound means the store has no record for the requested claim UID.
var ErrClaimNotFound = errors.New("prepared claim not found")

// Store holds prepared claim records in a bbolt database.
type Store struct {
	bootID            string
	awaitingRuntime   atomic.Bool
	recovering        atomic.Bool
	claimRecovery     sync.Map // reservation incarnation -> recoveryState
	db                *bolt.DB
	publicationWake   chan struct{}
	podOperationLocks keymutex.KeyMutex
	publicationLocks  keymutex.KeyMutex
	// callbackMu orders callback admission against the start of Close.
	callbackMu sync.Mutex
	closing    bool
	callbacks  sync.WaitGroup
}

// ReadBootID identifies the current kernel boot across driver restarts.
func ReadBootID() (string, error) {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("read host boot ID: %w", err)
	}
	bootID := strings.TrimSpace(string(data))
	if bootID == "" {
		return "", errors.New("host boot ID is empty")
	}
	return bootID, nil
}

// BootID returns the node boot in which this store was opened.
func (s *Store) BootID() string { return s.bootID }

// Open opens an existing prepared-state database. Creation belongs to first-start
// initialization, which must account for a possible legacy checkpoint.
func Open(path string) (*Store, error) {
	bootID, err := ReadBootID()
	if err != nil {
		return nil, err
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{
		Timeout:  time.Second,
		OpenFile: openExistingFile,
	})
	if err != nil {
		return nil, fmt.Errorf("open prepared-state database: %w", err)
	}
	if err := db.View(func(tx *bolt.Tx) error {
		if tx.Bucket([]byte(claimsBucket)) == nil {
			return errors.New("prepared-state database is missing the claims bucket")
		}
		return nil
	}); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return newStore(db, bootID), nil
}

func newStore(db *bolt.DB, bootID string) *Store {
	return &Store{
		bootID:            bootID,
		db:                db,
		publicationWake:   make(chan struct{}, 1),
		podOperationLocks: newKeyedLocks(),
		publicationLocks:  newKeyedLocks(),
	}
}

// bbolt initializes zero-length files on writable opens. Preserve an empty
// file as evidence of a failed initialization or truncation.
func openExistingFile(path string, flags int, mode os.FileMode) (*os.File, error) {
	file, err := os.OpenFile(path, flags&^os.O_CREATE, mode)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && info.Size() == 0 {
		err = errors.New("empty prepared-state database")
	}
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

// PodOperationLocks returns the locks shared by prepare, unprepare, recovery,
// NRI callbacks and status acknowledgements. Callers lock by Pod UID to
// serialize operations across database transactions and host changes.
func (s *Store) PodOperationLocks() keymutex.KeyMutex { return s.podOperationLocks }

// BeginOperation keeps the store open until the operation finishes and rejects
// new operations once shutdown begins. On success, callers must defer the
// returned function to release their reference to the store.
func (s *Store) BeginOperation() (func(), error) {
	s.callbackMu.Lock()
	defer s.callbackMu.Unlock()
	if s.closing {
		return nil, errors.New("prepared-state store is shutting down")
	}
	s.callbacks.Add(1)
	return s.callbacks.Done, nil
}

// Close supports graceful driver shutdown by rejecting new operations and
// waiting for active ones to finish before releasing the database lock.
// For example, a sandbox callback may still need to record a successful CNI ADD.
// The owner stops and joins the status publisher before calling Close.
func (s *Store) Close() error {
	s.callbackMu.Lock()
	s.closing = true
	s.callbackMu.Unlock()
	s.callbacks.Wait()
	return s.db.Close()
}

// Get returns an independent snapshot of one claim.
func (s *Store) Get(uid k8stypes.UID) (*ClaimRecord, error) {
	var data []byte
	err := s.db.View(func(tx *bolt.Tx) error {
		value, err := claimValue(tx, uid)
		if err != nil {
			return err
		}
		// bbolt owns value until the transaction ends.
		data = bytes.Clone(value)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read claim %q: %w", uid, err)
	}
	return decodeClaim(uid, data)
}

// ClaimsForPod returns snapshots of the pod's claims in claim UID order,
// including claims being prepared or torn down. The claims bucket is keyed
// by claim UID, so the lookup scans its records in one read transaction.
func (s *Store) ClaimsForPod(podUID k8stypes.UID) ([]*ClaimRecord, error) {
	if podUID == "" {
		return nil, errors.New("claim lookup requires a pod UID")
	}
	claims, err := s.matchingClaims(func(record *ClaimRecord) bool { return record.PodUID == podUID })
	if err != nil {
		return nil, fmt.Errorf("read claims for pod %q: %w", podUID, err)
	}
	return claims, nil
}

// ClaimsWithAttachments returns snapshots for reconciliation with the NRI runtime.
func (s *Store) ClaimsWithAttachments() ([]*ClaimRecord, error) {
	return s.matchingClaims(func(record *ClaimRecord) bool { return len(record.Attachments) != 0 })
}

// ClaimsWithPendingPublications returns independent snapshots for the status
// worker. The read transaction ends before the worker contacts Kubernetes.
func (s *Store) ClaimsWithPendingPublications() ([]*ClaimRecord, error) {
	return s.matchingClaims(func(record *ClaimRecord) bool { return len(record.PendingPublications) > 0 })
}

func (s *Store) matchingClaims(matches func(*ClaimRecord) bool) ([]*ClaimRecord, error) {
	var claims []*ClaimRecord
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(claimsBucket)).ForEach(func(key, value []byte) error {
			record, err := decodeClaim(k8stypes.UID(key), value)
			if err != nil {
				return err
			}
			if matches(record) {
				claims = append(claims, record)
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return claims, nil
}

// claimValue returns the stored JSON bytes, which are valid only within tx.
func claimValue(tx *bolt.Tx, uid k8stypes.UID) ([]byte, error) {
	bucket := tx.Bucket([]byte(claimsBucket))
	key := []byte(uid)
	if value := bucket.Get(key); value != nil {
		return value, nil
	}
	if bucket.Bucket(key) != nil {
		return nil, errors.New("expected a claim record, found a nested bucket")
	}
	return nil, ErrClaimNotFound
}

func decodeClaim(uid k8stypes.UID, data []byte) (*ClaimRecord, error) {
	var record ClaimRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("decode claim %q: %w", uid, err)
	}
	if record.ClaimUID != uid {
		return nil, fmt.Errorf("claim key %q contains record for %q", uid, record.ClaimUID)
	}
	return &record, nil
}

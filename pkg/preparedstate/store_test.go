package preparedstate

import (
	"errors"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	bolt "go.etcd.io/bbolt"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

var testReservationIdentity = ReservationIdentity{NodeName: "node", AttachmentOwner: OwnerNRI, Fingerprint: "test-allocation"}

var _ = Describe("claim store", func() {
	It("checks readiness without writing and still checks commits before admission", func() {
		store := reservationStore()
		before := store.db.Stats()
		for range 3 {
			Expect(store.Ready()).To(Succeed())
		}
		after := store.db.Stats()
		Expect(after.TxStats.GetWrite()).To(Equal(before.TxStats.GetWrite()))

		Expect(store.ReadyForWrite()).To(Succeed())
		admitted := store.db.Stats()
		Expect(admitted.TxStats.GetWrite()).To(BeNumerically(">", after.TxStats.GetWrite()))
	})

	It("requires an initialized database", func() {
		path := filepath.Join(GinkgoT().TempDir(), "prepared-state.db")
		Expect(Open(path)).Error().To(MatchError(os.ErrNotExist))
		Expect(os.Stat(path)).Error().To(MatchError(os.ErrNotExist))
		Expect(os.WriteFile(path, nil, 0600)).To(Succeed())
		Expect(Open(path)).Error().To(HaveOccurred())

		info, err := os.Stat(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Size()).To(BeNumerically("==", 0))
		db, err := bolt.Open(path, 0600, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(db.Close()).To(Succeed())
		Expect(Open(path)).Error().To(HaveOccurred())
	})

	It("distinguishes unknown and unbound drivers after reopen", func() {
		store := reservationStore()
		claim := reservationClaim("claim-a")
		devices := types.PreparedDevices{
			{PciAddress: "0000:03:00.0", OriginalDriver: "iavf", OriginalDriverInspected: true},
			{PciAddress: "0000:03:00.1", OriginalDriverInspected: true},
			{PciAddress: "0000:03:00.2"},
			{PciAddress: "0000:03:00.3", OriginalDriver: "ixgbevf"}, // Older record with a driver name.
		}
		Expect(store.Reserve(testReservationIdentity, claim, "pod-a", devices)).To(Succeed())
		path := store.db.Path()
		Expect(store.Close()).To(Succeed())
		reopened, err := Open(path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(reopened.Close)
		record, err := reopened.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Devices).To(HaveLen(len(devices)))
		for i, want := range []struct {
			driver string
			known  bool
		}{
			{"iavf", true},
			{"", true},  // Inspected and unbound.
			{"", false}, // No binding observation.
			{"ixgbevf", true},
		} {
			device := record.Devices[i]
			driver, known := device.OriginalBinding()
			Expect(driver).To(Equal(want.driver))
			Expect(known).To(Equal(want.known))
		}
	})

	It("returns independent snapshots of sibling claims", func() {
		store := reservationStore()
		for _, vf := range []struct {
			claim, addr string
			pod         k8stypes.UID
		}{
			{"claim-c", "0000:01:00.3", "pod-a"},
			{"claim-b", "0000:01:00.2", "pod-b"},
			{"claim-a", "0000:01:00.1", "pod-a"},
		} {
			Expect(store.Reserve(testReservationIdentity, reservationClaim(vf.claim), vf.pod, types.PreparedDevices{{PciAddress: vf.addr}})).To(Succeed())
		}
		c, err := store.Get("claim-c")
		Expect(err).NotTo(HaveOccurred())
		Expect(store.BeginUnprepare(c.Snapshot())).To(Succeed())
		claims, err := store.ClaimsForPod("pod-a")
		Expect(err).NotTo(HaveOccurred())
		Expect(claims).To(HaveLen(2))
		Expect(claims[0].ClaimUID).To(Equal(k8stypes.UID("claim-a")))
		Expect(claims[1].ClaimUID).To(Equal(k8stypes.UID("claim-c")))
		Expect(claims[1].Phase).To(Equal(Unpreparing))
		missing, err := store.ClaimsForPod("missing")
		Expect(err).NotTo(HaveOccurred())
		Expect(missing).To(BeEmpty())

		// A failure late in the scan must not look like a complete list of siblings.
		Expect(store.db.Update(func(tx *bolt.Tx) error {
			return tx.Bucket([]byte(claimsBucket)).Put([]byte("z-future"), []byte(`{"version":2}`))
		})).NotTo(HaveOccurred())
		partial, err := store.ClaimsForPod("pod-a")
		Expect(err).To(MatchError(ErrUnsupportedVersion))
		Expect(partial).To(BeNil())
	})

	It("distinguishes missing claims, invalid entries and database errors", func() {
		path := filepath.Join(GinkgoT().TempDir(), "prepared-state.db")
		db, err := bolt.Open(path, 0600, nil)
		Expect(err).NotTo(HaveOccurred())
		err = db.Update(func(tx *bolt.Tx) error {
			bucket, err := tx.CreateBucket([]byte("claims"))
			if err != nil {
				return err
			}
			for key, value := range map[string]string{
				"claim-a": `{"version":1,"claimUID":"claim-a","devices":[{"OriginalDriver":"iavf"}]}`,
				"future":  `{"version":2}`,
				"wrong":   `{"version":1,"claimUID":"other"}`,
				"corrupt": `{`,
			} {
				if err := bucket.Put([]byte(key), []byte(value)); err != nil {
					return err
				}
			}
			_, err = bucket.CreateBucket([]byte("nested"))
			return err
		})
		Expect(errors.Join(err, db.Close())).To(Succeed())

		for range 2 {
			store, err := Open(path)
			Expect(err).NotTo(HaveOccurred())
			for range 2 {
				record, err := store.Get("claim-a")
				Expect(err).NotTo(HaveOccurred())
				Expect(record.Devices).To(HaveLen(1))
				Expect(record.Devices[0].OriginalDriver).To(Equal("iavf"))
				record.Devices[0].OriginalDriver = "vfio-pci"
			}
			Expect(store.Get("missing")).Error().To(MatchError(ErrClaimNotFound))
			Expect(store.Get("future")).Error().To(MatchError(ErrUnsupportedVersion))

			for _, key := range []k8stypes.UID{"corrupt", "wrong", "nested"} {
				_, err := store.Get(key)
				Expect(err).To(HaveOccurred())
				Expect(err).NotTo(MatchError(ErrClaimNotFound))
			}
			Expect(store.Close()).To(Succeed())
			Expect(store.Get("missing")).Error().To(MatchError(bolt.ErrDatabaseNotOpen))
		}
	})
})

package preparedstate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	bolt "go.etcd.io/bbolt"
	resourceapi "k8s.io/api/resource/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

func reservationStore() *Store {
	GinkgoHelper()
	db, err := bolt.Open(filepath.Join(GinkgoT().TempDir(), "prepared-state.db"), 0600, nil)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() {
		Expect(db.Close()).To(Succeed())
	})
	Expect(db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucket([]byte(claimsBucket))
		return err
	})).NotTo(HaveOccurred())
	return newStore(db, "test-boot")
}

func reservationClaim(name string) kubeletplugin.NamespacedObject {
	return kubeletplugin.NamespacedObject{
		NamespacedName: k8stypes.NamespacedName{Namespace: "default", Name: name},
		UID:            k8stypes.UID(name),
	}
}

func storeClaimFixture(store *Store, record ClaimRecord) {
	GinkgoHelper()
	data, err := json.Marshal(record)
	Expect(err).NotTo(HaveOccurred())
	Expect(store.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(claimsBucket)).Put([]byte(record.ClaimUID), data)
	})).NotTo(HaveOccurred())
}

func assertStoredClaim(store *Store, want ClaimRecord) {
	GinkgoHelper()
	got, err := store.Get(want.ClaimUID)
	Expect(err).NotTo(HaveOccurred())
	Expect(*got).To(Equal(want))
}

// deleteFixture has two VFs in one sandbox so each delete must preserve its sibling.
func deleteFixture(store *Store, claimPhase Phase, attachmentPhase AttachmentPhase) ClaimRecord {
	GinkgoHelper()
	device := &types.PreparedDevice{PciAddress: "0000:01:00.1", IfName: "net1", NetAttachDefConfig: `{"type":"sriov","deviceID":"0000:01:00.1"}`}
	device.Device.DeviceName, device.Device.PoolName = "vf1", "node"
	first := Attachment{PCIAddress: device.PciAddress, BootID: "boot1", SandboxID: "sandbox1", NetNS: "/run/netns/1",
		Phase: attachmentPhase, IfName: device.IfName, Args: [][2]string{{"K8S_POD_UID", "pod"}}, Config: device.NetAttachDefConfig}
	if attachmentPhase == Attached {
		first.Result = json.RawMessage(`{"cniVersion":"1.0.0"}`)
		device.NetworkDeviceData = &resourceapi.NetworkDeviceData{InterfaceName: device.IfName}
	}
	second := Attachment{PCIAddress: "0000:01:00.2", BootID: first.BootID, SandboxID: first.SandboxID, IfName: "net2", Phase: Attached}
	record := newPreparingRecord(reservationClaim("claim"), "pod", types.PreparedDevices{device, {PciAddress: second.PCIAddress, IfName: second.IfName}})
	record.Phase, record.Attachments = claimPhase, []Attachment{first, second}
	record.Revision = 3
	record.PendingPublications = []PendingPublication{{Generation: 2, Kind: UpsertDeviceStatus}}
	storeClaimFixture(store, record)
	return record
}

var _ = Describe("claim lifecycle", func() {
	Context("rejects reservations with missing identity", func() {
		for _, field := range []string{"claim UID", "claim namespace", "claim name", "pod UID"} {
			It(field, func() {
				store := reservationStore()
				claim := reservationClaim("claim-a")
				podUID := k8stypes.UID("pod")
				switch field {
				case "claim UID":
					claim.UID = ""
				case "claim namespace":
					claim.Namespace = ""
				case "claim name":
					claim.Name = ""
				case "pod UID":
					podUID = ""
				}
				err := store.Reserve(testReservationIdentity, claim, podUID, types.PreparedDevices{{PciAddress: "0000:0a:01.0"}})
				want := "reservation requires a " + field
				Expect(err).To(MatchError(want))
			})
		}
	})

	It("grants competing VF reservations to a single owner", func() {
		store := reservationStore()
		start := make(chan struct{})
		type result struct {
			claim kubeletplugin.NamespacedObject
			err   error
		}
		results := make(chan result, 2)
		for name, addr := range map[string]string{"claim-a": "0000:0a:01.0", "claim-b": "0000:0A:01.0"} {
			go func() {
				claim := reservationClaim(name)
				<-start
				results <- result{claim, store.Reserve(testReservationIdentity, claim, "pod", types.PreparedDevices{{PciAddress: addr}})}
			}()
		}
		close(start)
		first, second := <-results, <-results
		winner, loser := first, second
		if first.err != nil {
			winner, loser = second, first
		}
		Expect(winner.err).NotTo(HaveOccurred())
		Expect(loser.err).To(MatchError(ErrDeviceInUse))
		Expect(store.Get(loser.claim.UID)).Error().To(MatchError(ErrClaimNotFound))

		reserved, err := store.Get(winner.claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(reserved.Phase).To(Equal(Preparing))
		Expect(reserved.Revision).To(BeNumerically("==", 1))
		Expect(reserved.Incarnation).NotTo(BeEmpty())
		otherVF := types.PreparedDevices{{PciAddress: "0000:0a:02.0"}}
		Expect(store.Reserve(testReservationIdentity, winner.claim, "pod", otherVF)).To(MatchError(ErrClaimExists))
		Expect(store.Reserve(testReservationIdentity, loser.claim, "pod", otherVF)).To(Succeed())
		again, err := store.Get(winner.claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(again.Incarnation).To(Equal(reserved.Incarnation))
		Expect(again.Devices[0].PciAddress).To(Equal(reserved.Devices[0].PciAddress))
	})

	It("rejects a reservation when an existing owner cannot be decoded", func() {
		store := reservationStore()
		Expect(store.db.Update(func(tx *bolt.Tx) error {
			return tx.Bucket([]byte(claimsBucket)).Put([]byte("unknown"), []byte(`{"version":2}`))
		})).NotTo(HaveOccurred())
		claim := reservationClaim("new")
		err := store.Reserve(testReservationIdentity, claim, "pod", types.PreparedDevices{{PciAddress: "0000:0a:01.0"}})
		Expect(err).To(MatchError(ErrUnsupportedVersion))
		Expect(store.Get(claim.UID)).Error().To(MatchError(ErrClaimNotFound))
	})

	It("marks the expected preparation revision as prepared", func() {
		store := reservationStore()
		claim := reservationClaim("claim-a")
		devices := types.PreparedDevices{{PciAddress: "0000:0a:01.0", OriginalDriver: "iavf"}}
		devices[0].Device.DeviceName, devices[0].Device.PoolName = "vf0", "node"
		devices[0].Config = &configapi.VfConfig{Driver: "vfio-pci"}
		Expect(store.Reserve(testReservationIdentity, claim, "pod-a", devices)).To(Succeed())
		before, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		stale := before.Snapshot()
		stale.incarnation = "previous-incarnation"
		Expect(store.MarkPrepared(stale, before.Devices)).To(MatchError(ErrStalePreparation))
		Expect(store.MarkPrepared(before.Snapshot(), before.Devices)).To(Succeed())
		Expect(store.MarkPrepared(before.Snapshot(), before.Devices)).To(MatchError(ErrStalePreparation))
		after, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(store.MarkPrepared(after.Snapshot(), after.Devices)).To(HaveOccurred())
		want := *before
		want.Phase = Prepared
		want.PreparedBootID = store.BootID()
		want.Revision++
		status, err := devices[0].AllocatedDeviceStatus()
		Expect(err).NotTo(HaveOccurred())
		want.PendingPublications = []PendingPublication{{
			Generation: want.Revision, Kind: UpsertDeviceStatus, Devices: []resourceapi.AllocatedDeviceStatus{status},
		}}
		Expect(*after).To(Equal(want))
	})

	It("queues Multus status atomically across the reconciled claims", func() {
		store := reservationStore()
		identity := testReservationIdentity
		identity.AttachmentOwner = OwnerMultus
		var snapshots []ClaimSnapshot
		for name, pci := range map[string]string{"first": "0000:01:00.1", "second": "0000:01:00.2"} {
			devices := types.PreparedDevices{{PciAddress: pci}}
			claim := reservationClaim(name)
			Expect(store.Reserve(identity, claim, "pod", devices)).To(Succeed())
			record, err := store.Get(claim.UID)
			Expect(err).NotTo(HaveOccurred())
			Expect(store.MarkPrepared(record.Snapshot(), devices)).To(Succeed())
			record, err = store.Get(claim.UID)
			Expect(err).NotTo(HaveOccurred())
			snapshots = append(snapshots, record.Snapshot())
		}
		stale := snapshots[1]
		stale.revision++
		Expect(store.FinishMultusPrepare([]ClaimSnapshot{snapshots[0], stale})).To(MatchError(ErrStalePreparation))
		Expect(store.ClaimsWithPendingPublications()).To(BeEmpty())
		Expect(store.FinishMultusPrepare(snapshots)).To(Succeed())
		Expect(store.ClaimsWithPendingPublications()).To(HaveLen(2))
	})

	It("reports a missing claim when marking it prepared", func() {
		store := reservationStore()
		Expect(store.MarkPrepared(ClaimSnapshot{uid: "missing", incarnation: "old-incarnation", revision: 1}, nil)).To(MatchError(ErrClaimNotFound))
		Expect(store.Get("missing")).Error().To(MatchError(ErrClaimNotFound))
	})

	Context("retains VF ownership during teardown", func() {
		for _, phase := range []Phase{Preparing, Prepared} {
			It(string(phase), func() {
				store := reservationStore()
				claim := reservationClaim("claim-a")
				devices := types.PreparedDevices{{PciAddress: "0000:0a:01.0", OriginalDriver: "iavf"}}
				Expect(store.Reserve(testReservationIdentity, claim, "pod-a", devices)).To(Succeed())
				before, err := store.Get(claim.UID)
				Expect(err).NotTo(HaveOccurred())
				if phase == Prepared {
					Expect(store.MarkPrepared(before.Snapshot(), before.Devices)).To(Succeed())
					before, err = store.Get(claim.UID)
					Expect(err).NotTo(HaveOccurred())
				}
				stale := before.Snapshot()
				stale.incarnation = "previous-incarnation"
				Expect(store.BeginUnprepare(stale)).To(MatchError(ErrStalePreparation))
				Expect(store.BeginUnprepare(before.Snapshot())).To(Succeed())
				path := store.db.Path()
				Expect(store.Close()).To(Succeed())
				reopened, err := Open(path)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() {
					Expect(reopened.Close()).To(Succeed())
				})

				want := *before
				want.Phase = Unpreparing
				want.PendingPublications = nil
				want.Revision++
				Expect(reopened.BeginUnprepare(before.Snapshot())).To(MatchError(ErrStalePreparation))
				Expect(reopened.BeginUnprepare(want.Snapshot())).To(Succeed())
				Expect(reopened.MarkPrepared(want.Snapshot(), want.Devices)).To(HaveOccurred())
				Expect(reopened.Reserve(testReservationIdentity, reservationClaim("claim-b"), "pod-b", devices)).To(MatchError(ErrDeviceInUse))
				got, err := reopened.Get(claim.UID)
				Expect(err).NotTo(HaveOccurred())
				Expect(*got).To(Equal(want))
			})
		}
	})

	Context("requires completed cleanup before releasing ownership", func() {
		for _, tc := range []struct {
			name         string
			phase        Phase
			attachments  []Attachment
			publications []PendingPublication
		}{
			{name: "still preparing", phase: Preparing},
			{name: "still prepared", phase: Prepared},
			{name: "detach pending", phase: Unpreparing, attachments: []Attachment{{Phase: DeletePending}}},
			{name: "status pending", phase: Unpreparing, publications: []PendingPublication{{Generation: 1, Kind: PatchNetworkStatus}}},
		} {
			It(tc.name, func() {
				store := reservationStore()
				record := ClaimRecord{Version: RecordVersion, ClaimUID: "claim-a", Incarnation: "prep", Revision: 2,
					Phase: tc.phase, Attachments: tc.attachments, PendingPublications: tc.publications}
				storeClaimFixture(store, record)
				Expect(store.FinishUnprepare(record.Snapshot())).To(HaveOccurred())
				assertStoredClaim(store, record)
			})
		}
	})

	It("retains the reservation when cleanup cannot commit", func() {
		store := reservationStore()
		a := newPreparingRecord(reservationClaim("a"), "pod", types.PreparedDevices{{PciAddress: "0000:0a:01.0"}})
		a.Phase, a.Revision = Unpreparing, 2
		b := newPreparingRecord(reservationClaim("b"), "pod", types.PreparedDevices{{PciAddress: "0000:0a:02.0"}})
		a.Identity, b.Identity = testReservationIdentity, testReservationIdentity
		storeClaimFixture(store, a)
		storeClaimFixture(store, b)

		stale := a.Snapshot()
		stale.incarnation = "old-incarnation"
		Expect(store.FinishUnprepare(stale)).To(MatchError(ErrStalePreparation))
		stale = a.Snapshot()
		stale.revision--
		Expect(store.FinishUnprepare(stale)).To(MatchError(ErrStalePreparation))
		path := store.db.Path()
		Expect(store.Close()).To(Succeed())

		// Give bbolt a read-only file descriptor for a writable transaction.
		// Delete can stage the change, but writing the commit to disk must fail.
		db, err := bolt.Open(path, 0600, &bolt.Options{
			OpenFile: func(path string, _ int, _ os.FileMode) (*os.File, error) { return os.Open(path) },
		})
		Expect(err).NotTo(HaveOccurred())
		err = newStore(db, "test-boot").FinishUnprepare(a.Snapshot())
		Expect(db.Close()).To(Succeed())
		Expect(err).To(MatchError(syscall.EBADF))

		reopened, err := Open(path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(reopened.Close)
		assertStoredClaim(reopened, a)
		assertStoredClaim(reopened, b)
		other := reservationClaim("other")
		Expect(reopened.Reserve(testReservationIdentity, other, "other-pod", a.Devices)).To(MatchError(ErrDeviceInUse))
		Expect(reopened.FinishUnprepare(a.Snapshot())).To(Succeed())
		Expect(reopened.Get(a.ClaimUID)).Error().To(MatchError(ErrClaimNotFound))
		Expect(reopened.Reserve(testReservationIdentity, other, "other-pod", a.Devices)).To(Succeed())
		assertStoredClaim(reopened, b)
	})

	It("saves ADD inputs before invoking CNI", func() {
		store := reservationStore()
		const address = "0000:0a:01.0"
		input := Attachment{
			PCIAddress: address, BootID: "boot-1", SandboxID: "sandbox-1",
			NetNS: "/run/netns/pod", IfName: "net0",
			Args:   [][2]string{{"K8S_POD_UID", "pod"}, {"K8S_POD_INFRA_CONTAINER_ID", "sandbox-1"}},
			Config: "{\n  \"name\": \"net\", \"type\": \"sriov\", \"deviceID\": \"0000:0a:01.0\"\n}",
		}
		record := newPreparingRecord(reservationClaim("claim"), "pod", types.PreparedDevices{{
			PciAddress: address, IfName: input.IfName, NetAttachDefConfig: input.Config,
		}})
		storeClaimFixture(store, record)
		begin := func(intent Attachment) error {
			snapshot, err := store.BeginAdd(record.Snapshot(), intent)
			Expect(snapshot).To(BeZero())
			return err
		}
		Expect(begin(input)).To(HaveOccurred())
		Expect(store.MarkPrepared(record.Snapshot(), record.Devices)).To(Succeed())
		Expect(begin(input)).To(MatchError(ErrStalePreparation))
		prepared, err := store.Get(record.ClaimUID)
		Expect(err).NotTo(HaveOccurred())
		record = *prepared
		for _, tc := range []struct {
			name string
			edit func(*Attachment)
		}{
			{"wrong pod", func(a *Attachment) { a.Args = [][2]string{{"K8S_POD_UID", "other"}} }},
			{"wrong interface", func(a *Attachment) { a.IfName = "net1" }},
			{"wrong deviceID", func(a *Attachment) { a.Config = `{"deviceID":"0000:0a:01.1"}` }},
			{"unowned VF", func(a *Attachment) {
				a.PCIAddress = "0000:0a:01.1"
				a.Config = `{"deviceID":"0000:0a:01.1"}`
			}},
		} {
			By(tc.name, func() {
				invalid := input
				tc.edit(&invalid)
				Expect(begin(invalid)).To(HaveOccurred())
				assertStoredClaim(store, record)
			})
		}
		committed, err := store.BeginAdd(record.Snapshot(), input)
		Expect(err).NotTo(HaveOccurred())
		path := store.db.Path()
		Expect(store.Close()).To(Succeed())
		reopened, err := Open(path)
		Expect(err).NotTo(HaveOccurred())
		defer reopened.Close()
		pending := input
		pending.Phase = AddPending
		record.Attachments = []Attachment{pending}
		record.Revision++
		assertStoredClaim(reopened, record)
		Expect(committed).To(Equal(record.Snapshot()))
		Expect(reopened.BeginAdd(committed, input)).Error().To(HaveOccurred())
		assertStoredClaim(reopened, record)
	})

	It("commits the ADD result and status update together", func() {
		store := reservationStore()
		device := &types.PreparedDevice{PciAddress: "0000:01:00.1", IfName: "net0", NetAttachDefConfig: `{"type":"sriov"}`}
		device.Device.DeviceName, device.Device.PoolName = "vf1", "node"
		record := newPreparingRecord(reservationClaim("claim"), "pod", types.PreparedDevices{device})
		record.Phase = Prepared
		pending := Attachment{Phase: AddPending, PCIAddress: device.PciAddress, BootID: "boot", SandboxID: "sandbox",
			IfName: device.IfName, NetNS: "/run/netns/pod", Config: `{"type":"sriov","deviceID":"0000:01:00.1"}`}
		record.Attachments = []Attachment{pending}
		storeClaimFixture(store, record)
		network := &resourceapi.NetworkDeviceData{InterfaceName: "net0", IPs: []string{"192.0.2.5/24"}}
		result := map[string]any{"cniVersion": "1.0.0"}
		finish := func(observed Attachment) error {
			return store.FinishAdd(record.Snapshot(), observed, network, result)
		}
		old := pending
		old.SandboxID = "previous"
		Expect(finish(old)).To(HaveOccurred())
		assertStoredClaim(store, record)
		Expect(finish(pending)).To(Succeed())
		Expect(finish(pending)).To(MatchError(ErrStalePreparation))
		path := store.db.Path()
		Expect(store.Close()).To(Succeed())
		reopened, err := Open(path)
		Expect(err).NotTo(HaveOccurred())
		defer reopened.Close()
		got, err := reopened.Get(record.ClaimUID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Revision).To(Equal(record.Revision + 1))
		Expect(got.PendingPublications).To(HaveLen(1))
		Expect(got.Attachments[0].Phase).To(Equal(Attached))
		Expect(string(got.Attachments[0].Result)).To(Equal(`{"cniVersion":"1.0.0"}`))
		Expect(got.Devices[0].NetworkDeviceData).To(Equal(network))
		patch := got.PendingPublications[0]
		Expect(patch.Kind).To(Equal(PatchNetworkStatus))
		Expect(patch.Generation).To(Equal(got.Revision))
		Expect(patch.Devices).To(HaveLen(1))
		status := patch.Devices[0]
		Expect(status.Device).To(Equal("vf1"))
		Expect(status.Pool).To(Equal("node"))
		Expect(status.NetworkData).To(Equal(network))
		Expect(status.Data).NotTo(BeNil())
		Expect(string(status.Data.Raw)).To(Equal(`{"cniConfig":{"type":"sriov"},"cniResult":{"cniVersion":"1.0.0"},"vfConfig":null}`))
	})

	Context("resumes a pending DEL after reopening the store", func() {
		for _, tc := range []struct {
			claim      Phase
			attachment AttachmentPhase
		}{{Prepared, Attached}, {Unpreparing, AddPending}} {
			It(string(tc.claim)+"/"+string(tc.attachment), func() {
				store := reservationStore()
				record := deleteFixture(store, tc.claim, tc.attachment)
				uid := record.ClaimUID
				first := record.Attachments[0]
				Expect(store.FinishDelete(record.Snapshot(), first)).To(HaveOccurred())
				// A teardown callback can arrive after the namespace disappears.
				observed := Attachment{PCIAddress: first.PCIAddress, BootID: first.BootID, SandboxID: first.SandboxID}
				pending, committed, err := store.BeginDelete(record.Snapshot(), observed)
				Expect(err).NotTo(HaveOccurred())
				record.Attachments[0].Phase = DeletePending
				record.Revision++
				Expect(committed).To(Equal(record.Snapshot()))
				Expect(*pending).To(Equal(record.Attachments[0]))
				path := store.db.Path()
				Expect(store.Close()).To(Succeed())
				reopened, err := Open(path)
				Expect(err).NotTo(HaveOccurred())
				defer reopened.Close()
				assertStoredClaim(reopened, record)
				retry, retrySnapshot, err := reopened.BeginDelete(committed, observed)
				Expect(err).NotTo(HaveOccurred())
				Expect(retrySnapshot).To(Equal(committed))
				Expect(retry).To(Equal(pending))
				Expect(reopened.FinishDelete(retrySnapshot, *retry)).To(Succeed())
				got, err := reopened.Get(uid)
				Expect(err).NotTo(HaveOccurred())
				Expect(got.Revision).To(Equal(record.Revision + 1))
				Expect(got.Attachments).To(Equal(record.Attachments[1:]))
				Expect(got.Devices).To(Equal(record.Devices))
				Expect(got.PendingPublications).To(Equal(record.PendingPublications))
				Expect(reopened.Reserve(testReservationIdentity, reservationClaim("other"), "other-pod", record.Devices[:1])).To(MatchError(ErrDeviceInUse))
			})
		}
	})

	Context("rejects stale detach callbacks", func() {
		for _, operation := range []string{"begin", "finish"} {
			for _, stale := range []string{"sandbox", "boot", "VF", "revision", "incarnation"} {
				It(operation+"/"+stale, func() {
					store := reservationStore()
					record := deleteFixture(store, Prepared, DeletePending)
					current := record.Attachments[0]
					observed, snapshot := current, record.Snapshot()
					switch stale {
					case "sandbox":
						observed.SandboxID = "old-sandbox"
					case "boot":
						observed.BootID = "old-boot"
					case "VF":
						observed.PCIAddress = "0000:01:00.3"
					case "revision":
						snapshot.revision--
					case "incarnation":
						snapshot.incarnation = "old-preparation"
					}
					var err error
					if operation == "begin" {
						_, _, err = store.BeginDelete(snapshot, observed)
					} else {
						err = store.FinishDelete(snapshot, observed)
					}
					Expect(err).To(HaveOccurred())
					assertStoredClaim(store, record)
				})
			}
		}
	})

	Context("preserves the claim when an attachment write cannot commit", func() {
		for _, phase := range []AttachmentPhase{AddPending, Attached, DeletePending} {
			It(string(phase), func() {
				store := reservationStore()
				record := deleteFixture(store, Prepared, phase)
				input := record.Attachments[0]
				if phase == AddPending {
					input.Phase = ""
					record.Attachments = record.Attachments[1:]
					storeClaimFixture(store, record)
				}
				path := store.db.Path()
				Expect(store.Close()).To(Succeed())
				// The transaction can stage its changes, but its disk write fails.
				db, err := bolt.Open(path, 0600, &bolt.Options{
					NoGrowSync: true, // Reach the page write even if bbolt needs to grow the file.
					OpenFile:   func(path string, _ int, _ os.FileMode) (*os.File, error) { return os.Open(path) },
				})
				Expect(err).NotTo(HaveOccurred())
				failing := newStore(db, "test-boot")
				var committed ClaimSnapshot
				switch phase {
				case AddPending:
					committed, err = failing.BeginAdd(record.Snapshot(), input)
					Expect(committed).To(BeZero())
				case Attached:
					var inputs *Attachment
					inputs, committed, err = failing.BeginDelete(record.Snapshot(), record.Attachments[0])
					Expect(inputs).To(BeNil())
					Expect(committed).To(BeZero())
				case DeletePending:
					err = failing.FinishDelete(record.Snapshot(), record.Attachments[0])
				}
				Expect(db.Close()).To(Succeed())
				Expect(err).To(MatchError(syscall.EBADF))
				reopened, err := Open(path)
				Expect(err).NotTo(HaveOccurred())
				defer reopened.Close()
				assertStoredClaim(reopened, record)
			})
		}
	})

	It("acknowledges only the oldest matching generation", func() {
		store := reservationStore()
		record := ClaimRecord{Version: RecordVersion, ClaimUID: "a", Incarnation: "prep", Revision: 8, Phase: Unpreparing,
			PendingPublications: []PendingPublication{{Generation: 3, Kind: PatchNetworkStatus}, {Generation: 7, Kind: PatchNetworkStatus}}}
		storeClaimFixture(store, record)
		for _, tc := range []struct {
			incarnation string
			generation  uint64
		}{{"old-prep", 3}, {"prep", 7}, {"prep", 0}} {
			Expect(store.CompletePublication(record.ClaimUID, tc.incarnation, tc.generation)).To(MatchError(ErrStalePreparation))
			assertStoredClaim(store, record)
		}
		Expect(store.CompletePublication(record.ClaimUID, record.Incarnation, 3)).To(Succeed())
		record.PendingPublications = record.PendingPublications[1:]
		record.Revision++
		Expect(store.CompletePublication(record.ClaimUID, record.Incarnation, 3)).To(MatchError(ErrStalePreparation))
		assertStoredClaim(store, record)
		Expect(store.FinishUnprepare(record.Snapshot())).To(HaveOccurred())
		Expect(store.CompletePublication(record.ClaimUID, record.Incarnation, 7)).To(Succeed())
		current, err := store.Get(record.ClaimUID)
		Expect(err).NotTo(HaveOccurred())
		Expect(store.FinishUnprepare(current.Snapshot())).To(Succeed())
	})
})

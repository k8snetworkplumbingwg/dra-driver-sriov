package preparedstate

import (
	"context"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// Multus needs only the prepare publication. Run the store publisher without
// constructing a plugin or invoking any sandbox callbacks.
var _ = Describe("claim status publication", func() {
	target := func(name, device string) *resourceapi.ResourceClaim {
		return &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: k8stypes.UID(name)},
			Status: resourceapi.ResourceClaimStatus{
				ReservedFor: []resourceapi.ResourceClaimConsumerReference{{UID: "pod"}},
				Allocation: &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{{Driver: consts.DriverName, Pool: "node", Device: device}},
				}},
			},
		}
	}

	DescribeTable("allows unprepare after a permanent status rejection", func(rejection error) {
		store := reservationStore()
		claim := target("first", "net0")
		storeClaimFixture(store, ClaimRecord{
			Version: RecordVersion, ClaimUID: claim.UID, ClaimNamespace: claim.Namespace, ClaimName: claim.Name,
			PodUID: "pod", Incarnation: "prep", Revision: 3, Phase: Prepared,
			PendingPublications: []PendingPublication{{
				Generation: 2, Kind: UpsertDeviceStatus,
				Devices: []resourceapi.AllocatedDeviceStatus{{Driver: consts.DriverName, Pool: "node", Device: "net0"}},
			}},
		})
		client := k8sfake.NewSimpleClientset(claim)
		attempts := 0
		client.PrependReactor("update", "resourceclaims", func(action clienttesting.Action) (bool, runtime.Object, error) {
			Expect(action.GetSubresource()).To(Equal("status"))
			attempts++
			return true, nil, rejection
		})

		store.publishPendingStatuses(context.Background(), client.ResourceV1())
		Expect(attempts).To(Equal(1))
		record, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(record.PendingPublications).To(BeEmpty())
		Expect(store.BeginUnprepare(record.Snapshot())).To(Succeed())
		current, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(store.FinishUnprepare(current.Snapshot())).To(Succeed())
	},
		Entry("invalid", apierrors.NewInvalid(schema.GroupKind{Kind: "ResourceClaim"}, "first", nil)),
		Entry("forbidden", apierrors.NewForbidden(resourceapi.Resource("resourceclaims"), "first", nil)),
	)

	It("waits for an in-flight write and skips stale snapshots after teardown", func(ctx SpecContext) {
		store := reservationStore()
		// These UIDs have the same FNV-1a 32-bit hash, so the previous
		// hashed locks serialized them regardless of the node's CPU count.
		claim := target("claim-1dzz9sv", "net0")
		other := ClaimRecord{
			Version: RecordVersion, ClaimUID: "claim-1my1y60", ClaimNamespace: "default", ClaimName: "other",
			PodUID: "other-pod", Incarnation: "other-prep", Revision: 2, Phase: Prepared,
		}
		storeClaimFixture(store, other)
		update := PendingPublication{
			Generation: 2, Kind: UpsertDeviceStatus,
			Devices: []resourceapi.AllocatedDeviceStatus{{Driver: consts.DriverName, Pool: "node", Device: "net0"}},
		}
		record := ClaimRecord{
			Version: RecordVersion, ClaimUID: claim.UID, ClaimNamespace: claim.Namespace, ClaimName: claim.Name,
			PodUID: "pod", Incarnation: "prep", Revision: 2, Phase: Prepared,
			PendingPublications: []PendingPublication{update},
		}
		storeClaimFixture(store, record)
		client := k8sfake.NewSimpleClientset(claim)
		entered, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		defer release()
		client.PrependReactor("update", "resourceclaims", func(clienttesting.Action) (bool, runtime.Object, error) {
			close(entered)
			select {
			case <-resume:
			case <-ctx.Done():
			}
			return false, nil, nil
		})
		locks := store.PodOperationLocks()
		locks.LockKey("pod")
		unlock := sync.OnceFunc(func() { _ = locks.UnlockKey("pod") })
		defer unlock()
		published := make(chan error, 1)
		go func() {
			published <- store.publishClaimStatus(ctx, client.ResourceV1(), &record, update)
		}()
		Eventually(entered).Should(BeClosed())
		started := make(chan error, 1)
		go func() {
			started <- store.BeginUnprepare(record.Snapshot())
		}()
		unrelated := make(chan error, 1)
		go func() {
			unrelated <- store.BeginUnprepare(other.Snapshot())
		}()
		Eventually(unrelated).Should(Receive(BeNil()))
		Consistently(started, 50*time.Millisecond).ShouldNot(Receive())
		release()
		Eventually(started).Should(Receive(BeNil()))
		// The API write finished, but acknowledgement must wait for the store's pod lock.
		Consistently(published, 50*time.Millisecond).ShouldNot(Receive())
		current, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(current.PendingPublications).To(BeEmpty())
		Expect(store.FinishUnprepare(current.Snapshot())).To(Succeed())
		unlock()
		Eventually(published).Should(Receive(BeNil()))
		client.ClearActions()
		Expect(store.publishClaimStatus(ctx, client.ResourceV1(), &record, update)).To(Succeed())
		Expect(client.Actions()).To(BeEmpty())
	})

	It("publishes queued prepare status without NRI", func() {
		store := reservationStore()
		path := store.db.Path()
		prepare := func(claim *resourceapi.ResourceClaim, address string) {
			GinkgoHelper()
			owner := reservationClaim(claim.Name)
			vf := &types.PreparedDevice{PciAddress: address}
			vf.Device.PoolName, vf.Device.DeviceName = "node", claim.Status.Allocation.Devices.Results[0].Device
			Expect(store.Reserve(testReservationIdentity, owner, "pod", types.PreparedDevices{vf})).To(Succeed())
			record, err := store.Get(owner.UID)
			Expect(err).NotTo(HaveOccurred())
			Expect(store.MarkPrepared(record.Snapshot(), record.Devices)).To(Succeed())
		}
		first := target("first", "net0")
		second := target("second", "net1")
		prepare(first, "0000:01:00.0")
		Expect(store.Close()).To(Succeed())
		store, err := Open(path)
		Expect(err).NotTo(HaveOccurred())
		defer store.Close()
		client := k8sfake.NewSimpleClientset(first, second)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			store.RunStatusPublisher(ctx, client.ResourceV1())
		}()
		defer func() { cancel(); <-done }()
		verifyPublished := func(name, device string) {
			GinkgoHelper()
			Expect(wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
				record, err := store.Get(k8stypes.UID(name))
				return err == nil && len(record.PendingPublications) == 0, err
			})).NotTo(HaveOccurred())
			claim, err := client.ResourceV1().ResourceClaims("default").Get(ctx, name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(claim.Status.Devices).To(HaveLen(1))
			Expect(claim.Status.Devices[0].Device).To(Equal(device))
		}
		// Reopening clears process-local signals. The startup scan finds first,
		// then second's prepare commit wakes the publisher before its 15s retry.
		verifyPublished("first", "net0")
		prepare(second, "0000:01:00.1")
		verifyPublished("second", "net1")
	})
})

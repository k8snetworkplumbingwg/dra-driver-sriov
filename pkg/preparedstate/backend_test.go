package preparedstate

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

var _ = Describe("node storage selection", func() {
	It("requires matching ownership and standalone runtime synchronization before admission", func() {
		dir := GinkgoT().TempDir()
		node, err := OpenNodeState(dir, Migration{})
		Expect(err).NotTo(HaveOccurred())
		Expect(node.Store.Reserve(testReservationIdentity, reservationClaim("claim"), "pod", types.PreparedDevices{{PciAddress: "0000:01:00.1"}})).To(Succeed())
		Expect(node.Close()).To(Succeed())
		node, err = OpenNodeState(dir, Migration{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(node.Close)
		store := node.Store
		Expect(store.BeginRecovery("other", OwnerNRI)).To(HaveOccurred())
		Expect(store.BeginRecovery("node", OwnerMultus)).To(HaveOccurred())
		Expect(store.BeginRecovery("node", OwnerNRI)).To(Succeed())
		claims, err := store.Claims()
		Expect(err).NotTo(HaveOccurred())
		store.StartClaimRecovery(claims)
		Expect(store.Ready()).To(HaveOccurred())
		store.RuntimeSynchronized()
		Expect(store.Ready()).To(HaveOccurred())
		Expect(store.ReadyForWrite()).To(Succeed())
		Expect(store.ClaimReady(claims[0])).To(HaveOccurred())
		store.FinishClaimRecovery(claims[0])
		Expect(store.Ready()).To(Succeed())
		Expect(store.ClaimReady(claims[0])).To(Succeed())
	})
	It("preserves an empty checkpoint when the database has no migration record", func() {
		dir := GinkgoT().TempDir()
		node, err := OpenNodeState(dir, Migration{})
		Expect(err).NotTo(HaveOccurred())
		Expect(node.Close()).To(Succeed())
		path := filepath.Join(dir, consts.DriverPluginCheckpointFile)
		data, err := types.MarshalCheckpointForTest(types.NewCheckpointForTest())
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(path, data, 0600)).To(Succeed())

		Expect(OpenNodeState(dir, Migration{})).Error().To(MatchError(ContainSubstring("no matching migration record")))
		Expect(os.ReadFile(path)).To(Equal(data))
		Expect(os.Stat(filepath.Join(dir, databaseFile))).Error().NotTo(HaveOccurred())
	})

	It("keeps the source checkpoint when a claim is pending cleanup", func() {
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, consts.DriverPluginCheckpointFile)
		cp := types.NewCheckpointForTest()
		cp.V1.ClaimsPendingCleanup = map[k8stypes.UID]bool{"claim-a": true}
		data, err := types.MarshalCheckpointForTest(cp)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(path, data, 0600)).To(Succeed())
		Expect(OpenNodeState(dir, Migration{})).Error().To(MatchError(ContainSubstring("pending cleanup")))
		Expect(os.ReadFile(path)).To(Equal(data))
		Expect(os.Stat(filepath.Join(dir, databaseFile))).Error().To(MatchError(os.ErrNotExist))
	})

	It("reports available identifiers even when the first checkpoint device is missing", func() {
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, consts.DriverPluginCheckpointFile)
		cp := types.NewCheckpointForTest()
		cp.V1.PreparedClaimsByPodUID["pod-a"] = types.PreparedDevicesByClaimID{
			"claim-a": {nil, {ClaimNamespacedName: reservationClaim("claim-a"), PciAddress: "0000:01:00.1"}},
		}
		source, err := types.MarshalCheckpointForTest(cp)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(path, source, 0600)).To(Succeed())
		_, err = OpenNodeState(dir, Migration{})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(And(ContainSubstring("default/claim-a"), ContainSubstring("pod-a"),
			ContainSubstring("0000:01:00.1"), ContainSubstring("missing device identity")))
		Expect(os.ReadFile(path)).To(Equal(source))
		Expect(os.Stat(filepath.Join(dir, databaseFile))).Error().To(MatchError(os.ErrNotExist))
	})

	It("preserves the entire checkpoint when the last of ten claims fails adoption", func() {
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, consts.DriverPluginCheckpointFile)
		cp := types.NewCheckpointForTest()
		for i := range 10 {
			pod := k8stypes.UID(fmt.Sprintf("pod-%d", i))
			owner := reservationClaim(fmt.Sprintf("claim-%d", i))
			owner.UID = k8stypes.UID(fmt.Sprintf("uid-%d", i))
			cp.V1.PreparedClaimsByPodUID[pod] = types.PreparedDevicesByClaimID{owner.UID: {{
				ClaimNamespacedName: owner, PodUID: string(pod), PciAddress: fmt.Sprintf("0000:01:%02x.0", i),
				NetAttachDefConfig: "private-network-config",
			}}}
		}
		source, err := types.MarshalCheckpointForTest(cp)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(path, source, 0600)).To(Succeed())

		// Map iteration order varies. Fail by position and capture the actual owner.
		failure := errors.New("missing CNI cache entry")
		var failedOwner, failedUID, failedPod, failedPCI string
		imported := 0
		m := Migration{Adopt: func(s *Store, owner kubeletplugin.NamespacedObject, pod k8stypes.UID, devices types.PreparedDevices) error {
			if imported == 9 && failedOwner == "" {
				failedOwner, failedUID = owner.Name, string(owner.UID)
				failedPod, failedPCI = string(pod), devices[0].PciAddress
				return failure
			}
			if err := s.Reserve(testReservationIdentity, owner, pod, devices); err != nil {
				return err
			}
			record, err := s.Get(owner.UID)
			if err != nil {
				return err
			}
			if err := s.MarkPrepared(record.Snapshot(), devices); err != nil {
				return err
			}
			imported++
			return nil
		}}
		_, err = OpenNodeState(dir, m)
		Expect(errors.Is(err, failure)).To(BeTrue())
		Expect(imported).To(Equal(9))
		Expect(err.Error()).To(And(ContainSubstring("default/"+failedOwner), ContainSubstring(failedUID), ContainSubstring(failedPod),
			ContainSubstring(failedPCI), ContainSubstring(failure.Error()), Not(ContainSubstring("private-network-config"))))
		Expect(os.ReadFile(path)).To(Equal(source))
		for _, file := range []string{databaseFile, databaseFile + ".staging"} {
			Expect(os.Stat(filepath.Join(dir, file))).Error().To(MatchError(os.ErrNotExist))
		}

		imported = 0
		node, err := OpenNodeState(dir, m)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(node.Close)
		Expect(imported).To(Equal(10))
		Expect(node.Store.Claims()).To(HaveLen(10))
		Expect(os.Stat(path)).Error().To(MatchError(os.ErrNotExist))
	})

	It("publishes a complete import before removing the source and resumes after interruption", func() {
		dir := GinkgoT().TempDir()
		checkpoint := filepath.Join(dir, consts.DriverPluginCheckpointFile)
		old, err := os.ReadFile(filepath.Join("testdata", "checkpoint-6d4d3b6.json"))
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(checkpoint, old, 0600)).To(Succeed())
		interrupted := true
		imports := 0
		m := Migration{Adopt: func(s *Store, owner kubeletplugin.NamespacedObject, pod k8stypes.UID, devices types.PreparedDevices) error {
			imports++
			if err := s.Reserve(testReservationIdentity, owner, pod, devices); err != nil {
				return err
			}
			if interrupted {
				return errors.New("interrupted")
			}
			rec, err := s.Get(owner.UID)
			if err != nil {
				return err
			}
			return s.MarkPrepared(rec.Snapshot(), devices)
		}}
		Expect(OpenNodeState(dir, m)).Error().To(MatchError(ContainSubstring("interrupted")))
		Expect(os.ReadFile(checkpoint)).To(Equal(old))
		Expect(os.Stat(filepath.Join(dir, databaseFile))).Error().To(MatchError(os.ErrNotExist))
		interrupted = false
		node, err := OpenNodeState(dir, m)
		Expect(err).NotTo(HaveOccurred())
		record, err := node.Store.Get("claim-a")
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Phase).To(Equal(Prepared))
		Expect(OpenNodeState(dir, m)).Error().To(MatchError(syscall.EWOULDBLOCK))
		Expect(node.Close()).To(Succeed())
		Expect(os.Stat(checkpoint)).Error().To(MatchError(os.ErrNotExist))
		// Crash after durable rename, before unlink.
		Expect(os.WriteFile(checkpoint, old, 0600)).To(Succeed())
		node, err = OpenNodeState(dir, m)
		Expect(err).NotTo(HaveOccurred())
		restored, err := node.Store.Get("claim-a")
		Expect(err).NotTo(HaveOccurred())
		Expect(restored).To(Equal(record))
		Expect(node.Close()).To(Succeed())
		Expect(os.Stat(checkpoint)).Error().To(MatchError(os.ErrNotExist))
		node, err = OpenNodeState(dir, m)
		Expect(err).NotTo(HaveOccurred())
		Expect(node.Close()).To(Succeed())
		Expect(imports).To(Equal(2))
		other, err := types.MarshalCheckpointForTest(types.NewCheckpointForTest())
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(checkpoint, other, 0600)).To(Succeed())
		Expect(OpenNodeState(dir, m)).Error().To(MatchError(ContainSubstring("no matching migration record")))
		Expect(os.ReadFile(checkpoint)).To(Equal(other))
	})
	It("retries a killed importer from the original checkpoint", func() {
		const childDir = "DRA_TEST_KILL_CHECKPOINT_IMPORT"
		if dir := os.Getenv(childDir); dir != "" {
			_, err := OpenNodeState(dir, Migration{Adopt: func(store *Store, owner kubeletplugin.NamespacedObject, pod k8stypes.UID, devices types.PreparedDevices) error {
				if err := store.Reserve(testReservationIdentity, owner, pod, devices); err != nil {
					return err
				}
				os.Exit(47)
				return nil
			}})
			Fail(fmt.Sprintf("expected exit during import, got %v", err))
		}
		dir := GinkgoT().TempDir()
		data, err := os.ReadFile(filepath.Join("testdata", "checkpoint-6d4d3b6.json"))
		Expect(err).NotTo(HaveOccurred())
		path := filepath.Join(dir, consts.DriverPluginCheckpointFile)
		Expect(os.WriteFile(path, data, 0600)).To(Succeed())
		cmd := exec.Command(os.Args[0], "-test.run=^TestPreparedState$", "-ginkgo.focus=retries a killed importer")
		cmd.Env = append(os.Environ(), childDir+"="+dir)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		Expect(errors.As(err, &exit)).To(BeTrue(), string(out))
		Expect(exit.ExitCode()).To(Equal(47), string(out))
		Expect(os.ReadFile(path)).To(Equal(data))
		Expect(os.Stat(filepath.Join(dir, databaseFile))).Error().To(MatchError(os.ErrNotExist))
		node, err := OpenNodeState(dir, Migration{Adopt: func(store *Store, owner kubeletplugin.NamespacedObject, pod k8stypes.UID, devices types.PreparedDevices) error {
			return store.Reserve(testReservationIdentity, owner, pod, devices)
		}})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(node.Close)
		Expect(node.Store.Get("claim-a")).Error().NotTo(HaveOccurred())
		Expect(os.Stat(filepath.Join(dir, databaseFile+".staging"))).Error().To(MatchError(os.ErrNotExist))
	})
	It("retains evidence when fresh-node verification fails", func() {
		dir := GinkgoT().TempDir()
		Expect(OpenNodeState(dir, Migration{CheckFresh: func() error { return errors.New("live claim") }})).Error().To(MatchError("live claim"))
		Expect(os.Stat(filepath.Join(dir, databaseFile))).Error().To(MatchError(os.ErrNotExist))
	})
	It("validates checkpoint format before switching", func() {
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, consts.DriverPluginCheckpointFile)

		empty, err := types.MarshalCheckpointForTest(types.NewCheckpointForTest())
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(path, empty, 0600)).To(Succeed())
		Expect(decodeCheckpoint(empty)).Error().NotTo(HaveOccurred())
		for _, input := range [][]byte{
			nil, []byte(`{"v1":`), []byte(`{"checksum":123}`), []byte(`{"v1":{},"checksum":1}`),
			bytes.Replace(empty, []byte(`"v1"`), []byte(`"v2"`), 1),
			bytes.Replace(empty, []byte(`"v1":{}`), []byte(`"v1":{},"v1":{}`), 1),
			bytes.Replace(empty, []byte(`"v1":{}`), []byte(`"v1":{"futureData":true}`), 1),
		} {
			Expect(os.WriteFile(path, input, 0600)).To(Succeed())
			Expect(OpenNodeState(dir, Migration{})).Error().To(MatchError(ContainSubstring("read checkpoint")))
			Expect(os.Stat(filepath.Join(dir, databaseFile))).Error().To(MatchError(os.ErrNotExist))
			data, err := os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())
			Expect(data).To(Equal(input))
		}
	})

	Context("checks stored VF ownership at startup", func() {
		for _, tc := range []struct {
			name    string
			address string
			pod     string
			wantErr string
		}{
			{"distinct VFs in one pod", "0000:0a:00.2", "", ""},
			{"VF still owned during teardown", "0000:0A:00.1", "", "0000:0a:00.1 is recorded by claims \"first\" and \"second\""},
			{"invalid stored PCI address", "broken", "", "full PCI address"},
			{"VF identifies another pod", "0000:0a:00.2", "other-pod", "has pod UID"},
		} {
			It(tc.name, func() {
				dir := GinkgoT().TempDir()
				node, err := OpenNodeState(dir, Migration{})
				Expect(err).NotTo(HaveOccurred())
				first := newPreparingRecord(reservationClaim("first"), "pod", types.PreparedDevices{{PciAddress: "0000:0a:00.1"}})
				first.Phase = Unpreparing
				second := newPreparingRecord(reservationClaim("second"), "pod", types.PreparedDevices{{PciAddress: tc.address, PodUID: tc.pod}})
				// Write fixtures directly so inconsistent records can reach the startup check.
				storeClaimFixture(node.Store, first)
				storeClaimFixture(node.Store, second)
				Expect(node.Close()).To(Succeed())

				reopened, err := OpenNodeState(dir, Migration{})
				if reopened != nil {
					defer reopened.Close()
				}
				if tc.wantErr == "" {
					Expect(err).NotTo(HaveOccurred())
					return
				}
				Expect(reopened).To(BeNil())
				Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
				// Open the database directly to verify that rejection preserved both records.
				store, err := Open(filepath.Join(dir, databaseFile))
				Expect(err).NotTo(HaveOccurred())
				defer store.Close()
				assertStoredClaim(store, first)
				assertStoredClaim(store, second)
			})
		}
	})
})

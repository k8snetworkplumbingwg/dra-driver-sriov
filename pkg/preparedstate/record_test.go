package preparedstate

import (
	"encoding/json"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

var _ = Describe("claim snapshots", func() {
	It("rejects another claim even when its incarnation and revision match", func() {
		record := ClaimRecord{ClaimUID: "first", Incarnation: "prep", Revision: 1}
		snapshot := record.Snapshot()
		Expect(snapshot.UID()).To(Equal(record.ClaimUID))
		Expect(record.CheckSnapshot(snapshot)).To(Succeed())
		record.ClaimUID = "second"
		Expect(record.CheckSnapshot(snapshot)).To(MatchError(ErrStalePreparation))
	})
})

var _ = Describe("claim record encoding", func() {
	It("preserves the prepared devices in versioned JSON", func() {
		record := ClaimRecord{
			Version: RecordVersion, ClaimUID: "claim-a", ClaimNamespace: "default",
			ClaimName: "network-a", PodUID: "pod-p", Incarnation: "prep-1",
			Revision: 3, Phase: Unpreparing,
			Devices: types.PreparedDevices{
				{PciAddress: "0000:03:00.1", OriginalDriver: "iavf"},
			},
		}
		data, err := json.Marshal(record)
		Expect(err).NotTo(HaveOccurred())

		var snapshot ClaimRecord
		Expect(json.Unmarshal(data, &snapshot)).To(Succeed())
		Expect(snapshot).To(Equal(record))
		snapshot.Devices[0].OriginalDriver = "vfio-pci"
		Expect(record.Devices[0].OriginalDriver).To(Equal("iavf"))
	})

	Context("preserves attachment identity and phase", func() {
		for _, phase := range []AttachmentPhase{AddPending, Attached, DeletePending} {
			It(string(phase), func() {
				attachment := Attachment{
					PCIAddress: "0000:03:00.1",
					BootID:     "boot-1",
					SandboxID:  "sandbox-1",
					Phase:      phase,
					NetNS:      "/run/netns/pod-p",
					IfName:     "net1",
					Args:       [][2]string{{"K8S_POD_UID", "pod-p"}, {"K8S_POD_NAME", "worker"}},
					Config:     "{\n  \"name\": \"secondary\", \"type\": \"sriov\"\n}",
				}
				if phase != AddPending {
					attachment.Result = json.RawMessage(`{"cniVersion":"1.0.0","interfaces":[{"name":"net1"}]}`)
				}
				record := ClaimRecord{Version: RecordVersion, Attachments: []Attachment{attachment}}
				data, err := json.Marshal(record)
				Expect(err).NotTo(HaveOccurred())
				var decoded ClaimRecord
				Expect(json.Unmarshal(data, &decoded)).To(Succeed())
				Expect(decoded.Attachments).To(Equal(record.Attachments))
			})
		}
	})

	Context("rejects invalid records without modifying the receiver", func() {
		for _, tc := range []struct {
			name        string
			input       string
			unsupported bool
		}{
			{name: "truncated JSON", input: `{"version":1`},
			{name: "missing version", input: `{}`},
			{name: "null version", input: `{"version":null}`},
			{name: "invalid version", input: `{"version":"1"}`},
			{name: "invalid current payload", input: `{"version":1,"claimUID":"other","devices":{}}`},
			{name: "future payload", input: `{"version":2,"devices":{}}`, unsupported: true},
		} {
			It(tc.name, func() {
				original := ClaimRecord{Version: RecordVersion, ClaimUID: "claim-a"}
				got := original
				err := json.Unmarshal([]byte(tc.input), &got)
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, ErrUnsupportedVersion)).To(Equal(tc.unsupported))
				Expect(got).To(Equal(original))
			})
		}
	})

	It("preserves pending status updates and generation order", func() {
		shareID := "e1b48e4a-1a58-4236-9388-2ef4efc97445"
		prepared := resourceapi.AllocatedDeviceStatus{
			Driver:  "sriov.example.com",
			Pool:    "node-a",
			Device:  "vf-1",
			ShareID: &shareID,
			Data:    &runtime.RawExtension{Raw: []byte(`{"mode":"standalone"}`)},
		}
		attached := *prepared.DeepCopy()
		attached.NetworkData = &resourceapi.NetworkDeviceData{InterfaceName: "net1"}
		record := ClaimRecord{
			Version:  RecordVersion,
			Revision: 4,
			PendingPublications: []PendingPublication{
				{Generation: 2, Kind: UpsertDeviceStatus, Devices: []resourceapi.AllocatedDeviceStatus{prepared}},
				{Generation: 4, Kind: PatchNetworkStatus, Devices: []resourceapi.AllocatedDeviceStatus{attached}},
			},
		}

		data, err := json.Marshal(record)
		Expect(err).NotTo(HaveOccurred())
		var decoded ClaimRecord
		Expect(json.Unmarshal(data, &decoded)).To(Succeed())
		Expect(decoded.PendingPublications).To(Equal(record.PendingPublications))
	})
})

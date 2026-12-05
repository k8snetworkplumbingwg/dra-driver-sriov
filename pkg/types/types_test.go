package types_test

import (
	"bytes"
	"encoding/json"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1beta1"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager/checksum"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	draTypes "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

var _ = Describe("Types", func() {
	DescribeTable("IsPCIAddress", func(address string, valid bool) {
		Expect(draTypes.IsPCIAddress(address)).To(Equal(valid))
	},
		Entry("minimum address", "0000:00:00.0", true),
		Entry("maximum address", "ffff:ff:1f.7", true),
		Entry("mixed-case hexadecimal", "aBcD:0F:1A.3", true),
		Entry("empty address", "", false),
		Entry("missing domain", "01:00.0", false),
		Entry("short bus", "0000:1:00.0", false),
		Entry("non-hexadecimal digit", "0000:0g:00.0", false),
		Entry("device above 31", "0000:01:20.0", false),
		Entry("function above 7", "0000:01:00.8", false),
		Entry("wrong function separator", "0000:01:00:0", false),
		Entry("trailing whitespace", "0000:01:00.0 ", false),
	)

	Context("AddDeviceIDToNetConf", func() {
		It("should add deviceID to valid JSON config", func() {
			originalConfig := `{"type": "sriov", "name": "mynet"}`
			deviceID := "0000:01:00.0"

			result, err := draTypes.AddDeviceIDToNetConf(originalConfig, deviceID)
			Expect(err).NotTo(HaveOccurred())

			// Parse result to verify deviceID was added
			var config map[string]interface{}
			err = json.Unmarshal([]byte(result), &config)
			Expect(err).NotTo(HaveOccurred())
			Expect(config["deviceID"]).To(Equal(deviceID))
			Expect(config["type"]).To(Equal("sriov"))
			Expect(config["name"]).To(Equal("mynet"))
		})

		It("should replace existing deviceID in config", func() {
			originalConfig := `{"type": "sriov", "deviceID": "old-device", "name": "mynet"}`
			deviceID := "0000:01:00.0"

			result, err := draTypes.AddDeviceIDToNetConf(originalConfig, deviceID)
			Expect(err).NotTo(HaveOccurred())

			// Parse result to verify deviceID was replaced
			var config map[string]interface{}
			err = json.Unmarshal([]byte(result), &config)
			Expect(err).NotTo(HaveOccurred())
			Expect(config["deviceID"]).To(Equal(deviceID))
			Expect(config["type"]).To(Equal("sriov"))
			Expect(config["name"]).To(Equal("mynet"))
		})

		It("should handle empty JSON object", func() {
			originalConfig := `{}`
			deviceID := "0000:01:00.0"

			result, err := draTypes.AddDeviceIDToNetConf(originalConfig, deviceID)
			Expect(err).NotTo(HaveOccurred())

			// Parse result to verify deviceID was added
			var config map[string]interface{}
			err = json.Unmarshal([]byte(result), &config)
			Expect(err).NotTo(HaveOccurred())
			Expect(config["deviceID"]).To(Equal(deviceID))
		})

		It("should handle complex nested configuration", func() {
			originalConfig := `{
				"type": "sriov",
				"name": "mynet",
				"ipam": {
					"type": "static",
					"addresses": ["192.168.1.100/24"]
				},
				"capabilities": {
					"ips": true
				}
			}`
			deviceID := "0000:01:00.0"

			result, err := draTypes.AddDeviceIDToNetConf(originalConfig, deviceID)
			Expect(err).NotTo(HaveOccurred())

			// Parse result to verify deviceID was added and other fields preserved
			var config map[string]interface{}
			err = json.Unmarshal([]byte(result), &config)
			Expect(err).NotTo(HaveOccurred())
			Expect(config["deviceID"]).To(Equal(deviceID))
			Expect(config["type"]).To(Equal("sriov"))
			Expect(config["name"]).To(Equal("mynet"))

			// Check nested structures are preserved
			ipam, exists := config["ipam"].(map[string]interface{})
			Expect(exists).To(BeTrue())
			Expect(ipam["type"]).To(Equal("static"))

			capabilities, exists := config["capabilities"].(map[string]interface{})
			Expect(exists).To(BeTrue())
			Expect(capabilities["ips"]).To(BeTrue())
		})

		It("should return error for invalid JSON", func() {
			originalConfig := `invalid json`
			deviceID := "0000:01:00.0"

			_, err := draTypes.AddDeviceIDToNetConf(originalConfig, deviceID)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to unmarshal existing config"))
		})

		It("rejects a null network configuration", func() {
			_, err := draTypes.AddDeviceIDToNetConf("null", "0000:01:00.0")
			Expect(err).To(MatchError(ContainSubstring("must be a JSON object")))
		})

		It("should handle empty deviceID", func() {
			originalConfig := `{"type": "sriov", "name": "mynet"}`
			deviceID := ""

			result, err := draTypes.AddDeviceIDToNetConf(originalConfig, deviceID)
			Expect(err).NotTo(HaveOccurred())

			// Parse result to verify empty deviceID was added
			var config map[string]interface{}
			err = json.Unmarshal([]byte(result), &config)
			Expect(err).NotTo(HaveOccurred())
			Expect(config["deviceID"]).To(Equal(""))
		})
	})

	Context("Checkpoint operations", func() {
		var checkpoint *draTypes.Checkpoint

		BeforeEach(func() {
			checkpoint = draTypes.NewCheckpointForTest()
		})

		It("verifies the checksum and preserves the prepared claims", func() {
			podUID := types.UID("test-pod-uid")
			claimUID := types.UID("test-claim-uid")
			checkpoint.V1.PreparedClaimsByPodUID[podUID] = draTypes.PreparedDevicesByClaimID{claimUID: {}}

			data, err := draTypes.MarshalCheckpointForTest(checkpoint)
			Expect(err).NotTo(HaveOccurred())
			var loaded draTypes.Checkpoint
			Expect(json.Unmarshal(data, &loaded)).To(Succeed())
			Expect(loaded.VerifyChecksum()).To(Succeed())
			Expect(loaded.V1.PreparedClaimsByPodUID[podUID]).To(HaveKey(claimUID))
		})

		It("should detect corrupted checksum", func() {
			// Marshal with correct checksum
			data, err := draTypes.MarshalCheckpointForTest(checkpoint)
			Expect(err).NotTo(HaveOccurred())

			// Unmarshal
			corruptCheckpoint := &draTypes.Checkpoint{}
			err = json.Unmarshal(data, corruptCheckpoint)
			Expect(err).NotTo(HaveOccurred())

			// Corrupt the data by modifying it
			if corruptCheckpoint.V1.PreparedClaimsByPodUID == nil {
				corruptCheckpoint.V1.PreparedClaimsByPodUID = make(draTypes.PreparedClaimsByPodUID)
			}
			corruptCheckpoint.V1.PreparedClaimsByPodUID[types.UID("corrupt-data")] = make(draTypes.PreparedDevicesByClaimID)

			// Verify should fail
			err = corruptCheckpoint.VerifyChecksum()
			Expect(err).To(HaveOccurred())
		})

		It("should handle empty checkpoint marshal/unmarshal", func() {
			data, err := draTypes.MarshalCheckpointForTest(checkpoint)
			Expect(err).NotTo(HaveOccurred())

			newCheckpoint := &draTypes.Checkpoint{}
			err = json.Unmarshal(data, newCheckpoint)
			Expect(err).NotTo(HaveOccurred())

			err = newCheckpoint.VerifyChecksum()
			Expect(err).NotTo(HaveOccurred())

			// Verify empty state is preserved
			Expect(len(newCheckpoint.V1.PreparedClaimsByPodUID)).To(Equal(0))
		})

		It("loads a checkpoint written before ShareID existed", func() {
			// The format before ShareID: the same JSON without the key, checksummed
			// over that body. It must still load after an upgrade.
			podUID := types.UID("pod-1")
			claimUID := types.UID("claim-1")
			src := draTypes.NewCheckpointForTest()
			src.V1.PreparedClaimsByPodUID[podUID] = draTypes.PreparedDevicesByClaimID{
				claimUID: draTypes.PreparedDevices{{
					Device: drapbv1.Device{PoolName: "pool-a", DeviceName: "dev-a"},
					PodUID: string(podUID),
					IfName: "net1",
				}},
			}
			src.Checksum = 0
			body, err := json.Marshal(*src)
			Expect(err).NotTo(HaveOccurred())
			body = bytes.ReplaceAll(body, []byte(`,"ShareID":null`), nil)
			stored := bytes.Replace(body, []byte(`"checksum":0`),
				[]byte(fmt.Sprintf(`"checksum":%d`, uint64(checksum.New(body)))), 1)

			var loaded draTypes.Checkpoint
			Expect(json.Unmarshal(stored, &loaded)).To(Succeed())
			Expect(loaded.VerifyChecksum()).To(Succeed())

			device := loaded.V1.PreparedClaimsByPodUID[podUID][claimUID][0]
			Expect(device.ShareID).To(BeNil())
			Expect(device.PodUID).To(Equal("pod-1"))
			Expect(device.IfName).To(Equal("net1"))
		})
	})

	Context("Type definitions", func() {
		It("should define correct type aliases", func() {
			// Test that we can create instances of all type aliases
			allocatable := make(draTypes.AllocatableDevices)
			Expect(allocatable).NotTo(BeNil())

			var prepared draTypes.PreparedDevices
			Expect(prepared).To(BeEmpty())

			preparedByClaimID := make(draTypes.PreparedDevicesByClaimID)
			Expect(preparedByClaimID).NotTo(BeNil())

			preparedByPodUID := make(draTypes.PreparedClaimsByPodUID)
			Expect(preparedByPodUID).NotTo(BeNil())
		})
	})

	Context("PreparedDevice metadata conversion", func() {
		It("includes discovered attributes and interface metadata", func() {
			pciAddress := "0000:08:00.1"
			ifName := "vfnet0"
			prepared := &draTypes.PreparedDevice{
				Device: drapbv1.Device{
					RequestNames: []string{"request-a"},
					PoolName:     "pool-a",
					DeviceName:   "dev-a",
					CdiDeviceIds: []string{"cdi-a"},
				},
				IfName: ifName,
				DeviceAttributes: map[string]resourceapi.DeviceAttribute{
					consts.AttributePciAddress: {
						StringValue: &pciAddress,
					},
					consts.AttributeInterfaceName: {
						StringValue: &ifName,
					},
				},
			}

			device := prepared.ToKubeletPluginDevice()
			Expect(device.Metadata).NotTo(BeNil())
			Expect(device.Metadata.NetworkData).To(BeNil())
			Expect(device.Metadata.Attributes).To(HaveKey(consts.AttributePciAddress))
			Expect(device.Metadata.Attributes).To(HaveKey(consts.AttributeInterfaceName))
			Expect(*device.Metadata.Attributes[consts.AttributeInterfaceName].StringValue).To(Equal("vfnet0"))
		})

		It("reuses persisted network data when re-preparing", func() {
			stored := &resourceapi.NetworkDeviceData{
				InterfaceName: "net1",
				IPs:           []string{"10.10.0.10/24"},
			}
			prepared := &draTypes.PreparedDevice{
				Device: drapbv1.Device{
					RequestNames: []string{"request-a"},
					PoolName:     "pool-a",
					DeviceName:   "dev-a",
					CdiDeviceIds: []string{"cdi-a"},
				},
				NetworkDeviceData: stored,
			}

			device := prepared.ToKubeletPluginDevice()
			Expect(device.Metadata).NotTo(BeNil())
			Expect(device.Metadata.NetworkData).To(Equal(stored))
		})
	})

	Context("PreparedDevice status", func() {
		It("derives the allocated device status from the device, share and config", func() {
			shareID := "share-7"
			prepared := &draTypes.PreparedDevice{
				Device: drapbv1.Device{
					PoolName:   "pool-a",
					DeviceName: "dev-a",
				},
				ShareID: &shareID,
				Config:  &configapi.VfConfig{NetAttachDefName: "test-net"},
			}

			status, err := prepared.AllocatedDeviceStatus()
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Device).To(Equal("dev-a"))
			Expect(status.Pool).To(Equal("pool-a"))
			Expect(status.Driver).To(Equal(consts.DriverName))
			Expect(status.ShareID).NotTo(BeNil())
			Expect(*status.ShareID).To(Equal("share-7"))
			Expect(status.Data).NotTo(BeNil())
			Expect(string(status.Data.Raw)).To(ContainSubstring(`"netAttachDefName":"test-net"`))
		})

		It("leaves the share nil when the device is allocated once", func() {
			prepared := &draTypes.PreparedDevice{
				Device: drapbv1.Device{PoolName: "pool-a", DeviceName: "dev-a"},
				Config: &configapi.VfConfig{},
			}

			status, err := prepared.AllocatedDeviceStatus()
			Expect(err).NotTo(HaveOccurred())
			Expect(status.ShareID).To(BeNil())
			Expect(status.Data).NotTo(BeNil())
		})
	})
})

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

	Context("RemoveOwnedVFAttributesFromNetConf", func() {
		It("removes only attributes owned by DRA", func() {
			vlan := 100
			qos := 3
			proto := configapi.VlanProto8021q
			spoofChk := true
			originalConfig := `{
				"type": "sriov",
				"vlan": 200,
				"vlanQoS": 4,
				"vlanProto": "802.1ad",
				"spoofchk": "off",
				"trust": "on",
				"min_tx_rate": 10,
				"max_tx_rate": 100,
				"link_state": "disable",
				"ipam": {"type": "host-local"}
			}`

			result, err := draTypes.RemoveOwnedVFAttributesFromNetConf(originalConfig, &configapi.VFLinkConfig{
				VLAN:      &vlan,
				Qos:       &qos,
				VlanProto: &proto,
				SpoofChk:  &spoofChk,
			})
			Expect(err).NotTo(HaveOccurred())

			var config map[string]interface{}
			Expect(json.Unmarshal([]byte(result), &config)).To(Succeed())
			Expect(config).NotTo(HaveKey("vlan"))
			Expect(config).NotTo(HaveKey("vlanQoS"))
			Expect(config).NotTo(HaveKey("vlanProto"))
			Expect(config).NotTo(HaveKey("spoofchk"))
			Expect(config).To(HaveKeyWithValue("trust", "on"))
			Expect(config).To(HaveKeyWithValue("min_tx_rate", BeNumerically("==", 10)))
			Expect(config).To(HaveKeyWithValue("max_tx_rate", BeNumerically("==", 100)))
			Expect(config).To(HaveKeyWithValue("link_state", "disable"))
			Expect(config["ipam"]).To(Equal(map[string]interface{}{"type": "host-local"}))
		})

		It("removes owned fields from sriov plugins in a conflist", func() {
			trust := true
			originalConfig := `{
				"cniVersion": "1.0.0",
				"plugins": [
					{"type": "bridge", "vlan": 200},
					{"type": "sriov", "vlan": 200, "trust": "off"}
				]
			}`

			result, err := draTypes.RemoveOwnedVFAttributesFromNetConf(originalConfig, &configapi.VFLinkConfig{
				Trust: &trust,
			})
			Expect(err).NotTo(HaveOccurred())

			var config map[string]interface{}
			Expect(json.Unmarshal([]byte(result), &config)).To(Succeed())
			plugins := config["plugins"].([]interface{})
			Expect(plugins[0]).To(Equal(map[string]interface{}{"type": "bridge", "vlan": float64(200)}))
			Expect(plugins[1]).To(Equal(map[string]interface{}{"type": "sriov", "vlan": float64(200)}))
		})

		It("leaves attributes on a non-sriov root plugin", func() {
			vlan := 100
			originalConfig := `{"type":"bridge","vlan":200,"name":"test-net"}`

			result, err := draTypes.RemoveOwnedVFAttributesFromNetConf(originalConfig, &configapi.VFLinkConfig{
				VLAN: &vlan,
			})
			Expect(err).NotTo(HaveOccurred())

			var config map[string]interface{}
			Expect(json.Unmarshal([]byte(result), &config)).To(Succeed())
			Expect(config).To(HaveKeyWithValue("type", "bridge"))
			Expect(config).To(HaveKeyWithValue("vlan", BeNumerically("==", 200)))
		})
	})

	Context("Checkpoint operations", func() {
		var checkpoint *draTypes.Checkpoint

		BeforeEach(func() {
			checkpoint = draTypes.NewCheckpoint()
		})

		It("should create new checkpoint with correct structure", func() {
			Expect(checkpoint).NotTo(BeNil())
			Expect(uint64(checkpoint.Checksum)).To(Equal(uint64(0)))
			Expect(checkpoint.V1).NotTo(BeNil())
			Expect(checkpoint.V1.PreparedClaimsByPodUID).NotTo(BeNil())
			Expect(len(checkpoint.V1.PreparedClaimsByPodUID)).To(Equal(0))
		})

		It("should marshal and unmarshal checkpoint correctly", func() {
			// Add some test data
			podUID := types.UID("test-pod-uid")
			claimUID := types.UID("test-claim-uid")

			checkpoint.V1.PreparedClaimsByPodUID[podUID] = make(draTypes.PreparedDevicesByClaimID)
			checkpoint.V1.PreparedClaimsByPodUID[podUID][claimUID] = draTypes.PreparedDevices{}

			// Marshal
			data, err := checkpoint.MarshalCheckpoint()
			Expect(err).NotTo(HaveOccurred())
			Expect(len(data)).To(BeNumerically(">", 0))

			// Unmarshal to new checkpoint
			newCheckpoint := draTypes.NewCheckpoint()
			err = newCheckpoint.UnmarshalCheckpoint(data)
			Expect(err).NotTo(HaveOccurred())

			// Verify data is preserved
			Expect(newCheckpoint.V1.PreparedClaimsByPodUID).To(HaveKey(podUID))
			Expect(newCheckpoint.V1.PreparedClaimsByPodUID[podUID]).To(HaveKey(claimUID))
		})

		It("should verify checksum correctly", func() {
			// Add some test data
			podUID := types.UID("test-pod-uid")
			claimUID := types.UID("test-claim-uid")

			checkpoint.V1.PreparedClaimsByPodUID[podUID] = make(draTypes.PreparedDevicesByClaimID)
			checkpoint.V1.PreparedClaimsByPodUID[podUID][claimUID] = draTypes.PreparedDevices{}

			// Marshal to calculate checksum
			data, err := checkpoint.MarshalCheckpoint()
			Expect(err).NotTo(HaveOccurred())

			// Unmarshal and verify checksum
			verifyCheckpoint := &draTypes.Checkpoint{}
			err = verifyCheckpoint.UnmarshalCheckpoint(data)
			Expect(err).NotTo(HaveOccurred())

			err = verifyCheckpoint.VerifyChecksum()
			Expect(err).NotTo(HaveOccurred())
		})

		It("should detect corrupted checksum", func() {
			// Marshal with correct checksum
			data, err := checkpoint.MarshalCheckpoint()
			Expect(err).NotTo(HaveOccurred())

			// Unmarshal
			corruptCheckpoint := &draTypes.Checkpoint{}
			err = corruptCheckpoint.UnmarshalCheckpoint(data)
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
			data, err := checkpoint.MarshalCheckpoint()
			Expect(err).NotTo(HaveOccurred())

			newCheckpoint := &draTypes.Checkpoint{}
			err = newCheckpoint.UnmarshalCheckpoint(data)
			Expect(err).NotTo(HaveOccurred())

			err = newCheckpoint.VerifyChecksum()
			Expect(err).NotTo(HaveOccurred())

			// Verify empty state is preserved
			Expect(len(newCheckpoint.V1.PreparedClaimsByPodUID)).To(Equal(0))
		})

		It("should handle invalid JSON in unmarshal", func() {
			invalidJSON := []byte("invalid json")

			err := checkpoint.UnmarshalCheckpoint(invalidJSON)
			Expect(err).To(HaveOccurred())
		})

		It("loads a checkpoint written before ShareID existed", func() {
			// The format before ShareID: the same JSON without the key, checksummed
			// over that body. It must still load after an upgrade.
			podUID := types.UID("pod-1")
			claimUID := types.UID("claim-1")
			src := draTypes.NewCheckpoint()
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

			loaded := draTypes.NewCheckpoint()
			Expect(loaded.UnmarshalCheckpoint(stored)).To(Succeed())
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

			var networkDataList draTypes.NetworkDataChanStructList
			Expect(networkDataList).To(BeEmpty())
		})

		It("should allow proper usage of NetworkDataChanStruct", func() {
			networkData := &draTypes.NetworkDataChanStruct{
				PreparedDevice:    nil, // Would be actual PreparedDevice in real usage
				NetworkDeviceData: nil, // Would be actual NetworkDeviceData in real usage
			}
			Expect(networkData).NotTo(BeNil())

			// Test that it can be added to the list
			var networkDataList draTypes.NetworkDataChanStructList
			networkDataList = append(networkDataList, networkData)
			Expect(len(networkDataList)).To(Equal(1))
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

			device := prepared.ToKubeletPluginDevice(nil)
			Expect(device.Metadata).NotTo(BeNil())
			Expect(device.Metadata.NetworkData).To(BeNil())
			Expect(device.Metadata.Attributes).To(HaveKey(consts.AttributePciAddress))
			Expect(device.Metadata.Attributes).To(HaveKey(consts.AttributeInterfaceName))
			Expect(*device.Metadata.Attributes[consts.AttributeInterfaceName].StringValue).To(Equal("vfnet0"))
		})

		It("preserves network data when provided", func() {
			prepared := &draTypes.PreparedDevice{
				Device: drapbv1.Device{
					RequestNames: []string{"request-a"},
					PoolName:     "pool-a",
					DeviceName:   "dev-a",
					CdiDeviceIds: []string{"cdi-a"},
				},
			}
			networkData := &resourceapi.NetworkDeviceData{
				InterfaceName: "net1",
				IPs:           []string{"10.10.0.10/24"},
			}

			device := prepared.ToKubeletPluginDevice(networkData)
			Expect(device.Metadata).NotTo(BeNil())
			Expect(device.Metadata.NetworkData).To(Equal(networkData))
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

			device := prepared.ToKubeletPluginDevice(nil)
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

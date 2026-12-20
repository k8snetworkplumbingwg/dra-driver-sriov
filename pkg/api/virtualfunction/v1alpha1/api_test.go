/*
 * Copyright 2023 The Kubernetes Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package v1alpha1

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
)

var _ = Describe("VfConfig", func() {
	Describe("DefaultVfConfig", func() {
		It("should return a valid default config", func() {
			config := DefaultVfConfig()
			Expect(config).NotTo(BeNil())
		})

		It("should set correct TypeMeta", func() {
			config := DefaultVfConfig()
			Expect(config.APIVersion).To(Equal(consts.GroupName + "/" + Version))
			Expect(config.Kind).To(Equal(VfConfigKind))
		})

		It("should have empty string defaults for all fields", func() {
			config := DefaultVfConfig()
			Expect(config.Driver).To(Equal(""))
			Expect(config.IfName).To(Equal(""))
			Expect(config.NetAttachDefName).To(Equal(""))
		})

		It("should have AddVhostMount set to false by default", func() {
			config := DefaultVfConfig()
			Expect(config.AddVhostMount).To(BeFalse())
		})
	})

	Describe("Validate", func() {
		Context("Success Cases", func() {
			It("should validate config with all required fields", func() {
				config := &VfConfig{
					Driver:                "vfio-pci",
					NetAttachDefName:      "test-network",
					NetAttachDefNamespace: "admin",
				}
				err := config.Validate(string(consts.ConfigurationModeStandalone))
				Expect(err).NotTo(HaveOccurred())
			})

			It("should validate config with additional optional fields", func() {
				config := &VfConfig{
					Driver:                "netdevice",
					NetAttachDefName:      "test-network",
					IfName:                "eth0",
					AddVhostMount:         true,
					NetAttachDefNamespace: "default",
				}
				err := config.Validate(string(consts.ConfigurationModeStandalone))
				Expect(err).NotTo(HaveOccurred())
			})

			It("should allow VFIO without CNI configuration", func() {
				config := &VfConfig{
					Driver: "vfio-pci",
				}
				err := config.Validate(string(consts.ConfigurationModeStandalone))
				Expect(err).NotTo(HaveOccurred())
			})
		})

		It("should allow an empty driver to leave binding unchanged", func() {
			config := &VfConfig{
				NetAttachDefName:      "test-network",
				NetAttachDefNamespace: "admin",
			}
			Expect(config.Validate(string(consts.ConfigurationModeStandalone))).To(Succeed())
		})

		Context("Error Cases", func() {
			It("should return error when a standalone NAD namespace is missing", func() {
				config := &VfConfig{
					Driver:           "",
					NetAttachDefName: "test-network",
				}
				err := config.Validate(string(consts.ConfigurationModeStandalone))
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(Equal("standalone attachment requires netAttachDefName and netAttachDefNamespace"))
			})

			It("should return error when a NAD namespace has no name", func() {
				config := &VfConfig{
					Driver:                "vfio-pci",
					NetAttachDefNamespace: "admin",
				}
				err := config.Validate(string(consts.ConfigurationModeStandalone))
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(Equal("netAttachDefNamespace requires netAttachDefName"))
			})

			It("should return error when a standalone kernel attachment has no NAD", func() {
				config := &VfConfig{
					Driver:           "",
					NetAttachDefName: "",
				}
				err := config.Validate(string(consts.ConfigurationModeStandalone))
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(Equal("standalone attachment requires netAttachDefName and netAttachDefNamespace"))
			})

			It("should validate default configuration according to the networking mode", func() {
				config := DefaultVfConfig()
				err := config.Validate(string(consts.ConfigurationModeStandalone))
				Expect(err).To(HaveOccurred())
				Expect(config.Validate(string(consts.ConfigurationModeMultus))).To(Succeed())
			})
		})
	})

	Describe("Override", func() {
		Context("Override All Fields", func() {
			It("should override all fields when other has all fields set", func() {
				base := &VfConfig{
					Driver:           "vfio-pci",
					IfName:           "eth0",
					NetAttachDefName: "net1",
				}
				other := &VfConfig{
					Driver:           "netdevice",
					IfName:           "eth1",
					NetAttachDefName: "net2",
				}

				base.Override(other)

				Expect(base.Driver).To(Equal("netdevice"))
				Expect(base.IfName).To(Equal("eth1"))
				Expect(base.NetAttachDefName).To(Equal("net2"))
			})
		})

		Context("Partial Override", func() {
			It("should override only Driver when other only has Driver set", func() {
				base := &VfConfig{
					Driver:           "vfio-pci",
					IfName:           "eth0",
					NetAttachDefName: "net1",
				}
				other := &VfConfig{
					Driver: "netdevice",
				}

				base.Override(other)

				Expect(base.Driver).To(Equal("netdevice"))
				Expect(base.IfName).To(Equal("eth0"))
				Expect(base.NetAttachDefName).To(Equal("net1"))
			})

			It("should override only IfName when other only has IfName set", func() {
				base := &VfConfig{
					Driver:           "vfio-pci",
					IfName:           "eth0",
					NetAttachDefName: "net1",
				}
				other := &VfConfig{
					IfName: "eth1",
				}

				base.Override(other)

				Expect(base.Driver).To(Equal("vfio-pci"))
				Expect(base.IfName).To(Equal("eth1"))
				Expect(base.NetAttachDefName).To(Equal("net1"))
			})

			It("should override only NetAttachDefName when other only has NetAttachDefName set", func() {
				base := &VfConfig{
					Driver:           "vfio-pci",
					IfName:           "eth0",
					NetAttachDefName: "net1",
				}
				other := &VfConfig{
					NetAttachDefName: "net2",
				}

				base.Override(other)

				Expect(base.Driver).To(Equal("vfio-pci"))
				Expect(base.IfName).To(Equal("eth0"))
				Expect(base.NetAttachDefName).To(Equal("net2"))
			})

			It("should override multiple fields but not all", func() {
				base := &VfConfig{
					Driver:           "vfio-pci",
					IfName:           "eth0",
					NetAttachDefName: "net1",
				}
				other := &VfConfig{
					Driver:           "netdevice",
					NetAttachDefName: "net2",
				}

				base.Override(other)

				Expect(base.Driver).To(Equal("netdevice"))
				Expect(base.IfName).To(Equal("eth0"))
				Expect(base.NetAttachDefName).To(Equal("net2"))
			})
		})

		Context("Empty String Behavior", func() {
			It("should not override when other has empty strings", func() {
				base := &VfConfig{
					Driver:           "vfio-pci",
					IfName:           "eth0",
					NetAttachDefName: "net1",
				}
				other := &VfConfig{
					Driver:           "",
					IfName:           "",
					NetAttachDefName: "",
				}

				base.Override(other)

				Expect(base.Driver).To(Equal("vfio-pci"))
				Expect(base.IfName).To(Equal("eth0"))
				Expect(base.NetAttachDefName).To(Equal("net1"))
			})

			It("should preserve base empty values when other is also empty", func() {
				base := &VfConfig{
					Driver:           "",
					IfName:           "",
					NetAttachDefName: "",
				}
				other := &VfConfig{
					Driver:           "",
					IfName:           "",
					NetAttachDefName: "",
				}

				base.Override(other)

				Expect(base.Driver).To(Equal(""))
				Expect(base.IfName).To(Equal(""))
				Expect(base.NetAttachDefName).To(Equal(""))
			})

			It("should override empty base with non-empty other", func() {
				base := &VfConfig{
					Driver:           "",
					IfName:           "",
					NetAttachDefName: "",
				}
				other := &VfConfig{
					Driver:           "vfio-pci",
					IfName:           "eth0",
					NetAttachDefName: "net1",
				}

				base.Override(other)

				Expect(base.Driver).To(Equal("vfio-pci"))
				Expect(base.IfName).To(Equal("eth0"))
				Expect(base.NetAttachDefName).To(Equal("net1"))
			})
		})

		Context("Multiple Overrides", func() {
			It("should correctly handle sequential overrides", func() {
				base := DefaultVfConfig()

				override1 := &VfConfig{
					Driver: "vfio-pci",
				}
				base.Override(override1)
				Expect(base.Driver).To(Equal("vfio-pci"))

				override2 := &VfConfig{
					NetAttachDefName: "net1",
				}
				base.Override(override2)
				Expect(base.Driver).To(Equal("vfio-pci"))
				Expect(base.NetAttachDefName).To(Equal("net1"))

				override3 := &VfConfig{
					IfName: "eth0",
					Driver: "netdevice",
				}
				base.Override(override3)
				Expect(base.Driver).To(Equal("netdevice"))
				Expect(base.NetAttachDefName).To(Equal("net1"))
				Expect(base.IfName).To(Equal("eth0"))
			})
		})

		Context("Fields Not Affected by Override", func() {
			It("should not affect TypeMeta fields", func() {
				base := &VfConfig{
					TypeMeta: metav1.TypeMeta{
						APIVersion: "original/v1",
						Kind:       "OriginalKind",
					},
					Driver:           "vfio-pci",
					NetAttachDefName: "net1",
				}
				other := &VfConfig{
					TypeMeta: metav1.TypeMeta{
						APIVersion: "other/v1",
						Kind:       "OtherKind",
					},
					Driver:           "netdevice",
					NetAttachDefName: "net2",
				}

				base.Override(other)

				// TypeMeta should remain unchanged
				Expect(base.APIVersion).To(Equal("original/v1"))
				Expect(base.Kind).To(Equal("OriginalKind"))
				// But regular fields should be overridden
				Expect(base.Driver).To(Equal("netdevice"))
				Expect(base.NetAttachDefName).To(Equal("net2"))
			})

			It("preserves an enabled AddVhostMount", func() {
				base := &VfConfig{
					Driver:           "vfio-pci",
					NetAttachDefName: "net1",
					AddVhostMount:    true,
				}
				other := &VfConfig{
					Driver:           "netdevice",
					NetAttachDefName: "net2",
					AddVhostMount:    false,
				}

				base.Override(other)

				Expect(base.AddVhostMount).To(BeTrue())
				Expect(base.Driver).To(Equal("netdevice"))
			})

			It("applies AddVhostMount to the default config", func() {
				base := DefaultVfConfig()
				base.Override(&VfConfig{AddVhostMount: true})
				Expect(base.AddVhostMount).To(BeTrue())
			})

			It("should replace the NAD name and namespace together", func() {
				base := &VfConfig{
					Driver:                "vfio-pci",
					NetAttachDefName:      "net1",
					NetAttachDefNamespace: "default",
				}
				other := &VfConfig{
					Driver:                "netdevice",
					NetAttachDefName:      "net2",
					NetAttachDefNamespace: "other-namespace",
				}

				base.Override(other)

				Expect(base.NetAttachDefNamespace).To(Equal("other-namespace"))
				Expect(base.Driver).To(Equal("netdevice"))
				base.Override(&VfConfig{NetAttachDefName: "pod-local"})
				Expect(base.NetAttachDefNamespace).To(BeEmpty())
			})
		})
	})

	Describe("Normalize", func() {
		It("should not panic when called", func() {
			config := &VfConfig{
				Driver:           "vfio-pci",
				NetAttachDefName: "test-net",
			}
			Expect(func() { config.Normalize() }).NotTo(Panic())
		})

		It("should not modify config fields", func() {
			config := &VfConfig{
				Driver:           "vfio-pci",
				IfName:           "eth0",
				NetAttachDefName: "test-net",
			}
			config.Normalize()

			Expect(config.Driver).To(Equal("vfio-pci"))
			Expect(config.IfName).To(Equal("eth0"))
			Expect(config.NetAttachDefName).To(Equal("test-net"))
		})

		It("should work with default config", func() {
			config := DefaultVfConfig()
			Expect(func() { config.Normalize() }).NotTo(Panic())
		})
	})
})

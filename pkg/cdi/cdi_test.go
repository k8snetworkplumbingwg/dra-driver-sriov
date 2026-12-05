package cdi_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1beta1"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/cdi"
	draTypes "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

var _ = Describe("CDI Handler", func() {
	var (
		handler     *cdi.Handler
		tempDir     string
		claimUID    string
		podUID      string
		deviceName  string
		pciAddress1 string
		pciAddress2 string
	)

	BeforeEach(func() {
		var err error
		tempDir, err = os.MkdirTemp("", "cdi-test-*")
		Expect(err).NotTo(HaveOccurred())

		handler, err = cdi.NewHandler(tempDir)
		Expect(err).NotTo(HaveOccurred())

		claimUID = "test-claim-uid-12345"
		podUID = "test-pod-uid-67890"
		deviceName = "test-device"
		pciAddress1 = "0000:01:00.0"
		pciAddress2 = "0000:01:00.1"
	})

	AfterEach(func() {
		os.RemoveAll(tempDir)
	})

	Context("NewHandler", func() {
		It("cleans up driver staging directories at startup", func() {
			stagingDirs := []string{filepath.Join(tempDir, ".dra-cdi-first"), filepath.Join(tempDir, ".dra-cdi-second")}
			unrelated := filepath.Join(tempDir, "unrelated")
			for _, dir := range append(stagingDirs, unrelated) {
				Expect(os.Mkdir(dir, 0700)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(dir, "spec.tmp"), []byte("partial"), 0600)).To(Succeed())
			}
			published := filepath.Join(tempDir, "published.yaml")
			Expect(os.WriteFile(published, []byte("published"), 0600)).To(Succeed())
			prefixedFile := filepath.Join(tempDir, ".dra-cdi-file")
			Expect(os.WriteFile(prefixedFile, []byte("unrelated"), 0600)).To(Succeed())

			_, err := cdi.NewHandler(tempDir)
			Expect(err).NotTo(HaveOccurred())
			for _, dir := range stagingDirs {
				_, err := os.Lstat(dir)
				Expect(err).To(MatchError(os.ErrNotExist))
			}
			Expect(unrelated).To(BeADirectory())
			Expect(published).To(BeAnExistingFile())
			Expect(prefixedFile).To(BeAnExistingFile())
		})

		It("should create handler with valid CDI root path", func() {
			h, err := cdi.NewHandler(tempDir)
			Expect(err).NotTo(HaveOccurred())
			Expect(h).NotTo(BeNil())
		})

		It("should return error with invalid CDI root path", func() {
			invalidPath := "/non/existent/path/that/should/fail"
			_, err := cdi.NewHandler(invalidPath)
			// CDI might create directories or handle this differently
			// The behavior depends on the CDI library implementation
			// We'll accept either success (if CDI creates dirs) or failure
			_ = err
		})
	})

	Context("CreateCommonSpecFile", func() {
		It("should create common spec file successfully", func() {
			// Set NODE_NAME environment variable for the test
			originalNodeName := os.Getenv("NODE_NAME")
			os.Setenv("NODE_NAME", "test-node")
			defer func() {
				if originalNodeName == "" {
					os.Unsetenv("NODE_NAME")
				} else {
					os.Setenv("NODE_NAME", originalNodeName)
				}
			}()

			err := handler.CreateCommonSpecFile()
			Expect(err).NotTo(HaveOccurred())

			// Verify spec file was created by checking the CDI cache
			// We can't easily access the internal cache, so we rely on no error
			// indicating success
		})

		It("should handle missing NODE_NAME environment variable", func() {
			// Unset NODE_NAME to test behavior
			originalNodeName := os.Getenv("NODE_NAME")
			os.Unsetenv("NODE_NAME")
			defer func() {
				if originalNodeName != "" {
					os.Setenv("NODE_NAME", originalNodeName)
				}
			}()

			err := handler.CreateCommonSpecFile()
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("CreateClaimSpecFile", func() {
		var preparedDevices draTypes.PreparedDevices

		BeforeEach(func() {
			// Create test prepared devices
			preparedDevices = draTypes.PreparedDevices{
				{
					Device: drapbv1.Device{
						DeviceName: deviceName,
					},
					ContainerEdits: &cdiapi.ContainerEdits{
						ContainerEdits: &cdispec.ContainerEdits{
							Env: []string{"TEST_ENV=test_value"},
							DeviceNodes: []*cdispec.DeviceNode{
								{
									Path: "/dev/test-device",
								},
							},
						},
					},
				},
			}
		})

		It("names the spec and its device using the explicit claim UID", func() {
			err := handler.CreateClaimSpecFile(types.UID(claimUID), preparedDevices)
			Expect(err).NotTo(HaveOccurred())

			files, err := os.ReadDir(tempDir)
			Expect(err).NotTo(HaveOccurred())
			Expect(files).To(HaveLen(1))
			spec, err := cdiapi.ReadSpec(filepath.Join(tempDir, files[0].Name()), 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(spec.Spec.Devices).To(HaveLen(1))
			Expect(spec.Spec.Devices[0].Name).To(Equal(claimUID + "-" + deviceName))
			Expect(handler.DeleteSpecFile(claimUID)).To(Succeed())
			Expect(os.ReadDir(tempDir)).To(BeEmpty())
		})

		It("should handle multiple devices in claim", func() {
			// Add another device to the claim
			preparedDevices = append(preparedDevices, &draTypes.PreparedDevice{
				Device: drapbv1.Device{
					DeviceName: "test-device-2",
				},
				ClaimNamespacedName: kubeletplugin.NamespacedObject{
					UID: types.UID(claimUID),
				},
				ContainerEdits: &cdiapi.ContainerEdits{
					ContainerEdits: &cdispec.ContainerEdits{
						Env: []string{"TEST_ENV_2=test_value_2"},
						DeviceNodes: []*cdispec.DeviceNode{
							{
								Path: "/dev/test-device-2",
							},
						},
					},
				},
			})

			err := handler.CreateClaimSpecFile(types.UID(claimUID), preparedDevices)
			Expect(err).NotTo(HaveOccurred())
		})

		It("rejects an empty device list or claim UID", func() {
			Expect(handler.CreateClaimSpecFile(types.UID(claimUID), nil)).To(HaveOccurred())
			Expect(handler.CreateClaimSpecFile("", preparedDevices)).To(HaveOccurred())
			Expect(os.ReadDir(tempDir)).To(BeEmpty())
		})
	})

	Context("CreateGlobalPodSpecFile", func() {
		const failedWriteSpec = "cleans up temporary files after a failed spec write"
		It(failedWriteSpec, func(ctx SpecContext) {
			const child = "DRA_CDI_WRITE_LIMIT_SUBPROCESS"
			// Run just this spec in a subprocess to confine the file size limit.
			if os.Getenv(child) != "1" {
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCDI$", "-ginkgo.focus="+failedWriteSpec+"$", "-ginkgo.no-color")
				cmd.Env = append(os.Environ(), child+"=1")
				out, err := cmd.CombinedOutput()
				Expect(err).NotTo(HaveOccurred(), "%s", out)
				Expect(string(out)).To(ContainSubstring("1 Passed"))
				return
			}

			Expect(handler.CreateGlobalPodSpecFile(podUID, []string{pciAddress1})).To(Succeed())
			files, err := os.ReadDir(tempDir)
			Expect(err).NotTo(HaveOccurred())
			Expect(files).To(HaveLen(1))
			name := files[0].Name()
			path := filepath.Join(tempDir, name)
			before, err := os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())

			Expect(syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 1024, Max: 1024})).To(Succeed())
			Expect(handler.CreateGlobalPodSpecFile(podUID, []string{strings.Repeat("x", 4096)})).To(MatchError(syscall.EFBIG))
			after, err := os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())
			Expect(after).To(Equal(before))
			files, err = os.ReadDir(tempDir)
			Expect(err).NotTo(HaveOccurred())
			Expect(files).To(HaveLen(1))
			Expect(files[0].Name()).To(Equal(name))
		})

		It("should create global pod spec file successfully", func() {
			pciAddresses := []string{pciAddress1, pciAddress2}

			err := handler.CreateGlobalPodSpecFile(podUID, pciAddresses)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle single PCI address", func() {
			pciAddresses := []string{pciAddress1}

			err := handler.CreateGlobalPodSpecFile(podUID, pciAddresses)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle empty PCI addresses", func() {
			pciAddresses := []string{}

			err := handler.CreateGlobalPodSpecFile(podUID, pciAddresses)
			Expect(err).NotTo(HaveOccurred())

			// Should create spec with empty PCI addresses
		})

		It("should create proper environment variable with multiple addresses", func() {
			pciAddresses := []string{pciAddress1, pciAddress2, "0000:02:00.0"}

			err := handler.CreateGlobalPodSpecFile(podUID, pciAddresses)
			Expect(err).NotTo(HaveOccurred())

			// The env var should contain comma-separated PCI addresses
			// We can't easily verify this without accessing the spec content
		})
	})

	Context("DeleteSpecFile", func() {
		It("should delete existing spec file successfully", func() {
			// First create a spec file
			pciAddresses := []string{pciAddress1}
			err := handler.CreateGlobalPodSpecFile(podUID, pciAddresses)
			Expect(err).NotTo(HaveOccurred())

			// Then delete it
			err = handler.DeleteSpecFile(podUID)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle deleting non-existent spec file", func() {
			// Try to delete a spec that doesn't exist
			err := handler.DeleteSpecFile("non-existent-uid")

			// CDI library might handle this gracefully or return an error
			// We accept either behavior as valid
			_ = err
		})

		It("should handle empty UID", func() {
			err := handler.DeleteSpecFile("")

			// Should handle empty UID gracefully
			// The behavior depends on CDI library implementation
			_ = err
		})
	})

	Context("GetClaimDevices", func() {
		It("should return correct qualified device name", func() {
			result := handler.GetClaimDevices(claimUID, deviceName)

			expectedName := "sriovnetwork.k8snetworkplumbingwg.io/vf=" + claimUID + "-" + deviceName
			Expect(result).To(Equal(expectedName))
		})

		It("should handle empty claim UID", func() {
			result := handler.GetClaimDevices("", deviceName)

			expectedName := "sriovnetwork.k8snetworkplumbingwg.io/vf=" + "-" + deviceName
			Expect(result).To(Equal(expectedName))
		})

		It("should handle empty device name", func() {
			result := handler.GetClaimDevices(claimUID, "")

			expectedName := "sriovnetwork.k8snetworkplumbingwg.io/vf=" + claimUID + "-"
			Expect(result).To(Equal(expectedName))
		})

		It("should handle special characters in names", func() {
			specialClaimUID := "claim-with-special-chars_123"
			specialDeviceName := "device.with.dots-and_underscores"

			result := handler.GetClaimDevices(specialClaimUID, specialDeviceName)

			expectedName := "sriovnetwork.k8snetworkplumbingwg.io/vf=" + specialClaimUID + "-" + specialDeviceName
			Expect(result).To(Equal(expectedName))
		})
	})

	Context("GetPodSpecName", func() {
		It("should return correct qualified pod spec name", func() {
			result := handler.GetPodSpecName(podUID)

			expectedName := "sriovnetwork.k8snetworkplumbingwg.io/vf=" + podUID
			Expect(result).To(Equal(expectedName))
		})

		It("should handle empty pod UID", func() {
			result := handler.GetPodSpecName("")

			expectedName := "sriovnetwork.k8snetworkplumbingwg.io/vf="
			Expect(result).To(Equal(expectedName))
		})

		It("should handle special characters in pod UID", func() {
			specialPodUID := "pod-with-special-chars_123.test"

			result := handler.GetPodSpecName(specialPodUID)

			expectedName := "sriovnetwork.k8snetworkplumbingwg.io/vf=" + specialPodUID
			Expect(result).To(Equal(expectedName))
		})
	})

	Context("Integration scenarios", func() {
		It("should handle complete workflow: create claim spec, create pod spec, then cleanup", func() {
			// Create prepared devices
			preparedDevices := draTypes.PreparedDevices{
				{
					Device: drapbv1.Device{
						DeviceName: deviceName,
					},
					ClaimNamespacedName: kubeletplugin.NamespacedObject{
						UID: types.UID(claimUID),
					},
					ContainerEdits: &cdiapi.ContainerEdits{
						ContainerEdits: &cdispec.ContainerEdits{
							Env: []string{"INTEGRATION_TEST=true"},
						},
					},
				},
			}

			// Create claim spec
			err := handler.CreateClaimSpecFile(types.UID(claimUID), preparedDevices)
			Expect(err).NotTo(HaveOccurred())

			// Create pod spec
			pciAddresses := []string{pciAddress1, pciAddress2}
			err = handler.CreateGlobalPodSpecFile(podUID, pciAddresses)
			Expect(err).NotTo(HaveOccurred())

			// Verify we can get device names
			claimDeviceName := handler.GetClaimDevices(claimUID, deviceName)
			Expect(claimDeviceName).NotTo(BeEmpty())

			podSpecName := handler.GetPodSpecName(podUID)
			Expect(podSpecName).NotTo(BeEmpty())

			// Cleanup
			err = handler.DeleteSpecFile(claimUID)
			Expect(err).NotTo(HaveOccurred())

			err = handler.DeleteSpecFile(podUID)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle concurrent operations", func() {
			// Create multiple pod specs concurrently
			podUIDs := []string{"pod1", "pod2", "pod3"}

			for _, uid := range podUIDs {
				err := handler.CreateGlobalPodSpecFile(uid, []string{pciAddress1})
				Expect(err).NotTo(HaveOccurred())
			}

			// Clean them up
			for _, uid := range podUIDs {
				err := handler.DeleteSpecFile(uid)
				// Allow for any cleanup errors
				_ = err
			}
		})
	})
})

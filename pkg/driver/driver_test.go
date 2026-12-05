package driver

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	metadatav1alpha1 "k8s.io/dynamic-resource-allocation/api/metadata/v1alpha1"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/preparedstate"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

var _ = Describe("Driver", func() {
	Context("PrepareResourceClaims orchestrator", func() {
		var d *Driver
		BeforeEach(func() {
			node, err := preparedstate.OpenNodeState(GinkgoT().TempDir(), preparedstate.Migration{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(node.Close)
			d = &Driver{store: node.Store}
		})

		It("returns immediately with empty input", func() {
			result, err := d.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{})
			Expect(err).ToNot(HaveOccurred())
			Expect(result).To(BeEmpty())
		})

		It("reports a per-claim error for a missing allocation", func() {
			claim := &resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "rc1", UID: k8stypes.UID("rc-uid")}}
			claim.Status.ReservedFor = []resourceapi.ResourceClaimConsumerReference{{Resource: "pods", UID: k8stypes.UID("pod-uid")}}

			results, err := d.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{claim})
			Expect(err).NotTo(HaveOccurred())
			Expect(results[claim.UID].Err).To(MatchError(ContainSubstring("allocated claim")))
		})

		It("rejects a claim without a Pod reservation", func() {
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "rc1",
					UID:       k8stypes.UID("rc-uid"),
				},
			}

			results, err := d.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{claim})
			Expect(err).To(MatchError(ContainSubstring("claim default/rc1/rc-uid has no reservations")))
			Expect(err).To(MatchError(results[claim.UID].Err))
		})

		DescribeTable("reports all invalid Pod reservations before preparing any claims",
			func(mode consts.ConfigurationMode) {
				config := &types.Config{Flags: &types.Flags{
					KubeletPluginsDirectoryPath: GinkgoT().TempDir(),
					ConfigurationMode:           string(mode),
				}}
				d.config = config
				const podUID = "consumer-uid"
				claim := &resourceapi.ResourceClaim{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "claim-a", UID: "claim-a"},
					Status: resourceapi.ResourceClaimStatus{
						Allocation:  &resourceapi.AllocationResult{},
						ReservedFor: []resourceapi.ResourceClaimConsumerReference{{APIGroup: "scheduling.k8s.io", Resource: "podgroups", UID: podUID}},
					},
				}
				first := claim.DeepCopy()
				first.UID = "first-claim"
				first.Status.ReservedFor[0] = resourceapi.ResourceClaimConsumerReference{Resource: "pods", UID: podUID}
				missing := first.DeepCopy()
				missing.Name, missing.UID = "missing", "missing"
				missing.Status.ReservedFor = nil
				missingUID := first.DeepCopy()
				missingUID.Name, missingUID.UID = "missing-uid", "missing-uid"
				missingUID.Status.ReservedFor[0].UID = ""
				multiple := first.DeepCopy()
				multiple.Name, multiple.UID = "multiple", "multiple"
				multiple.Status.ReservedFor = append(multiple.Status.ReservedFor, resourceapi.ResourceClaimConsumerReference{Resource: "pods", UID: "other-pod"})
				foreign := first.DeepCopy()
				foreign.Name, foreign.UID = "foreign", "foreign"
				foreign.Status.ReservedFor[0].UID = "another-pod"
				results, err := d.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{first, claim, missing, missingUID, multiple, foreign})
				Expect(err).To(HaveOccurred())
				Expect(results).To(HaveLen(5))
				for uid, message := range map[k8stypes.UID]string{
					claim.UID:      "claim default/claim-a requires a Pod consumer",
					missing.UID:    "claim default/missing/missing has no reservations",
					missingUID.UID: "claim default/missing-uid/missing-uid Pod reservation is missing a UID",
					multiple.UID:   "multiple pods found for claim default/multiple/multiple not supported",
					foreign.UID:    "claims consumer-uid and default/foreign are reserved for different pods",
				} {
					result := results[uid]
					Expect(result.Err).To(MatchError(message))
					Expect(err).To(MatchError(result.Err))
				}
				Expect(results).NotTo(HaveKey(first.UID))
			},
			Entry("in MULTUS mode", consts.ConfigurationModeMultus),
			Entry("in STANDALONE mode", consts.ConfigurationModeStandalone),
		)
	})

	Context("HandleError", func() {
		It("calls cancelCtx on fatal errors", func() {
			called := false
			d := &Driver{cancelCtx: func(err error) { called = true }}
			d.HandleError(context.Background(), fmt.Errorf("fatal"), "oops")
			Expect(called).To(BeTrue())
		})
		It("does not cancel on recoverable errors", func() {
			called := false
			d := &Driver{cancelCtx: func(err error) { called = true }}
			d.HandleError(context.Background(), kubeletplugin.ErrRecoverable, "oops")
			Expect(called).To(BeFalse())
		})
	})

	Context("buildPluginOptions", func() {
		var (
			oldEnableDeviceMetadataOption func(bool) kubeletplugin.Option
			oldCDIDirectoryOption         func(string) kubeletplugin.Option
			oldMetadataVersionsOption     func(...schema.GroupVersion) kubeletplugin.Option
		)

		BeforeEach(func() {
			oldEnableDeviceMetadataOption = enableDeviceMetadataOption
			oldCDIDirectoryOption = cdiDirectoryOption
			oldMetadataVersionsOption = metadataVersionsOption
		})

		AfterEach(func() {
			enableDeviceMetadataOption = oldEnableDeviceMetadataOption
			cdiDirectoryOption = oldCDIDirectoryOption
			metadataVersionsOption = oldMetadataVersionsOption
		})

		It("uses configured CDI root when metadata is enabled", func() {
			flags := &types.Flags{
				NodeName:                      "node-a",
				CdiRoot:                       "/tmp/custom-cdi",
				KubeletRegistrarDirectoryPath: "/tmp/registry",
				KubeletPluginsDirectoryPath:   "/tmp/plugins",
				EnableDeviceMetadata:          true,
			}
			cfg := &types.Config{Flags: flags}

			metadataEnabledCalled := false
			cdiDir := ""
			metadataVersionCalled := false

			enableDeviceMetadataOption = func(enabled bool) kubeletplugin.Option {
				metadataEnabledCalled = enabled
				return oldEnableDeviceMetadataOption(enabled)
			}
			cdiDirectoryOption = func(path string) kubeletplugin.Option {
				cdiDir = path
				return oldCDIDirectoryOption(path)
			}
			metadataVersionsOption = func(versions ...schema.GroupVersion) kubeletplugin.Option {
				if len(versions) == 1 && versions[0] == metadatav1alpha1.SchemeGroupVersion {
					metadataVersionCalled = true
				}
				return oldMetadataVersionsOption(versions...)
			}

			opts := buildPluginOptions(cfg)
			Expect(opts).To(HaveLen(8))
			Expect(metadataEnabledCalled).To(BeTrue())
			Expect(cdiDir).To(Equal("/tmp/custom-cdi"))
			Expect(metadataVersionCalled).To(BeTrue())
		})

		It("does not append metadata options when metadata is disabled", func() {
			flags := &types.Flags{
				NodeName:                      "node-a",
				CdiRoot:                       "/tmp/custom-cdi",
				KubeletRegistrarDirectoryPath: "/tmp/registry",
				KubeletPluginsDirectoryPath:   "/tmp/plugins",
				EnableDeviceMetadata:          false,
			}
			cfg := &types.Config{Flags: flags}

			metadataEnabledCalled := false
			cdiCalled := false
			metadataVersionCalled := false

			enableDeviceMetadataOption = func(enabled bool) kubeletplugin.Option {
				metadataEnabledCalled = true
				return oldEnableDeviceMetadataOption(enabled)
			}
			cdiDirectoryOption = func(path string) kubeletplugin.Option {
				cdiCalled = true
				return oldCDIDirectoryOption(path)
			}
			metadataVersionsOption = func(versions ...schema.GroupVersion) kubeletplugin.Option {
				metadataVersionCalled = true
				return oldMetadataVersionsOption(versions...)
			}

			opts := buildPluginOptions(cfg)
			Expect(opts).To(HaveLen(5))
			Expect(metadataEnabledCalled).To(BeFalse())
			Expect(cdiCalled).To(BeFalse())
			Expect(metadataVersionCalled).To(BeFalse())
		})
	})
})

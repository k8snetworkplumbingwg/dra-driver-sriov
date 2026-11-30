package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	nadutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// shortcut: Only single-plugin NADs are supported. Extend the renderer when conflists need device injection.
func renderShadowConfig(source *nadv1.NetworkAttachmentDefinition, pci string) (string, error) {
	var config map[string]json.RawMessage
	if err := json.Unmarshal([]byte(source.Spec.Config), &config); err != nil {
		return "", fmt.Errorf("decode NAD %s/%s: %w", source.Namespace, source.Name, err)
	}
	var pluginType string
	if json.Unmarshal(config["type"], &pluginType) != nil || pluginType == "" || config["plugins"] != nil {
		return "", fmt.Errorf("NAD %s/%s must contain a single CNI plugin", source.Namespace, source.Name)
	}
	var oldPCI, name string
	if raw, ok := config["deviceID"]; ok {
		if err := json.Unmarshal(raw, &oldPCI); err != nil || (oldPCI != "" && oldPCI != pci) {
			return "", fmt.Errorf("NAD %s/%s has a conflicting deviceID", source.Namespace, source.Name)
		}
	}
	if raw, ok := config["name"]; ok {
		if err := json.Unmarshal(raw, &name); err != nil {
			return "", fmt.Errorf("invalid CNI name: %w", err)
		}
	}
	if name == "" {
		config["name"], _ = json.Marshal(source.Name)
	}
	config["deviceID"], _ = json.Marshal(pci)
	rendered, err := json.Marshal(config)
	return string(rendered), err
}

// networkTemplate resolves the NAD reference from VfConfig or device attributes.
func networkTemplate(device *types.PreparedDevice, podNamespace string) (client.ObjectKey, error) {
	ref := client.ObjectKey{Name: device.Config.NetAttachDefName, Namespace: device.Config.NetAttachDefNamespace}
	if ref.Namespace == "" {
		ref.Namespace = podNamespace
	}

	name, hasName := device.DeviceAttributes[consts.AttributeNetAttachDefName]
	namespace, hasNamespace := device.DeviceAttributes[consts.AttributeNetAttachDefNamespace]
	if !hasName && !hasNamespace {
		return ref, nil
	}
	if name.StringValue == nil || *name.StringValue == "" {
		return ref, fmt.Errorf("device %s attribute %s must be a non-empty string", device.Device.DeviceName, consts.AttributeNetAttachDefName)
	}
	if hasNamespace && namespace.StringValue == nil {
		return ref, fmt.Errorf("device %s attribute %s must be a string", device.Device.DeviceName, consts.AttributeNetAttachDefNamespace)
	}

	mapped := client.ObjectKey{Name: *name.StringValue, Namespace: podNamespace}
	if hasNamespace && *namespace.StringValue != "" {
		mapped.Namespace = *namespace.StringValue
	}
	if ref.Name != "" && ref != mapped {
		return ref, fmt.Errorf("device NAD reference %s conflicts with VfConfig %s", mapped, ref)
	}
	return mapped, nil
}

// ensureMultusAttachments verifies that the reserved Pod is on this node.
// It preserves existing selections that use a resourceName and
// creates or reuses a Pod-owned NAD for each remaining VF using its network
// template and PCI address. It prepends the new selections so dependent
// networks can use those interfaces. If the Pod patch conflicts, it refetches
// the Pod and recomputes the selections before trying again.
func (d *Driver) ensureMultusAttachments(ctx context.Context, claim *resourceapi.ResourceClaim, consumer resourceapi.ResourceClaimConsumerReference, devices types.PreparedDevices) error {
	if len(devices) == 0 {
		return nil
	}

	pod, err := d.client.CoreV1().Pods(claim.Namespace).Get(ctx, consumer.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}

	if pod.UID != consumer.UID || pod.Spec.NodeName != d.config.Flags.NodeName || pod.Spec.HostNetwork {
		return fmt.Errorf("claim consumer must be the reserved non-hostNetwork Pod on this node")
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		return d.patchMultusNetworks(ctx, pod, claim.UID, devices)
	})
}

func (d *Driver) patchMultusNetworks(ctx context.Context, pod *corev1.Pod, claimUID k8stypes.UID, devices types.PreparedDevices) error {
	currentPod, err := d.client.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if currentPod.UID != pod.UID {
		return fmt.Errorf("pod UID changed while preparing networks")
	}

	networkSelectionElementList, err := parseMultusNetworks(currentPod)
	if err != nil {
		return err
	}

	added, err := d.multusDeviceSelections(ctx, currentPod, claimUID, devices, networkSelectionElementList)
	if err != nil || len(added) == 0 {
		return err
	}

	value, err := prependMultusNetworks(currentPod.Annotations[consts.MultusNetworksAnnotation], networkSelectionElementList, added)
	if err != nil {
		return err
	}

	logger := klog.FromContext(ctx).WithValues("claim", claimUID)
	if err := d.patchMultusNetworksAnnotation(klog.NewContext(ctx, logger), currentPod, &value); err != nil {
		return err
	}

	logger.V(2).Info("Patched Pod Multus networks", "pod", klog.KObj(currentPod), "addedNetworks", len(added))
	return nil
}

// patchMultusNetworksAnnotation applies a resource-version-guarded update to only the Multus annotation.
func (d *Driver) patchMultusNetworksAnnotation(ctx context.Context, pod *corev1.Pod, value *string) error {
	logger := klog.FromContext(ctx).WithValues("pod", klog.KObj(pod))
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"resourceVersion": pod.ResourceVersion,
		"annotations":     map[string]*string{consts.MultusNetworksAnnotation: value},
	}})
	if err != nil {
		logger.Error(err, "Failed to marshal Pod Multus networks patch")
		return err
	}

	_, err = d.client.CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name, k8stypes.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		logger.Error(err, "Failed to patch Pod Multus networks")
	}
	return err
}

// prependMultusNetworks preserves the annotation format and puts new VF
// selections first so networks that depend on those interfaces attach later.
func prependMultusNetworks(raw string, existing, added []*nadv1.NetworkSelectionElement) (string, error) {
	if len(existing) == 0 || strings.HasPrefix(strings.TrimSpace(raw), "[") {
		encoded, err := json.Marshal(append(added, existing...))
		return string(encoded), err
	}

	names := make([]string, 0, len(added)+1)
	for _, selection := range added {
		name := selection.Name
		if selection.InterfaceRequest != "" {
			if len(validation.IsDNS1123Label(selection.InterfaceRequest)) != 0 {
				return "", fmt.Errorf("interface name %q requires a JSON Multus annotation", selection.InterfaceRequest)
			}
			name += "@" + selection.InterfaceRequest
		}
		names = append(names, name)
	}

	return strings.Join(append(names, raw), ","), nil
}

// parseMultusNetworks accepts both comma-separated selections and JSON arrays.
func parseMultusNetworks(pod *corev1.Pod) ([]*nadv1.NetworkSelectionElement, error) {
	raw, exists := pod.Annotations[consts.MultusNetworksAnnotation]
	if !exists {
		return nil, nil
	}

	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}

	if !strings.HasPrefix(raw, "[") {
		return nadutils.ParseNetworkAnnotation(raw, pod.Namespace)
	}

	// The NAD client's JSON parser dereferences null entries.
	var selections []*nadv1.NetworkSelectionElement
	if err := json.Unmarshal([]byte(raw), &selections); err != nil {
		return nil, err
	}

	for _, selection := range selections {
		if selection == nil || selection.Name == "" {
			return nil, fmt.Errorf("invalid Multus network selection in Pod %s", klog.KObj(pod))
		}
		if selection.Namespace == "" {
			selection.Namespace = pod.Namespace
		}
	}

	return selections, nil
}

// selectedMultusNetworks looks up the NADs in the Pod's existing selections.
// It records each NAD's resourceName (empty if unset) and the set of resource
// names the Pod has already selected.
func (d *Driver) selectedMultusNetworks(ctx context.Context, networksList []*nadv1.NetworkSelectionElement) (map[client.ObjectKey]string, map[string]bool, error) {
	selected := make(map[client.ObjectKey]string, len(networksList))
	selectedResourceNames := map[string]bool{}

	for _, selection := range networksList {
		key := client.ObjectKey{Namespace: selection.Namespace, Name: selection.Name}
		if _, found := selected[key]; found {
			continue
		}

		nad := &nadv1.NetworkAttachmentDefinition{}
		if err := d.config.K8sClient.Get(ctx, key, nad); err != nil {
			return nil, nil, fmt.Errorf("read selected NAD %s: %w", key, err)
		}

		resource := nad.Annotations[consts.MultusResourceNameAnnotation]
		selected[key] = resource
		if resource != "" {
			selectedResourceNames[resource] = true
		}
	}

	return selected, selectedResourceNames, nil
}

// multusDeviceSelections returns the selections to add for VFs that are not
// already covered by a Pod network, reusing Pod-owned NADs from earlier attempts.
func (d *Driver) multusDeviceSelections(ctx context.Context, pod *corev1.Pod, claimUID k8stypes.UID, devices types.PreparedDevices, networksList []*nadv1.NetworkSelectionElement) ([]*nadv1.NetworkSelectionElement, error) {
	selected, selectedResourceNames, err := d.selectedMultusNetworks(ctx, networksList)
	if err != nil {
		return nil, err
	}

	selector, err := multusAttachmentSelector(claimUID, pod.UID, devices)
	if err != nil {
		return nil, fmt.Errorf("build Multus attachment selector: %w", err)
	}

	attachments := &nadv1.NetworkAttachmentDefinitionList{}
	if err := d.config.K8sClient.List(ctx, attachments, client.InNamespace(pod.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, err
	}

	// Verify ownership because labels are mutable.
	attachmentsByDevice := make(map[string]*nadv1.NetworkAttachmentDefinition, len(attachments.Items))
	for i := range attachments.Items {
		candidate := &attachments.Items[i]
		if !slices.ContainsFunc(candidate.OwnerReferences, func(owner metav1.OwnerReference) bool {
			return owner.APIVersion == consts.PodAPIVersion && owner.Kind == consts.PodKind && owner.UID == pod.UID
		}) {
			continue
		}
		// Prefer the NAD the Pod already selects if an earlier attempt left two.
		_, alreadySelected := selected[client.ObjectKeyFromObject(candidate)]
		deviceName := candidate.Labels[consts.MultusAttachmentDeviceLabel]
		if attachmentsByDevice[deviceName] == nil || alreadySelected {
			attachmentsByDevice[deviceName] = candidate
		}
	}

	var selections []*nadv1.NetworkSelectionElement
	for _, device := range devices {
		ref, err := networkTemplate(device, pod.Namespace)
		if err != nil {
			return nil, err
		}

		resource := device.DeviceAttributes[consts.AttributeMultusResourceName].StringValue
		selectedResource, templateSelected := selected[ref]
		hasResourceSelection := selectedResource != "" || (resource != nil && selectedResourceNames[*resource])
		if ref.Name == "" && !hasResourceSelection {
			return nil, fmt.Errorf("device %s has no network template", device.Device.DeviceName)
		}
		if templateSelected && !hasResourceSelection {
			return nil, fmt.Errorf("manually selected NAD %s requires the %s annotation", ref, consts.MultusResourceNameAnnotation)
		}
		// Keep the manual attachment when the selected template has a resourceName
		// or another selected NAD matches the VF's resourceName attribute.
		if hasResourceSelection {
			continue
		}

		shadow := attachmentsByDevice[device.Device.DeviceName]
		if shadow == nil {
			shadow, err = d.createMultusAttachment(ctx, pod, claimUID, ref, device)
			if err != nil {
				return nil, err
			}
		}
		if _, found := selected[client.ObjectKeyFromObject(shadow)]; found {
			continue
		}
		selections = append(selections, &nadv1.NetworkSelectionElement{Name: shadow.Name, Namespace: shadow.Namespace, InterfaceRequest: device.IfName})
	}
	return selections, nil
}

// multusAttachmentSelector finds NADs for any prepared device in this claim and Pod.
func multusAttachmentSelector(claimUID, podUID k8stypes.UID, devices types.PreparedDevices) (labels.Selector, error) {
	deviceNames := make([]string, len(devices))
	for i, device := range devices {
		deviceNames[i] = device.Device.DeviceName
	}

	return metav1.LabelSelectorAsSelector(&metav1.LabelSelector{
		MatchLabels: map[string]string{
			consts.MultusAttachmentClaimLabel: string(claimUID),
			consts.MultusAttachmentPodLabel:   string(podUID),
		},
		MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key:      consts.MultusAttachmentDeviceLabel,
			Operator: metav1.LabelSelectorOpIn,
			Values:   deviceNames,
		}},
	})
}

// createMultusAttachment renders a template with the VF's PCI address and
// creates a Pod-owned NAD for that device.
func (d *Driver) createMultusAttachment(ctx context.Context, pod *corev1.Pod, claimUID k8stypes.UID, ref client.ObjectKey, device *types.PreparedDevice) (*nadv1.NetworkAttachmentDefinition, error) {
	source := &nadv1.NetworkAttachmentDefinition{}
	if err := d.config.K8sClient.Get(ctx, ref, source); err != nil {
		return nil, fmt.Errorf("read template %s: %w", ref, err)
	}

	if _, exists := source.Annotations[consts.MultusResourceNameAnnotation]; exists {
		return nil, fmt.Errorf("cannot use NAD %s as an automatic attachment template: %s annotation is present", ref, consts.MultusResourceNameAnnotation)
	}

	rendered, err := renderShadowConfig(source, device.PciAddress)
	if err != nil {
		return nil, err
	}

	shadow := newMultusAttachment(pod, claimUID, device.Device.DeviceName, rendered)
	if err := d.config.K8sClient.Create(ctx, shadow); err != nil {
		return nil, err
	}

	klog.FromContext(ctx).Info("Created Multus attachment", "pod", klog.KObj(pod), "nad", klog.KObj(shadow), "pci", device.PciAddress, "source", ref)
	return shadow, nil
}

func newMultusAttachment(pod *corev1.Pod, claimUID k8stypes.UID, deviceName, config string) *nadv1.NetworkAttachmentDefinition {
	return &nadv1.NetworkAttachmentDefinition{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "dra-sriov-", Namespace: pod.Namespace,
			Labels: map[string]string{
				consts.MultusAttachmentClaimLabel:  string(claimUID),
				consts.MultusAttachmentPodLabel:    string(pod.UID),
				consts.MultusAttachmentDeviceLabel: deviceName,
			},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: consts.PodAPIVersion, Kind: consts.PodKind, Name: pod.Name, UID: pod.UID}},
		},
		Spec: nadv1.NetworkAttachmentDefinitionSpec{Config: config},
	}
}

// deleteMultusAttachments removes a claim's generated NADs, first clearing the reserved Pod's selections on rollback.
func (d *Driver) deleteMultusAttachments(ctx context.Context, namespace string, claimUID k8stypes.UID, rollbackConsumer *resourceapi.ResourceClaimConsumerReference) error {
	match := client.MatchingLabels{consts.MultusAttachmentClaimLabel: string(claimUID)}
	if rollbackConsumer != nil {
		match[consts.MultusAttachmentPodLabel] = string(rollbackConsumer.UID)
	}
	attachments := &nadv1.NetworkAttachmentDefinitionList{}
	if err := d.config.K8sClient.List(ctx, attachments, client.InNamespace(namespace), match); err != nil {
		return fmt.Errorf("list Multus attachments for claim %s: %w", claimUID, err)
	}

	if rollbackConsumer != nil {
		names := sets.New[string]()
		attachments.Items = slices.DeleteFunc(attachments.Items, func(nad nadv1.NetworkAttachmentDefinition) bool {
			if !slices.ContainsFunc(nad.OwnerReferences, func(owner metav1.OwnerReference) bool {
				return owner.APIVersion == consts.PodAPIVersion && owner.Kind == consts.PodKind && owner.Name == rollbackConsumer.Name && owner.UID == rollbackConsumer.UID
			}) {
				return true
			}
			names.Insert(nad.Name)
			return false
		})
		if len(names) > 0 {
			if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				return d.removeMultusNetworks(ctx, namespace, rollbackConsumer.Name, rollbackConsumer.UID, names)
			}); err != nil {
				return fmt.Errorf("remove Multus selections from Pod %s/%s: %w", namespace, rollbackConsumer.Name, err)
			}
		}
	}
	for i := range attachments.Items {
		nad := &attachments.Items[i]
		if err := d.config.K8sClient.Delete(ctx, nad, client.Preconditions{UID: &nad.UID}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete Multus attachment %s: %w", klog.KObj(nad), err)
		}
	}

	return nil
}

// removeMultusNetworks filters out generated NADs while preserving other selections in their original format.
func (d *Driver) removeMultusNetworks(ctx context.Context, namespace, name string, uid k8stypes.UID, names sets.Set[string]) error {
	pod, err := d.client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	if pod.UID != uid {
		return nil
	}

	selections, err := parseMultusNetworks(pod)
	if err != nil {
		return err
	}
	keep := make([]int, 0, len(selections))
	for i, selection := range selections {
		if selection.Namespace != namespace || !names.Has(selection.Name) {
			keep = append(keep, i)
		}
	}
	if len(keep) == len(selections) {
		return nil
	}
	if len(keep) == 0 {
		return d.patchMultusNetworksAnnotation(ctx, pod, nil)
	}

	raw := strings.TrimSpace(pod.Annotations[consts.MultusNetworksAnnotation])
	if strings.HasPrefix(raw, "[") {
		var entries []json.RawMessage
		if err := json.Unmarshal([]byte(raw), &entries); err != nil {
			return err
		}
		kept := make([]json.RawMessage, 0, len(keep))
		for _, i := range keep {
			kept = append(kept, entries[i])
		}
		encoded, err := json.Marshal(kept)
		if err != nil {
			return err
		}
		value := string(encoded)
		return d.patchMultusNetworksAnnotation(ctx, pod, &value)
	}

	entries := strings.Split(raw, ",")
	kept := make([]string, 0, len(keep))
	for _, i := range keep {
		kept = append(kept, entries[i])
	}
	value := strings.Join(kept, ",")
	return d.patchMultusNetworksAnnotation(ctx, pod, &value)
}

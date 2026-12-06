package driver

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	nadutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// ensureMultusAttachments reconciles the reserved Pod's Multus selections after device prepare.
// It retries Pod patch conflicts against a fresh annotation.
func (d *Driver) ensureMultusAttachments(ctx context.Context, namespace string, consumer resourceapi.ResourceClaimConsumerReference, devices types.PreparedDevices) error {
	logger := klog.FromContext(ctx).WithName("ensureMultusAttachments").WithValues("pod", klog.KRef(namespace, consumer.Name), "podUID", consumer.UID)
	if !slices.ContainsFunc(devices, func(d *types.PreparedDevice) bool { return d.MultusNetwork != nil }) {
		logger.V(2).Info("Skipping Multus reconciliation because no allocated device has an automatic network")
		return nil
	}

	ctx = klog.NewContext(ctx, logger)
	logger.V(1).Info("Reconciling Pod Multus networks", "devices", len(devices))

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		pod, err := d.client.CoreV1().Pods(namespace).Get(ctx, consumer.Name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("read Pod for Multus reconciliation: %w", err)
		}
		if pod.UID != consumer.UID || pod.Spec.NodeName != d.config.Flags.NodeName || pod.Spec.HostNetwork {
			return fmt.Errorf("claim consumer must be the reserved non-hostNetwork Pod on this node")
		}

		existing, err := parseMultusNetworks(pod)
		if err != nil {
			return fmt.Errorf("parse Pod Multus networks: %w", err)
		}

		nads := types.NewNADCache(d.config.K8sClient)
		ordered, err := orderedMultusDevices(pod, devices)
		if err != nil {
			return err
		}

		prefix := cmp.Or(d.config.Flags.DefaultInterfacePrefix, consts.DefaultInterfacePrefix)
		selections, err := multusDeviceSelections(ctx, pod, ordered, existing, nads, prefix)
		if err != nil {
			return err
		}

		if len(selections) > 0 {
			value, err := renderMultusNetworks(pod.Annotations[consts.MultusNetworksAnnotation], existing, selections)
			if err != nil {
				return fmt.Errorf("render Pod Multus networks: %w", err)
			}

			if err := d.patchMultusNetworksAnnotation(ctx, pod, value); err != nil {
				if apierrors.IsConflict(err) {
					logger.V(2).Info("Pod changed while patching Multus networks, retrying")
				}
				return fmt.Errorf("patch Pod Multus networks: %w", err)
			}
			logger.V(2).Info("Patched Pod Multus networks", "added", len(selections)-len(existing))
		}
		return nil
	})
	if err != nil {
		logger.Error(err, "Failed to reconcile Pod Multus networks")
		return err
	}

	logger.V(1).Info("Reconciled Pod Multus networks")
	return nil
}

// orderedMultusDevices returns the prepared VFs sorted the way Multus appends
// their PCI addresses to each resource, so that the selections this driver
// inserts line up with the VF each selection receives at CNI ADD.
//
// Multus builds its per-resource device-ID list by walking
// pod.Status.ResourceClaimStatuses in order (the pod's spec.resourceClaims
// order), then the extended-resource claim last, following its request
// mappings in mapping order (multus-cni pkg/draclient.GetPodResourceMap).
//
// For example, a Pod with claims [nic-b, nic-a] whose extended resource maps
// requests [req2, req1] consumes PCI addresses in the order
// nic-a/req1, nic-a/req2, nic-b. Inserting the selections in that same order
// gives the first selection of a rail the first PCI address Multus assigns
// to that rail.
func orderedMultusDevices(pod *corev1.Pod, devices types.PreparedDevices) (types.PreparedDevices, error) {
	claimOrder := map[string]int{}
	for i, status := range pod.Status.ResourceClaimStatuses {
		if status.ResourceClaimName != nil {
			claimOrder[*status.ResourceClaimName] = i + 1
		}
	}

	extendedOrder := map[*types.PreparedDevice]int{}
	if ext := pod.Status.ExtendedResourceClaimStatus; ext != nil {
		claimOrder[ext.ResourceClaimName] = len(pod.Status.ResourceClaimStatuses) + 1
		requestOrder := map[string]int{}
		for i, mapping := range ext.RequestMappings {
			requestOrder[mapping.RequestName] = i + 1
		}

		for _, device := range devices {
			if device.ClaimNamespacedName.Name != ext.ResourceClaimName {
				continue
			}

			requests := device.Device.GetRequestNames()
			if len(requests) != 1 || requestOrder[requests[0]] == 0 {
				return nil, fmt.Errorf("extended resource claim %s has no request mapping for VF %s", ext.ResourceClaimName, device.Device.GetDeviceName())
			}

			order := requestOrder[requests[0]]
			mapping := ext.RequestMappings[order-1]
			if device.MultusNetwork != nil && device.MultusResourceName != mapping.ResourceName {
				return nil, fmt.Errorf("extended resource claim %s request %s uses resource %q, but VF %s uses Multus resource %q",
					ext.ResourceClaimName, mapping.RequestName, mapping.ResourceName, device.Device.GetDeviceName(), device.MultusResourceName)
			}
			extendedOrder[device] = order
		}
	}

	ordered := slices.Clone(devices)
	slices.SortStableFunc(ordered, func(a, b *types.PreparedDevice) int {
		left, right := a.ClaimNamespacedName.Name, b.ClaimNamespacedName.Name
		return cmp.Or(cmp.Compare(claimOrder[left], claimOrder[right]), cmp.Compare(left, right), cmp.Compare(extendedOrder[a], extendedOrder[b]))
	})
	return ordered, nil
}

// multusDeviceSelections reconciles existing selections with the order in which
// Multus consumes PCI addresses. A nil result leaves the annotation untouched.
func multusDeviceSelections(ctx context.Context, pod *corev1.Pod, devices types.PreparedDevices, existing []*nadv1.NetworkSelectionElement, nads *types.NADCache, prefix string) ([]*nadv1.NetworkSelectionElement, error) {
	if err := validateManagedNetworks(ctx, nads, devices); err != nil {
		return nil, err
	}

	totals, mapped := map[string]int{}, map[string]int{}
	managed := map[client.ObjectKey]bool{}
	requested := map[string]bool{}
	for _, dev := range devices {
		totals[dev.MultusResourceName]++
		if dev.MultusNetwork == nil {
			continue
		}

		mapped[dev.MultusResourceName]++
		managed[client.ObjectKey{Namespace: dev.MultusNetwork.Namespace, Name: dev.MultusNetwork.Name}] = true
		if dev.IfName != "" {
			if requested[dev.IfName] {
				return nil, fmt.Errorf("interface %q is already selected", dev.IfName)
			}
			requested[dev.IfName] = true
		}
	}
	// Multus would give the selection to an unmapped VF or device-plugin VF first.
	for resource, count := range mapped {
		if count < totals[resource] {
			return nil, fmt.Errorf("multus resource %s is shared by mapped and unmapped VFs: map every VF of the resource or none", resource)
		}

		if err := rejectDevicePluginOverlap(pod, resource); err != nil {
			return nil, err
		}
	}

	interfaces := map[string]bool{}
	published := map[string][]*nadv1.NetworkSelectionElement{}
	var managedEntries, companions []*nadv1.NetworkSelectionElement
	for _, entry := range existing {
		key := client.ObjectKey{Namespace: entry.Namespace, Name: entry.Name}
		nad, err := nads.Get(ctx, key)
		if err != nil {
			return nil, err
		}

		if entry.InterfaceRequest != "" {
			if interfaces[entry.InterfaceRequest] {
				return nil, fmt.Errorf("interface %q is already selected", entry.InterfaceRequest)
			}
			interfaces[entry.InterfaceRequest] = true
		}

		resource := nad.Annotations[consts.MultusResourceNameAnnotation]
		if resource == "" {
			companions = append(companions, entry)
			continue
		}

		if !managed[key] {
			return nil, fmt.Errorf("pod %s/%s mixes the manual Multus selection %s/%s with automatically attached VFs: submit it without the %s annotation, or remove the network mapping from the DeviceClass or the device attributes",
				pod.Namespace, pod.Name, key.Namespace, key.Name, consts.MultusNetworksAnnotation)
		}
		published[resource] = append(published[resource], entry)
		managedEntries = append(managedEntries, entry)
	}

	selections, err := completeMultusSelections(devices, published, managedEntries, requested, interfaces, prefix)
	if err != nil {
		return nil, err
	}

	// Companion networks such as bonds can depend on VFs already being attached.
	selections = append(selections, companions...)
	if err := rejectPositionalInterfaceConflicts(selections); err != nil {
		return nil, err
	}

	if slices.Equal(selections, existing) {
		return nil, nil
	}

	return selections, nil
}

// rejectPositionalInterfaceConflicts checks whether an unnamed selection may
// take a requested netN name. Multus derives N from the selection's one-based
// position plus any default networks prepended outside the Pod annotation.
func rejectPositionalInterfaceConflicts(selections []*nadv1.NetworkSelectionElement) error {
	firstUnnamed := slices.IndexFunc(selections, func(entry *nadv1.NetworkSelectionElement) bool {
		return entry.InterfaceRequest == ""
	})
	if firstUnnamed < 0 {
		return nil
	}

	for _, entry := range selections {
		suffix, ok := strings.CutPrefix(entry.InterfaceRequest, "net")
		if !ok || suffix == "" || suffix[0] == '0' {
			continue
		}

		index, err := strconv.ParseUint(suffix, 10, 64)
		if err != nil || index <= uint64(firstUnnamed) {
			continue
		}

		unnamed := selections[firstUnnamed]
		return fmt.Errorf("multus can assign interface %q to unnamed selection %s/%s, conflicting with %s/%s: give the unnamed selection an explicit interface or choose a different requested name",
			entry.InterfaceRequest, unnamed.Namespace, unnamed.Name, entry.Namespace, entry.Name)
	}

	return nil
}

// completeMultusSelections matches existing selections as an ordered subsequence
// per resource and inserts missing managed selections in allocation order.
func completeMultusSelections(devices types.PreparedDevices, published map[string][]*nadv1.NetworkSelectionElement, existing []*nadv1.NetworkSelectionElement, requested, interfaces map[string]bool, prefix string) ([]*nadv1.NetworkSelectionElement, error) {
	index := make(map[*nadv1.NetworkSelectionElement]int, len(existing))
	for i, entry := range existing {
		index[entry] = i
	}

	// Insert before the annotation or immediately after the last match on the resource.
	slots := map[string]int{}
	insertions := make([][]*nadv1.NetworkSelectionElement, len(existing)+1)
	var added []*nadv1.NetworkSelectionElement
	for _, dev := range devices {
		ref := dev.MultusNetwork
		if ref == nil {
			continue
		}

		resource := dev.MultusResourceName
		if entries := published[resource]; len(entries) > 0 {
			entry := entries[0]
			// A wildcard must leave an explicitly requested interface for its VF.
			matchInterface := entry.InterfaceRequest == dev.IfName || (dev.IfName == "" && !requested[entry.InterfaceRequest])
			if entry.Name == ref.Name && entry.Namespace == ref.Namespace && matchInterface {
				published[resource] = entries[1:]
				slots[resource] = index[entry] + 1
				continue
			}
		}

		entry := &nadv1.NetworkSelectionElement{Name: ref.Name, Namespace: ref.Namespace, InterfaceRequest: dev.IfName}
		slot := slots[resource]
		insertions[slot] = append(insertions[slot], entry)
		added = append(added, entry)
	}

	for resource, entries := range published {
		if len(entries) > 0 {
			return nil, fmt.Errorf("existing Multus selections for resource %s do not match the allocated VF order, count, or requested interfaces", resource)
		}
	}

	if len(added) == 0 {
		return existing, nil
	}

	if err := assignInterfaceNames(added, interfaces, prefix); err != nil {
		return nil, err
	}

	selections := make([]*nadv1.NetworkSelectionElement, 0, len(existing)+len(added))
	for i, entry := range existing {
		selections = append(selections, insertions[i]...)
		selections = append(selections, entry)
	}

	selections = append(selections, insertions[len(existing)]...)

	return selections, nil
}

// validateManagedNetworks checks that the NAD checkpointed for each automatically
// attached VF still exists and still advertises the VF's Multus resource, so a
// retry republishes the same selection at most once. A NAD replaced under the
// same name, namespace and resource is accepted: like Multus at CNI ADD and DEL,
// the selection resolves by name, not by object identity.
func validateManagedNetworks(ctx context.Context, nads *types.NADCache, devices types.PreparedDevices) error {
	for _, dev := range devices {
		ref := dev.MultusNetwork
		if ref == nil {
			continue
		}

		key := client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}
		nad, err := nads.Get(ctx, key)
		if err != nil {
			return err
		}
		if !nad.DeletionTimestamp.IsZero() || nad.Annotations[consts.MultusResourceNameAnnotation] != dev.MultusResourceName {
			return fmt.Errorf("NAD %s changed since device %s was prepared", key, dev.Device.DeviceName)
		}
	}

	return nil
}

// assignInterfaceNames reserves requested names before naming new selections.
func assignInterfaceNames(added []*nadv1.NetworkSelectionElement, interfaces map[string]bool, prefix string) error {
	for _, entry := range added {
		if entry.InterfaceRequest != "" {
			if interfaces[entry.InterfaceRequest] {
				return fmt.Errorf("interface %q is already selected", entry.InterfaceRequest)
			}
			interfaces[entry.InterfaceRequest] = true
		}
	}

	// Give each new selection a stable name even if a later prepare inserts another VF.
	next := 1
	for _, entry := range added {
		if entry.InterfaceRequest != "" {
			continue
		}
		for interfaces[fmt.Sprintf("%s%d", prefix, next)] {
			next++
		}
		name := fmt.Sprintf("%s%d", prefix, next)
		entry.InterfaceRequest = name
		interfaces[name] = true
		next++
	}

	return nil
}

// rejectDevicePluginOverlap prevents a device-plugin PCI address from consuming a managed DRA attachment.
func rejectDevicePluginOverlap(pod *corev1.Pod, resource string) error {
	name := corev1.ResourceName(resource)
	for _, containers := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for i := range containers {
			container := &containers[i]
			request, limit := container.Resources.Requests[name], container.Resources.Limits[name]
			if request.Sign() <= 0 && limit.Sign() <= 0 {
				continue
			}

			ext := pod.Status.ExtendedResourceClaimStatus
			consumesResource := func(mapping corev1.ContainerExtendedResourceRequest) bool {
				return mapping.ContainerName == container.Name && mapping.ResourceName == resource
			}
			if ext != nil && slices.ContainsFunc(ext.RequestMappings, consumesResource) {
				continue
			}

			return fmt.Errorf("container %s requests device-plugin resource %s, which is also used by a DRA-managed Multus attachment; use separate resource names", container.Name, resource)
		}
	}

	return nil
}

// patchMultusNetworksAnnotation updates the Pod's Multus annotation using its resource version.
// The caller reads the Pod again after a conflict to preserve concurrent changes.
func (d *Driver) patchMultusNetworksAnnotation(ctx context.Context, pod *corev1.Pod, value string) error {
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"resourceVersion": pod.ResourceVersion,
		"annotations":     map[string]string{consts.MultusNetworksAnnotation: value},
	}})
	if err != nil {
		return err
	}

	_, err = d.client.CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name, k8stypes.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

// renderMultusNetworks keeps the original entries, including JSON extension fields,
// and switches to JSON when a NAD name cannot be represented in text.
func renderMultusNetworks(raw string, existing, selections []*nadv1.NetworkSelectionElement) (string, error) {
	jsonInput := strings.HasPrefix(strings.TrimSpace(raw), "[")
	jsonOutput := len(existing) == 0 || jsonInput
	if !jsonOutput {
		for _, entry := range selections {
			if entry.InterfaceRequest != "" {
				if err := validateMultusTextInterface(entry.InterfaceRequest); err != nil {
					return "", err
				}
			}
			if !dns1123Label.MatchString(entry.Namespace) || !dns1123Label.MatchString(entry.Name) {
				jsonOutput = true
			}
		}
	}

	original := make(map[*nadv1.NetworkSelectionElement]string, len(existing))
	switch {
	case jsonInput:
		var entries []json.RawMessage
		if err := json.Unmarshal([]byte(raw), &entries); err != nil {
			return "", err
		}
		for i, entry := range existing {
			original[entry] = string(entries[i])
		}
	case !jsonOutput:
		entries := strings.Split(raw, ",")
		for i, entry := range existing {
			original[entry] = entries[i]
		}
	}

	entries := make([]string, 0, len(selections))
	for _, entry := range selections {
		if value, ok := original[entry]; ok {
			entries = append(entries, value)
		} else if jsonOutput {
			data, err := json.Marshal(entry)
			if err != nil {
				return "", err
			}
			entries = append(entries, string(data))
		} else {
			entries = append(entries, entry.Namespace+"/"+entry.Name+"@"+entry.InterfaceRequest)
		}
	}
	value := strings.Join(entries, ",")
	if jsonOutput {
		value = "[" + value + "]"
	}
	return value, nil
}

// validateMultusTextInterface checks that an interface name can be written into
// a Multus text annotation under the NAD client's DNS-1123 label rules.
func validateMultusTextInterface(name string) error {
	if !dns1123Label.MatchString(name) {
		return fmt.Errorf("cannot represent interface %q in a Multus text annotation", name)
	}
	return nil
}

// dns1123Label matches the name format the NAD client accepts for network,
// namespace and interface names in a text annotation.
var dns1123Label = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// parseMultusNetworks accepts both comma-separated selections and JSON arrays.
// Text selections are validated by the NAD client's own parser, so interface
// names follow the same DNS-1123 rules everywhere. The JSON path is kept
// because the NAD client dereferences null entries.
func parseMultusNetworks(pod *corev1.Pod) ([]*nadv1.NetworkSelectionElement, error) {
	raw, exists := pod.Annotations[consts.MultusNetworksAnnotation]
	if !exists {
		return nil, nil
	}

	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}

	if !strings.ContainsAny(raw, `[{"`) {
		// The NAD client's parser validates the whole
		// <namespace>/<network name>@<ifname> triplet, interface names included.
		var selections []*nadv1.NetworkSelectionElement
		for entry := range strings.SplitSeq(raw, ",") {
			parsed, err := nadutils.ParseNetworkAnnotation(strings.TrimSpace(entry), pod.Namespace)
			if err != nil {
				return nil, err
			}
			selections = append(selections, parsed[0])
		}

		return selections, nil
	}

	// The NAD client's JSON parser dereferences null entries.
	var entries []*nadv1.NetworkSelectionElement
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, err
	}

	selections := make([]*nadv1.NetworkSelectionElement, 0, len(entries))
	for _, selection := range entries {
		if selection == nil || selection.Name == "" {
			return nil, fmt.Errorf("invalid Multus network selection in Pod %s", klog.KObj(pod))
		}
		if selection.Namespace == "" {
			selection.Namespace = pod.Namespace
		}
		selections = append(selections, selection)
	}

	return selections, nil
}

package driver

import (
	"cmp"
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
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// ensureMultusAttachments publishes the Pod's complete selection after all other prepare steps.
func (d *Driver) ensureMultusAttachments(ctx context.Context, namespace string, consumer resourceapi.ResourceClaimConsumerReference, devices types.PreparedDevices) error {
	if !slices.ContainsFunc(devices, func(d *types.PreparedDevice) bool { return d.MultusNetwork != nil }) {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		pod, err := d.client.CoreV1().Pods(namespace).Get(ctx, consumer.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if pod.UID != consumer.UID || pod.Spec.NodeName != d.config.Flags.NodeName || pod.Spec.HostNetwork {
			return fmt.Errorf("claim consumer must be the reserved non-hostNetwork Pod on this node")
		}
		existing, err := parseMultusNetworks(pod)
		if err != nil {
			return err
		}
		// Multus consumes each resource's PCI addresses in Pod claim-status order,
		// followed by the allocation result order within each claim.
		rank := map[string]int{}
		for i, status := range pod.Status.ResourceClaimStatuses {
			if status.ResourceClaimName != nil {
				rank[*status.ResourceClaimName] = i + 1
			}
		}
		ordered := slices.Clone(devices)
		slices.SortStableFunc(ordered, func(a, b *types.PreparedDevice) int {
			left, right := a.ClaimNamespacedName.Name, b.ClaimNamespacedName.Name
			return cmp.Or(cmp.Compare(rank[left], rank[right]), cmp.Compare(left, right))
		})
		interfaceUpdates := map[int]string{}
		added, err := d.multusDeviceSelections(ctx, ordered, existing, interfaceUpdates)
		if err != nil || len(added)+len(interfaceUpdates) == 0 {
			return err
		}
		value, err := insertMultusNetworks(pod.Annotations[consts.MultusNetworksAnnotation], existing, added, interfaceUpdates)
		if err != nil {
			return err
		}
		if err := d.patchMultusNetworksAnnotation(ctx, pod, value); err != nil {
			return err
		}
		klog.FromContext(ctx).V(2).Info("Selected Multus networks for allocated VFs", "pod", klog.KObj(pod), "added", len(added))
		return nil
	})
}

type multusInsertion struct {
	before    int
	selection *nadv1.NetworkSelectionElement
}

// multusDeviceSelections consumes each existing attachment at most once, including repeated NADs.
func (d *Driver) multusDeviceSelections(ctx context.Context, devices types.PreparedDevices, existing []*nadv1.NetworkSelectionElement, interfaceUpdates map[int]string) ([]multusInsertion, error) {
	nads := map[client.ObjectKey]*nadv1.NetworkAttachmentDefinition{}
	get := func(key client.ObjectKey) (*nadv1.NetworkAttachmentDefinition, error) {
		if n := nads[key]; n != nil {
			return n, nil
		}
		n := &nadv1.NetworkAttachmentDefinition{}
		if err := d.config.K8sClient.Get(ctx, key, n); err != nil {
			return nil, fmt.Errorf("get NAD %s: %w", key, err)
		}
		nads[key] = n
		return n, nil
	}
	positions := map[string][]int{}
	interfaces := map[string]bool{}
	for i, e := range existing {
		nad, err := get(client.ObjectKey{Namespace: e.Namespace, Name: e.Name})
		if err != nil {
			return nil, err
		}
		if !nad.DeletionTimestamp.IsZero() {
			return nil, fmt.Errorf("selected NAD %s/%s is deleting", e.Namespace, e.Name)
		}
		resource := nad.Annotations[consts.MultusResourceNameAnnotation]
		positions[resource] = append(positions[resource], i)
		if e.InterfaceRequest != "" {
			interfaces[e.InterfaceRequest] = true
		}
	}
	groups := map[string]types.PreparedDevices{}
	managed := map[string]bool{}
	requested := map[string]bool{}
	for _, dev := range devices {
		groups[dev.MultusResourceName] = append(groups[dev.MultusResourceName], dev)
		ref := dev.MultusNetwork
		if ref == nil {
			continue
		}
		managed[dev.MultusResourceName] = true
		if dev.IfName != "" && requested[dev.IfName] {
			return nil, fmt.Errorf("interface %q is already selected", dev.IfName)
		}
		requested[dev.IfName] = true
		key := client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}
		nad, err := get(key)
		if err != nil {
			return nil, err
		}
		if nad.UID != ref.UID || !nad.DeletionTimestamp.IsZero() || nad.Annotations[consts.MultusResourceNameAnnotation] != dev.MultusResourceName {
			return nil, fmt.Errorf("NAD %s changed since VF %s was prepared", key, dev.Device.DeviceName)
		}
	}
	matched := map[*types.PreparedDevice]int{}
	for resource := range managed {
		if err := matchMultusResource(groups[resource], existing, positions[resource], interfaces, matched); err != nil {
			return nil, fmt.Errorf("network selection for %s: %w", resource, err)
		}
	}
	var added []multusInsertion
	nextSlot := map[string]int{}
	for _, dev := range devices {
		resource := dev.MultusResourceName
		if index, ok := matched[dev]; ok {
			nextSlot[resource] = index + 1
			if existing[index].InterfaceRequest == "" && dev.IfName != "" {
				interfaceUpdates[index] = dev.IfName
				interfaces[dev.IfName] = true
			}
			continue
		}
		ref := dev.MultusNetwork
		if ref == nil {
			continue
		}
		interfaces[dev.IfName] = true
		added = append(added, multusInsertion{nextSlot[resource], &nadv1.NetworkSelectionElement{Name: ref.Name, Namespace: ref.Namespace, InterfaceRequest: dev.IfName}})
	}
	slices.SortStableFunc(added, func(a, b multusInsertion) int { return cmp.Compare(a.before, b.before) })
	offset := 0
	for i, e := range existing {
		for offset < len(added) && added[offset].before <= i {
			offset++
		}
		if e.InterfaceRequest == "" {
			name := fmt.Sprintf("net%d", i+offset+1)
			if wanted := interfaceUpdates[i]; wanted != "" {
				if wanted == name {
					delete(interfaceUpdates, i)
				}
				continue
			}
			if interfaces[name] && (len(added) > 0 || len(interfaceUpdates) > 0) {
				return nil, fmt.Errorf("existing implicit interface %s conflicts with a requested name", name)
			}
			interfaces[name] = true
		}
	}
	// Give each new delegate a stable name even if a later prepare inserts another VF.
	next := 1
	for _, entry := range added {
		if entry.selection.InterfaceRequest != "" {
			continue
		}
		for interfaces[fmt.Sprintf("net%d", next)] {
			next++
		}
		name := fmt.Sprintf("net%d", next)
		entry.selection.InterfaceRequest = name
		interfaces[name] = true
		next++
	}
	return added, nil
}

// matchMultusResource keeps the order of both the allocated PCI addresses and the manual delegates.
// Each VF consumes the next manual selection or inserts its own NAD before it. Choosing a match
// requires looking ahead because a later VF may need a specific interface or an existing delegate.
func matchMultusResource(devices types.PreparedDevices, existing []*nadv1.NetworkSelectionElement, positions []int, interfaces map[string]bool, matched map[*types.PreparedDevice]int) error {
	// A later prepare batch may still supply devices for additional manual selections.
	positions = positions[:min(len(positions), len(devices))]
	const (
		impossible = iota
		skip
		take
	)
	// choices[i][j] describes a valid assignment of devices[i:] to positions[j:].
	choices := make([][]uint8, len(devices)+1)
	for i := range choices {
		choices[i] = make([]uint8, len(positions)+1)
	}
	choices[len(devices)][len(positions)] = skip
	laterManaged := false
	for i := len(devices) - 1; i >= 0; i-- {
		dev := devices[i]
		ref := dev.MultusNetwork
		for j := max(0, len(positions)-(len(devices)-i)); j <= min(i, len(positions)); j++ {
			canInsert := ref != nil && (dev.IfName == "" || !interfaces[dev.IfName])
			canOmit := ref == nil && !laterManaged && j == len(positions)
			if (canInsert || canOmit) && choices[i+1][j] != impossible {
				choices[i][j] = skip
			}
			if j == len(positions) || choices[i+1][j+1] == impossible {
				continue
			}
			entry := existing[positions[j]]
			if dev.IfName != "" && entry.InterfaceRequest != dev.IfName {
				// An unnamed manual entry can take the interface requested by its VF.
				if entry.InterfaceRequest != "" || interfaces[dev.IfName] {
					continue
				}
			}
			exact := ref != nil && ref.Name == entry.Name && ref.Namespace == entry.Namespace
			if ref == nil || exact || (!dev.Config.RequireAutoAttach && choices[i][j] == impossible) {
				choices[i][j] = take
			}
		}
		laterManaged = laterManaged || ref != nil
	}
	if choices[0][0] == impossible {
		return fmt.Errorf("existing selection conflicts with the required NAD or interface, or an earlier unmanaged VF needs a manual selection")
	}
	j := 0
	for i, dev := range devices {
		if choices[i][j] == take {
			matched[dev] = positions[j]
			j++
		}
	}
	return nil
}

// patchMultusNetworksAnnotation applies a resource-version-guarded update to only the Multus annotation.
func (d *Driver) patchMultusNetworksAnnotation(ctx context.Context, pod *corev1.Pod, value string) error {
	logger := klog.FromContext(ctx).WithValues("pod", klog.KObj(pod))
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"resourceVersion": pod.ResourceVersion,
		"annotations":     map[string]string{consts.MultusNetworksAnnotation: value},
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

// insertMultusNetworks preserves manual entries and pins requested interfaces when needed.
func insertMultusNetworks(raw string, existing []*nadv1.NetworkSelectionElement, added []multusInsertion, interfaceUpdates map[int]string) (string, error) {
	jsonFormat := len(existing) == 0 || strings.HasPrefix(strings.TrimSpace(raw), "[")
	var original []json.RawMessage
	var text []string
	if len(existing) > 0 {
		if jsonFormat {
			if err := json.Unmarshal([]byte(raw), &original); err != nil {
				return "", err
			}
		} else {
			text = strings.Split(raw, ",")
		}
	}

	entries := make([]string, 0, len(existing)+len(added))
	for i := 0; i <= len(existing); i++ {
		for len(added) > 0 && added[0].before == i {
			e := added[0].selection
			added = added[1:]
			if jsonFormat {
				data, err := json.Marshal(e)
				if err != nil {
					return "", err
				}
				entries = append(entries, string(data))
			} else {
				if len(validation.IsDNS1123Label(e.InterfaceRequest)) != 0 {
					return "", fmt.Errorf("interface name %q requires a JSON Multus annotation", e.InterfaceRequest)
				}
				entries = append(entries, e.Namespace+"/"+e.Name+"@"+e.InterfaceRequest)
			}
		}
		if i == len(existing) {
			break
		}
		name := interfaceUpdates[i]
		if jsonFormat {
			if name != "" {
				// Keep IPAM parameters and extension fields when pinning a manual interface.
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(original[i], &fields); err != nil {
					return "", err
				}
				fields["interface"], _ = json.Marshal(name)
				data, err := json.Marshal(fields)
				if err != nil {
					return "", err
				}
				original[i] = data
			}
			entries = append(entries, string(original[i]))
		} else {
			if name != "" {
				if len(validation.IsDNS1123Label(name)) != 0 {
					return "", fmt.Errorf("interface name %q requires a JSON Multus annotation", name)
				}
				text[i] = strings.TrimSpace(text[i]) + "@" + name
			}
			entries = append(entries, text[i])
		}
	}
	value := strings.Join(entries, ",")
	if jsonFormat {
		value = "[" + value + "]"
	}
	return value, nil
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
	type selectionFields nadv1.NetworkSelectionElement
	var entries []*struct {
		selectionFields
		LegacyInterface string `json:"interfaceRequest"`
	}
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
		selection.InterfaceRequest = cmp.Or(selection.InterfaceRequest, selection.LegacyInterface)
		selections = append(selections, (*nadv1.NetworkSelectionElement)(&selection.selectionFields))
	}

	return selections, nil
}

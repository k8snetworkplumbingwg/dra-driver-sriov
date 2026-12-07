package v1alpha1

import (
	"strings"
	"testing"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
)

func TestVfConfigValidateStandaloneNADPairing(t *testing.T) {
	cfg := &VfConfig{NetAttachDefName: "net1"}
	err := cfg.Validate(string(consts.ConfigurationModeStandalone))
	if err == nil {
		t.Fatal("expected error when NAD namespace is missing")
	}

	cfg = &VfConfig{
		NetAttachDefName:      "net1",
		NetAttachDefNamespace: "admin",
	}
	if err := cfg.Validate(string(consts.ConfigurationModeStandalone)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestVfConfigValidateMultusPermissive(t *testing.T) {
	cfg := &VfConfig{NetAttachDefName: "net1"}
	if err := cfg.Validate(string(consts.ConfigurationModeMultus)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestVfConfigValidateUnsupportedMode(t *testing.T) {
	cfg := &VfConfig{}
	if err := cfg.Validate("UNKNOWN"); err == nil || !strings.Contains(err.Error(), `unsupported configuration mode "UNKNOWN"`) {
		t.Fatalf("expected unsupported configuration mode error, got %v", err)
	}
}

func TestVfConfigValidateInvalidFields(t *testing.T) {
	for description, test := range map[string]struct {
		inputConfig   *VfConfig
		expectedError string
	}{
		"nil config": {
			expectedError: "VfConfig is nil",
		},
		"driver path": {
			inputConfig:   &VfConfig{Driver: "../../vfio-pci"},
			expectedError: "driver must be a single identifier",
		},
		"invalid interface": {
			inputConfig:   &VfConfig{IfName: "net/1"},
			expectedError: "invalid Linux interface name",
		},
		"long interface": {
			inputConfig:   &VfConfig{IfName: "interface-name-too-long"},
			expectedError: "invalid Linux interface name",
		},
		"NUL in interface": {
			inputConfig:   &VfConfig{IfName: "net\x00"},
			expectedError: "invalid Linux interface name",
		},
		"namespace without name": {
			inputConfig:   &VfConfig{NetAttachDefNamespace: "admin"},
			expectedError: "netAttachDefNamespace requires netAttachDefName",
		},
		"invalid NAD namespace": {
			inputConfig:   &VfConfig{NetAttachDefName: "blue-net", NetAttachDefNamespace: "admin/other"},
			expectedError: "invalid netAttachDefNamespace",
		},
		"invalid NAD name": {
			inputConfig:   &VfConfig{NetAttachDefName: "bad/name"},
			expectedError: "invalid netAttachDefName",
		},
	} {
		t.Run(description, func(t *testing.T) {
			if err := test.inputConfig.Validate(string(consts.ConfigurationModeMultus)); err == nil || !strings.Contains(err.Error(), test.expectedError) {
				t.Fatalf("expected error containing %q, got %v", test.expectedError, err)
			}
		})
	}
}

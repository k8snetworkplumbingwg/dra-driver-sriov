package types

import (
	"encoding/json"

	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager/checksum"
)

// NewCheckpointForTest creates an empty legacy checkpoint for migration tests.
func NewCheckpointForTest() *Checkpoint {
	return &Checkpoint{V1: &CheckpointV1{
		PreparedClaimsByPodUID: make(PreparedClaimsByPodUID),
	}}
}

// MarshalCheckpointForTest encodes a legacy checkpoint without modifying the fixture.
func MarshalCheckpointForTest(cp *Checkpoint) ([]byte, error) {
	fixture := *cp
	fixture.Checksum = 0
	body, err := json.Marshal(fixture)
	if err != nil {
		return nil, err
	}
	fixture.Checksum = checksum.New(body)
	return json.Marshal(fixture)
}

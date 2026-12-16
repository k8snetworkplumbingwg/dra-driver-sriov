/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package types

import (
	"context"
	"fmt"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// NADCache reads and caches the NADs referenced by one reconciliation pass.
type NADCache struct {
	reader client.Reader
	nads   map[client.ObjectKey]*nadv1.NetworkAttachmentDefinition
}

// NewNADCache starts a cache for a single reconciliation pass.
func NewNADCache(reader client.Reader) *NADCache {
	return &NADCache{reader: reader, nads: map[client.ObjectKey]*nadv1.NetworkAttachmentDefinition{}}
}

// Get returns the NAD for key and fetches it from the API server on a cache miss.
func (c *NADCache) Get(ctx context.Context, key client.ObjectKey) (*nadv1.NetworkAttachmentDefinition, error) {
	if n := c.nads[key]; n != nil {
		return n, nil
	}

	n := &nadv1.NetworkAttachmentDefinition{}
	if err := c.reader.Get(ctx, key, n); err != nil {
		return nil, fmt.Errorf("get NAD %s: %w", key, err)
	}

	c.nads[key] = n
	return n, nil
}

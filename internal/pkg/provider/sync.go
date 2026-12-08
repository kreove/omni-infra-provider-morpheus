// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"fmt"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"go.uber.org/zap"

	"github.com/kreove/omni-infra-provider-morpheus/internal/pkg/provider/meta"
)

// syncInterval is how often provisioned machines' Morpheus health checks and
// Apps are brought up to date. Each pass costs a few Morpheus reads per
// machine.
const syncInterval = 5 * time.Minute

// RunSync keeps provisioned machines' health checks, and each cluster's App
// when enabled, in place until ctx is done.
//
// st is an Omni state readable by this provider's service account. It is
// separate from the infra provider runtime's own, which is not exposed.
func (p *Provisioner) RunSync(ctx context.Context, logger *zap.Logger, st state.State) {
	ticker := time.NewTicker(syncInterval)
	defer ticker.Stop()

	for {
		if err := p.syncHealthChecks(ctx, logger, st); err != nil && ctx.Err() == nil {
			logger.Warn("failed to sync Morpheus health checks", zap.Error(err))
		}

		if p.clusterApps {
			if err := p.syncApps(ctx, logger, st); err != nil && ctx.Err() == nil {
				logger.Warn("failed to sync Morpheus apps", zap.Error(err))
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// provisionedRequests lists this provider's Machine Requests that Omni reports
// provisioned. Requests still provisioning are the provisioning steps' to
// handle.
func provisionedRequests(ctx context.Context, st state.State) ([]*infra.MachineRequest, error) {
	byProvider := state.WithLabelQuery(resource.LabelEqual(omni.LabelInfraProviderID, meta.ProviderID))

	requests, err := safe.ReaderListAll[*infra.MachineRequest](ctx, st, byProvider)
	if err != nil {
		return nil, fmt.Errorf("failed to list machine requests: %w", err)
	}

	statuses, err := safe.ReaderListAll[*infra.MachineRequestStatus](ctx, st)
	if err != nil {
		return nil, fmt.Errorf("failed to list machine request statuses: %w", err)
	}

	provisioned := map[string]bool{}

	for status := range statuses.All() {
		provisioned[status.Metadata().ID()] = status.TypedSpec().Value.Stage == specs.MachineRequestStatusSpec_PROVISIONED
	}

	result := make([]*infra.MachineRequest, 0, requests.Len())

	for request := range requests.All() {
		if provisioned[request.Metadata().ID()] {
			result = append(result, request)
		}
	}

	return result, nil
}

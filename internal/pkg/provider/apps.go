// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"go.uber.org/zap"
)

const (
	// Omni names a cluster's machine sets "<cluster>-control-planes" and
	// "<cluster>-workers"; any further worker set is "<cluster>-<name>". The
	// machine request sets that create a set's machines share its name.
	controlPlanesTier = "control-planes"
	workersTier       = "workers"

	appDescription = "Talos cluster managed by Sidero Omni"
)

// SetClusterApps sets whether each cluster's machines are grouped into a
// Morpheus App.
func (p *Provisioner) SetClusterApps(enabled bool) {
	p.clusterApps = enabled
}

// clusterTier is where a machine request set's machines belong in Morpheus.
type clusterTier struct {
	cluster string
	tier    string
}

// splitRequestSets works out the cluster and tier of each machine request set
// from its name.
//
// The provider can read Machine Requests and nothing that names the cluster
// outright, so the name is all there is to go on. The control plane and
// worker sets name every cluster by their fixed suffixes; any other set is
// matched against those clusters, longest first, so "prod-gpu" in a fleet
// with clusters "prod" and "prod-gpu" is not mistaken for prod's tier "gpu".
// A set that matches no cluster is left out.
func splitRequestSets(sets []string) map[string]clusterTier {
	clusters := map[string]bool{}

	for _, set := range sets {
		for _, suffix := range []string{controlPlanesTier, workersTier} {
			if cluster, ok := strings.CutSuffix(set, "-"+suffix); ok && cluster != "" {
				clusters[cluster] = true
			}
		}
	}

	longestFirst := make([]string, 0, len(clusters))
	for cluster := range clusters {
		longestFirst = append(longestFirst, cluster)
	}

	sort.Slice(longestFirst, func(i, j int) bool { return len(longestFirst[i]) > len(longestFirst[j]) })

	split := map[string]clusterTier{}

	for _, set := range sets {
		for _, cluster := range longestFirst {
			if tier, ok := strings.CutPrefix(set, cluster+"-"); ok && tier != "" {
				split[set] = clusterTier{cluster: cluster, tier: tier}

				break
			}
		}
	}

	return split
}

// syncApps keeps one Morpheus App per cluster, with a tier per machine set,
// holding exactly that cluster's provisioned machines.
//
// Morpheus keeps a monitoring app beside each App, whose check groups follow
// the App's instances, so with health checks in place a cluster's overall
// health comes for free.
//
// Only Apps labelled omni-managed are touched. An App of the same name that
// someone else made is reported and left alone, and an App is only deleted
// once its cluster is gone and Morpheus reports it empty.
func (p *Provisioner) syncApps(ctx context.Context, logger *zap.Logger, st state.State) error {
	requests, err := provisionedRequests(ctx, st)
	if err != nil {
		return err
	}

	setOf := map[string]string{}

	var sets []string

	for _, request := range requests {
		set, ok := request.Metadata().Labels().Get(omni.LabelMachineRequestSet)
		if !ok {
			continue
		}

		setOf[request.Metadata().ID()] = set
		sets = append(sets, set)
	}

	split := splitRequestSets(sets)

	// cluster -> machine -> tier
	wanted := map[string]map[string]string{}

	for machine, set := range setOf {
		where, ok := split[set]
		if !ok {
			logger.Warn("cannot tell which cluster a machine request set belongs to, so its machines are in no app", zap.String("machine_request_set", set))

			continue
		}

		if wanted[where.cluster] == nil {
			wanted[where.cluster] = map[string]string{}
		}

		wanted[where.cluster][machine] = where.tier
	}

	apps, err := p.client.ListApps(ctx)
	if err != nil {
		return fmt.Errorf("failed to list Morpheus apps: %w", err)
	}

	managed := map[string]App{}
	foreign := map[string]bool{}

	for _, app := range apps {
		if slices.Contains(app.Labels, managedLabel) {
			managed[app.Name] = app
		} else {
			foreign[app.Name] = true
		}
	}

	var synced, failed int

	clusters := make([]string, 0, len(wanted))
	for cluster := range wanted {
		clusters = append(clusters, cluster)
	}

	sort.Strings(clusters)

	for _, cluster := range clusters {
		app, exists := managed[cluster]

		if !exists && foreign[cluster] {
			logger.Warn("a Morpheus app with the cluster's name exists but was not made by this provider; leaving it alone",
				zap.String("cluster", cluster))

			failed++

			continue
		}

		if err = p.syncClusterApp(ctx, logger, cluster, wanted[cluster], app, exists); err != nil {
			if isUnauthorized(err) {
				return errMorpheusCredentials(err)
			}

			logger.Warn("failed to sync the cluster's Morpheus app", zap.String("cluster", cluster), zap.Error(err))

			failed++

			continue
		}

		synced++
	}

	removed := p.removeEmptyApps(ctx, logger, managed, wanted)

	logger.Info(
		"synced Morpheus apps",
		zap.Int("clusters", len(wanted)),
		zap.Int("synced", synced),
		zap.Int("failed", failed),
		zap.Int("removed", removed),
	)

	return ctx.Err()
}

// syncClusterApp brings one cluster's App in line with its machines.
func (p *Provisioner) syncClusterApp(
	ctx context.Context,
	logger *zap.Logger,
	cluster string,
	machines map[string]string,
	app App,
	exists bool,
) error {
	// instance ID -> tier, for the machines Morpheus has an instance for.
	wantedTier := map[int]string{}

	var first *Instance

	names := make([]string, 0, len(machines))
	for machine := range machines {
		names = append(names, machine)
	}

	sort.Strings(names)

	for _, machine := range names {
		instance, err := p.findInstance(ctx, machine)
		if err != nil {
			// Without every instance in hand, an instance missing from the
			// wanted set could be one that merely failed to look up, so
			// nothing is removed from the App this pass.
			return fmt.Errorf("failed to look up machine %q: %w", machine, err)
		}

		if instance == nil {
			continue
		}

		if first == nil {
			first = instance
		}

		wantedTier[instance.ID] = machines[machine]
	}

	if first == nil {
		return nil
	}

	if !exists {
		created, err := p.client.CreateApp(ctx, cluster, appDescription, []string{managedLabel}, first.Group.ID, first.Cloud.ID)
		if err != nil {
			return fmt.Errorf("failed to create Morpheus app %q: %w", cluster, err)
		}

		logger.Info("created Morpheus app for the cluster", zap.String("cluster", cluster), zap.Int("id", created.ID))

		app = *created
	}

	// The list leaves the tiers out; only a single read has them.
	current, err := p.client.GetApp(ctx, app.ID)
	if err != nil {
		return fmt.Errorf("failed to read Morpheus app %q: %w", cluster, err)
	}

	members := current.Members()

	ids := make([]int, 0, len(wantedTier))
	for id := range wantedTier {
		ids = append(ids, id)
	}

	sort.Ints(ids)

	for _, id := range ids {
		tier := wantedTier[id]

		currentTier, isMember := members[id]
		if isMember && currentTier == tier {
			continue
		}

		if isMember {
			if err = p.client.RemoveAppInstance(ctx, app.ID, id); err != nil {
				return fmt.Errorf("failed to move instance %d out of tier %q: %w", id, currentTier, err)
			}
		}

		if err = p.client.AddAppInstance(ctx, app.ID, id, tier); err != nil {
			return fmt.Errorf("failed to add instance %d to tier %q: %w", id, tier, err)
		}

		logger.Info("added machine to the cluster's Morpheus app", zap.String("cluster", cluster), zap.Int("instance_id", id), zap.String("tier", tier))
	}

	for id := range members {
		if _, ok := wantedTier[id]; ok {
			continue
		}

		// A machine that was deprovisioned or replaced. Morpheus may already
		// have dropped a deleted instance; that is the outcome wanted.
		if err = p.client.RemoveAppInstance(ctx, app.ID, id); err != nil && !IsNotFound(err) {
			return fmt.Errorf("failed to remove instance %d: %w", id, err)
		}

		logger.Info("removed machine from the cluster's Morpheus app", zap.String("cluster", cluster), zap.Int("instance_id", id))
	}

	return nil
}

// removeEmptyApps deletes the provider's Apps whose cluster is gone, once
// Morpheus reports them empty. An App that still holds instances is left for
// a later pass: deleting one is only safe when there is nothing in it.
func (p *Provisioner) removeEmptyApps(ctx context.Context, logger *zap.Logger, managed map[string]App, wanted map[string]map[string]string) int {
	removed := 0

	for name, app := range managed {
		if _, ok := wanted[name]; ok {
			continue
		}

		current, err := p.client.GetApp(ctx, app.ID)
		if err != nil {
			logger.Warn("failed to read a Morpheus app whose cluster is gone", zap.String("app", name), zap.Error(err))

			continue
		}

		if current.InstanceCount != 0 || len(current.Members()) != 0 {
			continue
		}

		if err = p.client.DeleteApp(ctx, app.ID); err != nil {
			logger.Warn("failed to delete an empty Morpheus app", zap.String("app", name), zap.Error(err))

			continue
		}

		logger.Info("deleted the Morpheus app of a cluster that is gone", zap.String("app", name), zap.Int("id", app.ID))

		removed++
	}

	return removed
}

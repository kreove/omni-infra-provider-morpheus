// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"go.uber.org/zap"
	"go.yaml.in/yaml/v4"

	"github.com/kreove/omni-infra-provider-morpheus/internal/pkg/provider/data"
	"github.com/kreove/omni-infra-provider-morpheus/internal/pkg/provider/meta"
)

const (
	// talosAPIPort is apid, which every Talos node serves from early boot,
	// maintenance mode included. A TCP connect to it says the OS is up; it
	// says nothing about Kubernetes, which Omni already reports on.
	talosAPIPort = 50000

	// healthCheckInterval matches the default Morpheus gives a socket check.
	healthCheckInterval = time.Minute

	// healthCheckAddressGracePeriod is how long after a VM is created
	// provisioning waits for Morpheus to learn its address.
	//
	// The address comes from the QEMU guest agent, which starts once Talos has
	// booted, so on a cluster with the extension it appears within a minute or
	// two. On a cluster without it, it never appears, and the machine must not
	// be held in provisioning for want of a health check.
	healthCheckAddressGracePeriod = 10 * time.Minute

	healthCheckSuffix = " talos-apid"

	// healthCheckSyncInterval is how often provisioned machines' checks are
	// brought up to date. Each pass costs a few Morpheus reads per machine.
	healthCheckSyncInterval = 5 * time.Minute
)

// healthCheckName names a machine's health check. The name is how the check is
// found again: on a later reconcile, and on deprovision, which has to remove it
// because Morpheus does not delete a check it did not create with the instance.
func healthCheckName(machine string) string {
	return machine + healthCheckSuffix
}

// buildHealthCheckPayload renders the socket check for a machine.
//
// Incidents and severity match the agent check Morpheus would otherwise have
// created, so a machine that stops answering is reported the same way. That
// includes a reboot during a Talos upgrade, if it outlasts the recheck.
func buildHealthCheckPayload(machine, address string) map[string]any {
	return map[string]any{
		"name":           healthCheckName(machine),
		"description":    "Talos API (apid) reachable. Managed by the Omni infrastructure provider.",
		"checkType":      map[string]any{"code": "socketCheck"},
		"checkInterval":  healthCheckInterval.Milliseconds(),
		"inUptime":       true,
		"severity":       "critical",
		"createIncident": true,
		"config": map[string]any{
			"host": address,
			"port": strconv.Itoa(talosAPIPort),
			// Required by Morpheus. Left empty, the check passes on connect.
			"send":          "",
			"responseMatch": "",
		},
	}
}

// ensureHealthCheck is the provisioning step's half of health checks: it holds
// a new machine's request open, for a while, until Morpheus knows the address
// the check needs.
//
// Omni never runs a provisioning step again once a machine is provisioned, so
// everything after that -- a machine whose address arrived late, an address
// that changed, a machine created before health checks existed -- is left to
// syncHealthChecks.
func (p *Provisioner) ensureHealthCheck(ctx context.Context, logger *zap.Logger, machine string, instance *Instance) error {
	applied, err := p.applyHealthCheck(ctx, logger, machine, instance)
	if err != nil || applied {
		return err
	}

	if !instance.DateCreated.IsZero() && time.Since(instance.DateCreated) < healthCheckAddressGracePeriod {
		logger.Info(
			"waiting for Morpheus to learn the machine's address for its health check",
			zap.String("name", instance.Name),
			zap.Int("id", instance.ID),
		)

		return provision.NewRetryInterval(30 * time.Second)
	}

	logger.Warn(
		"Morpheus does not know the machine's address, so it has no health check yet; "+
			"add the siderolabs/qemu-guest-agent extension to the cluster",
		zap.String("name", instance.Name),
		zap.Int("id", instance.ID),
	)

	return nil
}

// applyHealthCheck gives a machine a health check the Morpheus appliance runs
// itself, and makes it the only check in the instance's check group. It
// reports false, and does nothing, when Morpheus does not know the machine's
// address.
//
// Morpheus creates an agent check for every VM it provisions, and only the
// Morpheus agent can run it. Talos cannot run the agent, so that check never
// runs and the instance's Health stays Unknown -- for as long as the check is
// in the group, whatever else is added beside it. It is taken out of the group,
// not deleted, since it belongs to the instance and goes when the instance does.
func (p *Provisioner) applyHealthCheck(ctx context.Context, logger *zap.Logger, machine string, instance *Instance) (bool, error) {
	address := instance.IPAddress()
	if address == "" {
		return false, nil
	}

	check, err := p.syncHealthCheck(ctx, logger, machine, address)
	if err != nil {
		return false, err
	}

	group, err := p.client.FindCheckGroupForInstance(ctx, instance)
	if err != nil {
		return false, fmt.Errorf("failed to find the check group for Morpheus instance %q: %w", instance.Name, err)
	}

	if group == nil {
		// The check still runs and raises incidents; it just does not drive
		// the instance's Health. Nothing here can create the group, so this
		// is reported rather than retried.
		logger.Warn(
			"Morpheus has no check group for the instance, so its health check does not set its Health",
			zap.String("name", instance.Name),
			zap.Int("id", instance.ID),
		)

		return true, nil
	}

	if slices.Equal(group.Checks, []int{check.ID}) {
		return true, nil
	}

	if err = p.client.SetCheckGroupChecks(ctx, group.ID, []int{check.ID}); err != nil {
		return false, fmt.Errorf("failed to set the health check on Morpheus instance %q: %w", instance.Name, err)
	}

	logger.Info(
		"set the machine's Morpheus health check",
		zap.String("name", instance.Name),
		zap.Int("check_id", check.ID),
		zap.Int("group_id", group.ID),
		zap.Ints("replaced_checks", group.Checks),
	)

	return true, nil
}

// RunHealthCheckSync keeps provisioned machines' health checks in place until
// ctx is done.
//
// st is an Omni state readable by this provider's service account. It is
// separate from the infra provider runtime's own, which is not exposed.
func (p *Provisioner) RunHealthCheckSync(ctx context.Context, logger *zap.Logger, st state.State) {
	ticker := time.NewTicker(healthCheckSyncInterval)
	defer ticker.Stop()

	for {
		if err := p.syncHealthChecks(ctx, logger, st); err != nil && ctx.Err() == nil {
			logger.Warn("failed to sync Morpheus health checks", zap.Error(err))
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// syncHealthChecks makes one pass over this provider's provisioned machines,
// applying health checks where they are enabled and Morpheus knows the
// machine's address.
//
// Provisioning applies a check once, at creation. This pass is what reaches a
// machine afterwards: one created before health checks existed, one whose
// guest agent came up after provisioning gave up waiting, or one whose
// address has changed. A failure on one machine is logged and the pass moves
// on, so a single broken VM cannot hold the rest back -- unless Morpheus
// rejected the provider's credentials, which no other machine would get past
// either. That ends the pass with one error rather than one warning per
// machine, which with a dead token was 27 identical warnings every five
// minutes.
//
// Each pass that runs to the end logs one summary line.
func (p *Provisioner) syncHealthChecks(ctx context.Context, logger *zap.Logger, st state.State) error {
	byProvider := state.WithLabelQuery(resource.LabelEqual(omni.LabelInfraProviderID, meta.ProviderID))

	requests, err := safe.ReaderListAll[*infra.MachineRequest](ctx, st, byProvider)
	if err != nil {
		return fmt.Errorf("failed to list machine requests: %w", err)
	}

	statuses, err := safe.ReaderListAll[*infra.MachineRequestStatus](ctx, st)
	if err != nil {
		return fmt.Errorf("failed to list machine request statuses: %w", err)
	}

	provisioned := map[string]bool{}

	for status := range statuses.All() {
		provisioned[status.Metadata().ID()] = status.TypedSpec().Value.Stage == specs.MachineRequestStatusSpec_PROVISIONED
	}

	var machines, enabled, applied, noAddress, notRunning, failed int

	for request := range requests.All() {
		machine := request.Metadata().ID()

		// Requests still provisioning are the provisioning step's to handle.
		if !provisioned[machine] {
			continue
		}

		machines++

		var providerData data.Data
		if err = yaml.Unmarshal([]byte(request.TypedSpec().Value.ProviderData), &providerData); err != nil {
			logger.Warn("failed to read provider data for a health check", zap.String("name", machine), zap.Error(err))

			failed++

			continue
		}

		if !p.healthCheckEnabled(providerData) {
			continue
		}

		enabled++

		instance, findErr := p.findInstance(ctx, machine)
		if findErr != nil {
			if isUnauthorized(findErr) {
				return errMorpheusCredentials(findErr)
			}

			logger.Warn("failed to look up the machine for its health check", zap.String("name", machine), zap.Error(findErr))

			failed++

			continue
		}

		if instance == nil || instance.Status != instanceStatusRunning {
			notRunning++

			continue
		}

		ok, applyErr := p.applyHealthCheck(ctx, logger, machine, instance)

		switch {
		case applyErr != nil && isUnauthorized(applyErr):
			return errMorpheusCredentials(applyErr)
		case applyErr != nil:
			logger.Warn("failed to apply the machine's health check", zap.String("name", machine), zap.Error(applyErr))

			failed++
		case ok:
			applied++
		default:
			noAddress++
		}
	}

	if err = ctx.Err(); err != nil {
		return err
	}

	logger.Info(
		"synced Morpheus health checks",
		zap.Int("machines", machines),
		zap.Int("enabled", enabled),
		zap.Int("checked", applied),
		zap.Int("no_address", noAddress),
		zap.Int("not_running", notRunning),
		zap.Int("failed", failed),
	)

	return nil
}

// errMorpheusCredentials says what to fix when Morpheus rejects the provider.
func errMorpheusCredentials(err error) error {
	return fmt.Errorf(
		"Morpheus rejected the provider's credentials, so no health checks were synced; "+
			"check MORPHEUS_TOKEN, or MORPHEUS_USERNAME and MORPHEUS_PASSWORD: %w",
		err,
	)
}

// syncHealthCheck creates the machine's check, or points an existing one at
// the machine's current address.
func (p *Provisioner) syncHealthCheck(ctx context.Context, logger *zap.Logger, machine, address string) (*MonitoringCheck, error) {
	name := healthCheckName(machine)
	payload := buildHealthCheckPayload(machine, address)

	checks, err := p.client.ListChecksByName(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("failed to query Morpheus health check %q: %w", name, err)
	}

	switch len(checks) {
	case 0:
		check, createErr := p.client.CreateCheck(ctx, payload)
		if createErr != nil {
			return nil, fmt.Errorf("failed to create Morpheus health check %q: %w", name, createErr)
		}

		logger.Info("created Morpheus health check", zap.String("name", name), zap.Int("id", check.ID), zap.String("address", address))

		return check, nil
	case 1:
		check := &checks[0]

		if check.Config.Host == address && check.Config.Port == strconv.Itoa(talosAPIPort) {
			return check, nil
		}

		if err = p.client.UpdateCheck(ctx, check.ID, payload); err != nil {
			return nil, fmt.Errorf("failed to update Morpheus health check %q: %w", name, err)
		}

		logger.Info(
			"updated Morpheus health check",
			zap.String("name", name),
			zap.Int("id", check.ID),
			zap.String("old_address", check.Config.Host),
			zap.String("address", address),
		)

		return check, nil
	default:
		return nil, fmt.Errorf("multiple Morpheus health checks are named %q", name)
	}
}

// removeHealthCheck deletes a machine's health check, if it has one.
//
// It runs whether or not the Machine Class enabled health checks: deprovision
// is not handed the Machine Class, and a lookup that finds nothing costs one
// request.
func (p *Provisioner) removeHealthCheck(ctx context.Context, logger *zap.Logger, machine string) error {
	name := healthCheckName(machine)

	checks, err := p.client.ListChecksByName(ctx, name)
	if err != nil {
		return fmt.Errorf("failed to query Morpheus health check %q: %w", name, err)
	}

	for _, check := range checks {
		if err = p.client.DeleteCheck(ctx, check.ID); err != nil && !IsNotFound(err) {
			return fmt.Errorf("failed to delete Morpheus health check %q: %w", name, err)
		}

		logger.Info("deleted Morpheus health check", zap.String("name", name), zap.Int("id", check.ID))
	}

	return nil
}

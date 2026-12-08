// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/cosi-project/runtime/pkg/state/impl/namespaced"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/kreove/omni-infra-provider-morpheus/internal/pkg/provider/data"
	"github.com/kreove/omni-infra-provider-morpheus/internal/pkg/provider/meta"
)

// checkServer stands in for Morpheus's monitoring check and check group
// endpoints, and records every write so a test can assert on what was sent.
type checkServer struct {
	mu        sync.Mutex
	checks    []map[string]any // GET /api/monitoring/checks result, before name filtering
	groups    []map[string]any // GET /api/monitoring/groups result
	instances []map[string]any // GET /api/instances result, before name filtering
	nextID    int
	writes    []string
	bodies    map[string]map[string]any // last body per "METHOD path"
	// rejectToken answers every request as Morpheus does a dead token.
	rejectToken bool
	requests    int
}

func newCheckServer(t *testing.T) (*checkServer, *Provisioner) {
	t.Helper()

	s := &checkServer{nextID: 79, bodies: map[string]map[string]any{}}

	server := httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(server.Close)

	client, err := NewClient(ClientConfig{Endpoint: server.URL, Token: "t"})
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}

	return s, NewProvisioner(client, nil, "")
}

func (s *checkServer) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.requests++

	if s.rejectToken {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]any{"error": "invalid_token", "error_description": "Invalid access token"})

		return
	}

	if r.Method != http.MethodGet {
		key := r.Method + " " + r.URL.Path
		s.writes = append(s.writes, key)

		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.bodies[key] = body
	}

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/monitoring/checks":
		json.NewEncoder(w).Encode(map[string]any{"checks": s.checks})
	case r.Method == http.MethodPost && r.URL.Path == "/api/monitoring/checks":
		id := s.nextID
		s.nextID++
		json.NewEncoder(w).Encode(map[string]any{"success": true, "check": map[string]any{"id": id}})
	case r.Method == http.MethodGet && r.URL.Path == "/api/monitoring/groups":
		json.NewEncoder(w).Encode(map[string]any{"checkGroups": s.groups})
	case r.Method == http.MethodGet && r.URL.Path == "/api/instances":
		json.NewEncoder(w).Encode(map[string]any{"instances": s.instances})
	default:
		json.NewEncoder(w).Encode(map[string]any{"success": true})
	}
}

func (s *checkServer) wrote() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.writes)
}

func (s *checkServer) body(key string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.bodies[key]
}

func runningInstance(address string) *Instance {
	return &Instance{
		ID:             450,
		Name:           "talos-1",
		Status:         instanceStatusRunning,
		ConnectionInfo: []ConnectionInfo{{IP: address}},
		DateCreated:    time.Now().Add(-time.Hour),
	}
}

func agentCheckGroup() map[string]any {
	return map[string]any{"id": 55, "instance": map[string]any{"id": 450, "name": "talos-1"}, "checks": []int{56}}
}

func TestInstanceDecodesAddressAndCreationDate(t *testing.T) {
	raw := `{"id":450,"name":"talos-1","dateCreated":"2026-09-16T20:19:18.000Z",` +
		`"connectionInfo":[{"ip":"10.2.110.216","port":null,"name":null}]}`

	var instance Instance
	if err := json.Unmarshal([]byte(raw), &instance); err != nil {
		t.Fatalf("failed to decode instance: %v", err)
	}

	if got := instance.IPAddress(); got != "10.2.110.216" {
		t.Errorf("IPAddress() = %q, want 10.2.110.216", got)
	}

	if want := time.Date(2026, 9, 16, 20, 19, 18, 0, time.UTC); !instance.DateCreated.Equal(want) {
		t.Errorf("DateCreated = %v, want %v", instance.DateCreated, want)
	}
}

// Morpheus reports 0.0.0.0 for a guest it has no address for, which is every
// Talos VM without the guest agent. Treating that as an address would point
// the check at nothing.
func TestIPAddressIgnoresThePlaceholder(t *testing.T) {
	for _, infos := range [][]ConnectionInfo{nil, {{IP: ""}}, {{IP: "0.0.0.0"}}, {{IP: " "}}} {
		if got := (&Instance{ConnectionInfo: infos}).IPAddress(); got != "" {
			t.Errorf("IPAddress() for %v = %q, want empty", infos, got)
		}
	}

	if got := (&Instance{ConnectionInfo: []ConnectionInfo{{IP: "0.0.0.0"}, {IP: "10.0.0.5"}}}).IPAddress(); got != "10.0.0.5" {
		t.Errorf("IPAddress() = %q, want the first real address", got)
	}
}

func TestEnsureHealthCheckCreatesCheckAndReplacesAgentCheck(t *testing.T) {
	s, p := newCheckServer(t)
	s.groups = []map[string]any{agentCheckGroup()}

	if err := p.ensureHealthCheck(t.Context(), zap.NewNop(), "talos-1", runningInstance("10.2.110.216")); err != nil {
		t.Fatalf("ensureHealthCheck() = %v", err)
	}

	if want := []string{"POST /api/monitoring/checks", "PUT /api/monitoring/groups/55"}; !slices.Equal(s.wrote(), want) {
		t.Fatalf("writes = %v, want %v", s.wrote(), want)
	}

	check := s.body("POST /api/monitoring/checks")["check"].(map[string]any)
	config := check["config"].(map[string]any)

	if check["name"] != "talos-1 talos-apid" || check["checkType"].(map[string]any)["code"] != "socketCheck" {
		t.Errorf("unexpected check: %v", check)
	}

	if config["host"] != "10.2.110.216" || config["port"] != "50000" {
		t.Errorf("check targets %v:%v, want 10.2.110.216:50000", config["host"], config["port"])
	}

	if check["createIncident"] != true {
		t.Errorf("createIncident = %v, want true", check["createIncident"])
	}

	group := s.body("PUT /api/monitoring/groups/55")["checkGroup"].(map[string]any)
	if got := group["checks"].([]any); len(got) != 1 || got[0] != float64(79) {
		t.Errorf("group checks = %v, want only the new check", got)
	}
}

func TestEnsureHealthCheckIsIdempotent(t *testing.T) {
	s, p := newCheckServer(t)
	s.checks = []map[string]any{{"id": 79, "name": "talos-1 talos-apid", "config": map[string]any{"host": "10.2.110.216", "port": "50000"}}}
	s.groups = []map[string]any{{"id": 55, "instance": map[string]any{"id": 450}, "checks": []int{79}}}

	if err := p.ensureHealthCheck(t.Context(), zap.NewNop(), "talos-1", runningInstance("10.2.110.216")); err != nil {
		t.Fatalf("ensureHealthCheck() = %v", err)
	}

	if got := s.wrote(); len(got) != 0 {
		t.Errorf("writes = %v, want none", got)
	}
}

// A DHCP lease can change. The check must follow, and the update has to carry
// the whole check, because Morpheus resets whatever is left out.
func TestEnsureHealthCheckFollowsANewAddress(t *testing.T) {
	s, p := newCheckServer(t)
	s.checks = []map[string]any{{"id": 79, "name": "talos-1 talos-apid", "config": map[string]any{"host": "10.2.110.9", "port": "50000"}}}
	s.groups = []map[string]any{{"id": 55, "instance": map[string]any{"id": 450}, "checks": []int{79}}}

	if err := p.ensureHealthCheck(t.Context(), zap.NewNop(), "talos-1", runningInstance("10.2.110.216")); err != nil {
		t.Fatalf("ensureHealthCheck() = %v", err)
	}

	if want := []string{"PUT /api/monitoring/checks/79"}; !slices.Equal(s.wrote(), want) {
		t.Fatalf("writes = %v, want %v", s.wrote(), want)
	}

	check := s.body("PUT /api/monitoring/checks/79")["check"].(map[string]any)
	if check["config"].(map[string]any)["host"] != "10.2.110.216" {
		t.Errorf("updated check = %v, want the new address", check)
	}

	for _, field := range []string{"name", "checkType", "checkInterval", "createIncident", "severity", "inUptime"} {
		if _, ok := check[field]; !ok {
			t.Errorf("update omits %s; Morpheus would reset it", field)
		}
	}
}

func TestEnsureHealthCheckWaitsForAnAddress(t *testing.T) {
	s, p := newCheckServer(t)

	instance := runningInstance("0.0.0.0")
	instance.DateCreated = time.Now().Add(-time.Minute)

	err := p.ensureHealthCheck(t.Context(), zap.NewNop(), "talos-1", instance)

	var requeue *controller.RequeueError
	if !errors.As(err, &requeue) {
		t.Fatalf("ensureHealthCheck() = %v, want a retry", err)
	}

	if got := s.wrote(); len(got) != 0 {
		t.Errorf("writes = %v, want none", got)
	}
}

func TestHealthCheckEnabledFallsBackToTheProviderDefault(t *testing.T) {
	on, off := true, false

	for _, tc := range []struct {
		name         string
		value        *bool
		providerWide bool
		want         bool
	}{
		{"unset, default off", nil, false, false},
		{"unset, default on", nil, true, true},
		{"explicit on beats default off", &on, false, true},
		{"explicit off beats default on", &off, true, false},
	} {
		p := NewProvisioner(nil, nil, "")
		p.SetHealthCheckDefault(tc.providerWide)

		if got := p.healthCheckEnabled(data.Data{HealthCheck: tc.value}); got != tc.want {
			t.Errorf("%s: healthCheckEnabled() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A cluster without the guest agent never gives Morpheus an address. That
// costs the machine its health check, never its provisioning.
func TestEnsureHealthCheckGivesUpWithoutAnAddress(t *testing.T) {
	s, p := newCheckServer(t)

	if err := p.ensureHealthCheck(t.Context(), zap.NewNop(), "talos-1", runningInstance("0.0.0.0")); err != nil {
		t.Fatalf("ensureHealthCheck() = %v, want nil once the grace period is over", err)
	}

	if got := s.wrote(); len(got) != 0 {
		t.Errorf("writes = %v, want none", got)
	}
}

func TestEnsureHealthCheckWithoutACheckGroup(t *testing.T) {
	s, p := newCheckServer(t)
	// A group for another instance whose name contains this one's.
	s.groups = []map[string]any{{"id": 60, "instance": map[string]any{"id": 451, "name": "talos-10"}, "checks": []int{61}}}

	if err := p.ensureHealthCheck(t.Context(), zap.NewNop(), "talos-1", runningInstance("10.2.110.216")); err != nil {
		t.Fatalf("ensureHealthCheck() = %v", err)
	}

	if want := []string{"POST /api/monitoring/checks"}; !slices.Equal(s.wrote(), want) {
		t.Errorf("writes = %v, want only the check created and no other group touched", s.wrote())
	}
}

func TestEnsureHealthCheckRejectsDuplicateChecks(t *testing.T) {
	s, p := newCheckServer(t)
	s.checks = []map[string]any{
		{"id": 79, "name": "talos-1 talos-apid"},
		{"id": 80, "name": "talos-1 talos-apid"},
	}

	err := p.ensureHealthCheck(t.Context(), zap.NewNop(), "talos-1", runningInstance("10.2.110.216"))
	if err == nil || !strings.Contains(err.Error(), "multiple") {
		t.Fatalf("ensureHealthCheck() = %v, want a duplicate error", err)
	}
}

func TestRemoveHealthCheckDeletesOnlyExactMatches(t *testing.T) {
	s, p := newCheckServer(t)
	s.checks = []map[string]any{
		{"id": 79, "name": "talos-1 talos-apid"},
		{"id": 90, "name": "talos-10 talos-apid"},
	}

	if err := p.removeHealthCheck(t.Context(), zap.NewNop(), "talos-1"); err != nil {
		t.Fatalf("removeHealthCheck() = %v", err)
	}

	if want := []string{"DELETE /api/monitoring/checks/" + strconv.Itoa(79)}; !slices.Equal(s.wrote(), want) {
		t.Errorf("writes = %v, want %v", s.wrote(), want)
	}
}

// machineRequest stores a machine request, and its status at the given stage,
// in st as Omni would.
func machineRequest(t *testing.T, st state.State, id, providerID, providerData string, stage specs.MachineRequestStatusSpec_Stage) {
	t.Helper()

	request := infra.NewMachineRequest(id)
	request.Metadata().Labels().Set(omni.LabelInfraProviderID, providerID)
	request.TypedSpec().Value.ProviderData = providerData

	if err := st.Create(t.Context(), request); err != nil {
		t.Fatalf("failed to create machine request %s: %v", id, err)
	}

	status := infra.NewMachineRequestStatus(id)
	status.TypedSpec().Value.Stage = stage

	if err := st.Create(t.Context(), status); err != nil {
		t.Fatalf("failed to create machine request status %s: %v", id, err)
	}
}

func runningInstanceJSON(id int, name, address string) map[string]any {
	return map[string]any{
		"id": id, "name": name, "status": instanceStatusRunning,
		"connectionInfo": []map[string]any{{"ip": address}},
	}
}

// Machines created before health_check existed carry a copy of their Machine
// Class from back then, without the field. With the provider default on they
// get a check; a machine whose class turned checks off explicitly does not,
// and neither does one that is still provisioning or belongs to another
// provider.
func TestSyncHealthChecksBackfillsProvisionedMachines(t *testing.T) {
	s, p := newCheckServer(t)
	p.SetHealthCheckDefault(true)

	s.instances = []map[string]any{
		runningInstanceJSON(450, "old-machine", "10.2.110.216"),
		runningInstanceJSON(451, "opted-out", "10.2.110.215"),
		runningInstanceJSON(452, "still-provisioning", "10.2.110.214"),
		runningInstanceJSON(453, "not-ours", "10.2.110.213"),
	}
	s.groups = []map[string]any{{"id": 55, "instance": map[string]any{"id": 450}, "checks": []int{56}}}

	st := state.WrapCore(namespaced.NewState(inmem.Build))

	machineRequest(t, st, "old-machine", meta.ProviderID, "cloud:\n  name: hvm\n", specs.MachineRequestStatusSpec_PROVISIONED)
	machineRequest(t, st, "opted-out", meta.ProviderID, "health_check: false\n", specs.MachineRequestStatusSpec_PROVISIONED)
	machineRequest(t, st, "still-provisioning", meta.ProviderID, "", specs.MachineRequestStatusSpec_PROVISIONING)
	machineRequest(t, st, "not-ours", "xoa", "", specs.MachineRequestStatusSpec_PROVISIONED)

	if err := p.syncHealthChecks(t.Context(), zap.NewNop(), st); err != nil {
		t.Fatalf("syncHealthChecks() = %v", err)
	}

	if want := []string{"POST /api/monitoring/checks", "PUT /api/monitoring/groups/55"}; !slices.Equal(s.wrote(), want) {
		t.Fatalf("writes = %v, want only old-machine's check and group", s.wrote())
	}

	check := s.body("POST /api/monitoring/checks")["check"].(map[string]any)
	if check["name"] != "old-machine talos-apid" {
		t.Errorf("created check %v, want old-machine's", check["name"])
	}
}

func TestSyncHealthChecksSkipsEverythingWithTheDefaultOff(t *testing.T) {
	s, p := newCheckServer(t)
	s.instances = []map[string]any{runningInstanceJSON(450, "old-machine", "10.2.110.216")}

	st := state.WrapCore(namespaced.NewState(inmem.Build))
	machineRequest(t, st, "old-machine", meta.ProviderID, "cloud:\n  name: hvm\n", specs.MachineRequestStatusSpec_PROVISIONED)

	if err := p.syncHealthChecks(t.Context(), zap.NewNop(), st); err != nil {
		t.Fatalf("syncHealthChecks() = %v", err)
	}

	if got := s.wrote(); len(got) != 0 {
		t.Errorf("writes = %v, want none", got)
	}
}

// One machine Morpheus cannot handle must not stop the pass for the rest.
func TestSyncHealthChecksCarriesOnPastAFailure(t *testing.T) {
	s, p := newCheckServer(t)
	p.SetHealthCheckDefault(true)

	s.instances = []map[string]any{runningInstanceJSON(450, "talos-1", "10.2.110.216")}
	// Two checks with the machine's name is an error for that machine.
	s.checks = []map[string]any{{"id": 79, "name": "talos-1 talos-apid"}, {"id": 80, "name": "talos-1 talos-apid"}}

	st := state.WrapCore(namespaced.NewState(inmem.Build))
	machineRequest(t, st, "talos-1", meta.ProviderID, "", specs.MachineRequestStatusSpec_PROVISIONED)

	if err := p.syncHealthChecks(t.Context(), zap.NewNop(), st); err != nil {
		t.Fatalf("syncHealthChecks() = %v, want per-machine failures logged, not returned", err)
	}
}

// A dead token fails every machine the same way. The pass stops at the first
// and reports it once, instead of logging the same 401 for every machine.
func TestSyncHealthChecksStopsWhenMorpheusRejectsTheToken(t *testing.T) {
	s, p := newCheckServer(t)
	p.SetHealthCheckDefault(true)
	s.rejectToken = true

	st := state.WrapCore(namespaced.NewState(inmem.Build))
	machineRequest(t, st, "talos-1", meta.ProviderID, "", specs.MachineRequestStatusSpec_PROVISIONED)
	machineRequest(t, st, "talos-2", meta.ProviderID, "", specs.MachineRequestStatusSpec_PROVISIONED)
	machineRequest(t, st, "talos-3", meta.ProviderID, "", specs.MachineRequestStatusSpec_PROVISIONED)

	core, logs := observer.New(zap.InfoLevel)

	err := p.syncHealthChecks(t.Context(), zap.New(core), st)
	if !isUnauthorized(err) || !strings.Contains(err.Error(), "MORPHEUS_TOKEN") {
		t.Fatalf("syncHealthChecks() = %v, want a credentials error naming MORPHEUS_TOKEN", err)
	}

	s.mu.Lock()
	requests := s.requests
	s.mu.Unlock()

	if requests != 1 {
		t.Errorf("made %d Morpheus requests, want 1: the pass should stop at the first rejection", requests)
	}

	if logs.Len() != 0 {
		t.Errorf("logged %d entries, want none: the caller logs the returned error once", logs.Len())
	}
}

func TestSyncHealthChecksLogsASummary(t *testing.T) {
	s, p := newCheckServer(t)
	p.SetHealthCheckDefault(true)

	s.instances = []map[string]any{
		runningInstanceJSON(450, "with-address", "10.2.110.216"),
		runningInstanceJSON(451, "no-address", "0.0.0.0"),
	}
	s.groups = []map[string]any{{"id": 55, "instance": map[string]any{"id": 450}, "checks": []int{56}}}

	st := state.WrapCore(namespaced.NewState(inmem.Build))
	machineRequest(t, st, "with-address", meta.ProviderID, "", specs.MachineRequestStatusSpec_PROVISIONED)
	machineRequest(t, st, "no-address", meta.ProviderID, "", specs.MachineRequestStatusSpec_PROVISIONED)
	machineRequest(t, st, "opted-out", meta.ProviderID, "health_check: false\n", specs.MachineRequestStatusSpec_PROVISIONED)
	machineRequest(t, st, "gone", meta.ProviderID, "", specs.MachineRequestStatusSpec_PROVISIONED)

	core, logs := observer.New(zap.InfoLevel)

	if err := p.syncHealthChecks(t.Context(), zap.New(core), st); err != nil {
		t.Fatalf("syncHealthChecks() = %v", err)
	}

	summaries := logs.FilterMessage("synced Morpheus health checks").All()
	if len(summaries) != 1 {
		t.Fatalf("logged %d summaries, want 1", len(summaries))
	}

	got := summaries[0].ContextMap()
	for field, want := range map[string]int64{
		"machines": 4, "enabled": 3, "checked": 1, "no_address": 1, "not_running": 1, "failed": 0,
	} {
		if got[field] != want {
			t.Errorf("summary %s = %v, want %d", field, got[field], want)
		}
	}
}

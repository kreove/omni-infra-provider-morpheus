// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/cosi-project/runtime/pkg/state/impl/namespaced"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"go.uber.org/zap"

	"github.com/kreove/omni-infra-provider-morpheus/internal/pkg/provider/meta"
)

func TestSplitRequestSets(t *testing.T) {
	got := splitRequestSets([]string{
		"prod-control-planes", "prod-workers", "prod-gpu",
		"prod-gpu-control-planes", "prod-gpu-workers",
		"orphan-set",
	})

	want := map[string]clusterTier{
		"prod-control-planes":     {"prod", "control-planes"},
		"prod-workers":            {"prod", "workers"},
		"prod-gpu-control-planes": {"prod-gpu", "control-planes"},
		"prod-gpu-workers":        {"prod-gpu", "workers"},
		// "prod-gpu" names a cluster of its own, so the set "prod-gpu" is not
		// that cluster's tier but prod's: the longest cluster that is a
		// strict prefix wins.
		"prod-gpu": {"prod", "gpu"},
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("splitRequestSets() =\n%v\nwant\n%v", got, want)
	}
}

// appServer stands in for Morpheus's instance and App endpoints, holding the
// Apps as state so a sync's effect can be read back.
type appServer struct {
	mu        sync.Mutex
	instances map[string]int         // name -> id
	apps      map[int]*App           // id -> app
	members   map[int]map[int]string // app id -> instance id -> tier
	nextID    int
	writes    []string
	created   []map[string]any
}

func newAppServer(t *testing.T) (*appServer, *Provisioner) {
	t.Helper()

	s := &appServer{instances: map[string]int{}, apps: map[int]*App{}, members: map[int]map[int]string{}, nextID: 1}

	server := httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(server.Close)

	client, err := NewClient(ClientConfig{Endpoint: server.URL, Token: "t"})
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}

	p := NewProvisioner(client, nil, "")
	p.SetClusterApps(true)

	return s, p
}

func (s *appServer) app(id int) map[string]any {
	app := s.apps[id]
	tiers := map[string][]map[string]any{}

	for instance, tier := range s.members[id] {
		tiers[tier] = append(tiers[tier], map[string]any{"instance": map[string]any{"id": instance}})
	}

	var appTiers []map[string]any
	for tier, members := range tiers {
		appTiers = append(appTiers, map[string]any{"tier": map[string]any{"name": tier}, "appInstances": members})
	}

	return map[string]any{"id": app.ID, "name": app.Name, "labels": app.Labels, "instanceCount": len(s.members[id]), "appTiers": appTiers}
}

func (s *appServer) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)

	if r.Method != http.MethodGet {
		s.writes = append(s.writes, r.Method+" "+r.URL.Path)
	}

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/apps/"), "/")
	id, _ := strconv.Atoi(parts[0])

	switch {
	case r.URL.Path == "/api/instances":
		var found []map[string]any

		if iid, ok := s.instances[r.URL.Query().Get("name")]; ok {
			found = append(found, map[string]any{
				"id": iid, "name": r.URL.Query().Get("name"), "status": instanceStatusRunning,
				"group": map[string]any{"id": 3}, "cloud": map[string]any{"id": 5},
			})
		}

		json.NewEncoder(w).Encode(map[string]any{"instances": found})
	case r.Method == http.MethodGet && r.URL.Path == "/api/apps":
		var list []map[string]any

		for appID, app := range s.apps {
			list = append(list, map[string]any{"id": appID, "name": app.Name, "labels": app.Labels})
		}

		json.NewEncoder(w).Encode(map[string]any{"apps": list})
	case r.Method == http.MethodPost && r.URL.Path == "/api/apps":
		s.created = append(s.created, body)

		var labels []string
		for _, label := range body["labels"].([]any) {
			labels = append(labels, label.(string))
		}

		app := &App{ID: s.nextID, Name: body["name"].(string), Labels: labels}
		s.apps[app.ID] = app
		s.members[app.ID] = map[int]string{}
		s.nextID++

		json.NewEncoder(w).Encode(map[string]any{"success": true, "app": s.app(app.ID)})
	case r.Method == http.MethodGet:
		json.NewEncoder(w).Encode(map[string]any{"app": s.app(id)})
	case len(parts) == 2 && parts[1] == "add-instance":
		s.members[id][int(body["instanceId"].(float64))] = body["tierName"].(string)

		json.NewEncoder(w).Encode(map[string]any{"success": true})
	case len(parts) == 2 && parts[1] == "remove-instance":
		delete(s.members[id], int(body["instanceId"].(float64)))

		json.NewEncoder(w).Encode(map[string]any{"success": true})
	case r.Method == http.MethodDelete:
		if r.URL.Query().Get("removeInstances") != "off" {
			w.WriteHeader(http.StatusBadRequest)
		}

		delete(s.apps, id)

		json.NewEncoder(w).Encode(map[string]any{"success": true})
	}
}

func (s *appServer) state(appID int) map[int]string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.members[appID]
}

func (s *appServer) wrote() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.writes)
}

// requestInSet stores a provisioned machine request belonging to a machine
// request set.
func requestInSet(t *testing.T, st state.State, id, set string) {
	t.Helper()

	request := infra.NewMachineRequest(id)
	request.Metadata().Labels().Set(omni.LabelInfraProviderID, meta.ProviderID)
	request.Metadata().Labels().Set(omni.LabelMachineRequestSet, set)

	if err := st.Create(t.Context(), request); err != nil {
		t.Fatalf("failed to create machine request: %v", err)
	}

	status := infra.NewMachineRequestStatus(id)
	status.TypedSpec().Value.Stage = specs.MachineRequestStatusSpec_PROVISIONED

	if err := st.Create(t.Context(), status); err != nil {
		t.Fatalf("failed to create machine request status: %v", err)
	}
}

func TestSyncAppsCreatesOneAppPerClusterWithTiers(t *testing.T) {
	s, p := newAppServer(t)
	s.instances = map[string]int{"prod-control-planes-a": 451, "prod-workers-b": 450}

	st := state.WrapCore(namespaced.NewState(inmem.Build))
	requestInSet(t, st, "prod-control-planes-a", "prod-control-planes")
	requestInSet(t, st, "prod-workers-b", "prod-workers")

	if err := p.syncApps(t.Context(), zap.NewNop(), st); err != nil {
		t.Fatalf("syncApps() = %v", err)
	}

	if len(s.created) != 1 || s.created[0]["name"] != "prod" || s.created[0]["blueprintId"] != "existing" {
		t.Fatalf("created %v, want one app named prod from existing instances", s.created)
	}

	if labels := s.created[0]["labels"].([]any); len(labels) != 1 || labels[0] != managedLabel {
		t.Errorf("app labels = %v, want [%s]", labels, managedLabel)
	}

	if got, want := s.state(1), map[int]string{451: "control-planes", 450: "workers"}; !reflect.DeepEqual(got, want) {
		t.Errorf("app members = %v, want %v", got, want)
	}

	// A second pass finds everything in place and writes nothing.
	before := len(s.wrote())

	if err := p.syncApps(t.Context(), zap.NewNop(), st); err != nil {
		t.Fatalf("second syncApps() = %v", err)
	}

	if after := s.wrote(); len(after) != before {
		t.Errorf("second pass wrote %v, want nothing", after[before:])
	}
}

// A replaced machine leaves its old instance in the App until the sync takes
// it out; a deleted cluster leaves an App that is removed once empty, and
// only then.
func TestSyncAppsRemovesStaleMembersAndEmptyApps(t *testing.T) {
	s, p := newAppServer(t)
	s.instances = map[string]int{"prod-workers-new": 460}
	s.apps[1] = &App{ID: 1, Name: "prod", Labels: []string{managedLabel}}
	s.members[1] = map[int]string{450: "workers"}
	s.apps[2] = &App{ID: 2, Name: "gone", Labels: []string{managedLabel}}
	s.members[2] = map[int]string{}
	s.apps[3] = &App{ID: 3, Name: "gone-but-full", Labels: []string{managedLabel}}
	s.members[3] = map[int]string{470: "workers"}
	s.nextID = 4

	st := state.WrapCore(namespaced.NewState(inmem.Build))
	requestInSet(t, st, "prod-workers-new", "prod-workers")

	if err := p.syncApps(t.Context(), zap.NewNop(), st); err != nil {
		t.Fatalf("syncApps() = %v", err)
	}

	if got, want := s.state(1), map[int]string{460: "workers"}; !reflect.DeepEqual(got, want) {
		t.Errorf("prod members = %v, want %v", got, want)
	}

	s.mu.Lock()
	_, emptyLeft := s.apps[2]
	_, fullLeft := s.apps[3]
	s.mu.Unlock()

	if emptyLeft {
		t.Error("the empty app of a cluster that is gone was not deleted")
	}

	if !fullLeft {
		t.Error("an app still holding instances was deleted")
	}
}

func TestSyncAppsLeavesAnAppItDidNotMakeAlone(t *testing.T) {
	s, p := newAppServer(t)
	s.instances = map[string]int{"prod-workers-b": 450}
	s.apps[1] = &App{ID: 1, Name: "prod"}
	s.members[1] = map[int]string{999: "web"}
	s.nextID = 2

	st := state.WrapCore(namespaced.NewState(inmem.Build))
	requestInSet(t, st, "prod-workers-b", "prod-workers")

	if err := p.syncApps(t.Context(), zap.NewNop(), st); err != nil {
		t.Fatalf("syncApps() = %v", err)
	}

	if got := s.wrote(); len(got) != 0 {
		t.Errorf("writes = %v, want none against someone else's app", got)
	}
}

func TestSyncAppsIsOffByDefault(t *testing.T) {
	if NewProvisioner(nil, nil, "").clusterApps {
		t.Error("cluster apps are on by default")
	}
}

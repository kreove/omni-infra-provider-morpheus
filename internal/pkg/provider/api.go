// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// listPageSize is how many rows each listing request asks for. Morpheus
// paginates at 25 by default, which silently hides objects from a name lookup
// on any appliance with more than a handful of them.
const listPageSize = 250

// listPageLimit bounds how many pages a listing will walk, so a paging bug on
// either side cannot spin forever. 200 pages is 50,000 rows.
const listPageLimit = 200

// NamedObject is the identity subset shared by the Morpheus objects this
// provider resolves by ID or name.
type NamedObject struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Code string `json:"code"`

	// InstanceType is the library instance type a layout belongs to. Only
	// layouts report it; it is empty for every other object. It is what makes
	// the layout authoritative -- the instance type is read off the layout
	// rather than being resolved separately and used to find one.
	InstanceType ObjectRef `json:"instanceType"`

	// ProvisionType is the technology a layout provisions with, reported by
	// layouts and by service plans. It is how plans are narrowed to the ones
	// the chosen layout can actually use.
	ProvisionType ObjectRef `json:"provisionType"`
}

// ObjectRef is a Morpheus object referenced from inside another one.
type ObjectRef struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Code string `json:"code"`
}

// Instance is the subset of a Morpheus instance this provider acts on.
type Instance struct {
	ID     int    `json:"id"`
	UUID   string `json:"uuid"`
	Name   string `json:"name"`
	Status string `json:"status"`

	// StatusMessage and ErrorMessage are what Morpheus itself says about a
	// failed instance. Its UI prints both; the API returns them on the
	// instance, so they cost nothing extra to read.
	StatusMessage string `json:"statusMessage"`
	ErrorMessage  string `json:"errorMessage"`

	// ConnectionInfo is where Morpheus records the guest's address. On MVM it
	// is learned from the QEMU guest agent, so it stays at the placeholder
	// 0.0.0.0 on a Talos VM without the qemu-guest-agent extension.
	ConnectionInfo []ConnectionInfo `json:"connectionInfo"`
	DateCreated    time.Time        `json:"dateCreated"`

	// Group and Cloud are where the instance was provisioned. A cluster's
	// Morpheus App is created in its machines' group.
	Group ObjectRef `json:"group"`
	Cloud ObjectRef `json:"cloud"`
}

// ConnectionInfo is one address Morpheus reports for an instance.
type ConnectionInfo struct {
	IP string `json:"ip"`
}

// unknownAddress is what Morpheus reports for a guest whose address it has not
// learned.
const unknownAddress = "0.0.0.0"

// IPAddress returns the first address Morpheus knows for the instance, or ""
// when it knows none.
func (i *Instance) IPAddress() string {
	for _, info := range i.ConnectionInfo {
		ip := strings.TrimSpace(info.IP)
		if ip != "" && ip != unknownAddress {
			return ip
		}
	}

	return ""
}

// MonitoringCheck is the subset of a Morpheus monitoring check this provider
// acts on.
type MonitoringCheck struct {
	ID     int                   `json:"id"`
	Name   string                `json:"name"`
	Config MonitoringCheckConfig `json:"config"`
}

// MonitoringCheckConfig is a socket check's target. Morpheus stores the port
// as a string.
type MonitoringCheckConfig struct {
	Host string `json:"host"`
	Port string `json:"port"`
}

// CheckGroup is a Morpheus monitoring check group. Morpheus creates one per
// provisioned instance, and the instance's Health is the group's health.
type CheckGroup struct {
	ID       int       `json:"id"`
	Name     string    `json:"name"`
	Instance ObjectRef `json:"instance"`
	Checks   []int     `json:"checks"`
}

// Process is one entry in an instance's provisioning history: a step such as
// "provision" or "deploy", with the events that made it up.
type Process struct {
	ID          int    `json:"id"`
	ProcessType string `json:"processType"`
	DisplayName string `json:"displayName"`
	Status      string `json:"status"`
	Message     string `json:"message"`
	Error       string `json:"error"`
	Output      string `json:"output"`

	// Morpheus spells the event list two ways depending on version. Both are
	// decoded; AllEvents returns whichever was populated.
	Events        []ProcessEvent `json:"events"`
	ProcessEvents []ProcessEvent `json:"processEvents"`
}

// AllEvents returns the process's events under whichever key Morpheus used.
func (p Process) AllEvents() []ProcessEvent {
	if len(p.Events) > 0 {
		return p.Events
	}

	return p.ProcessEvents
}

// ProcessEvent is one step within a Process.
type ProcessEvent struct {
	DisplayName string `json:"displayName"`
	Status      string `json:"status"`
	Message     string `json:"message"`
	Error       string `json:"error"`
	Output      string `json:"output"`
}

// VirtualImage is the subset of a Morpheus virtual image this provider acts on.
type VirtualImage struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	ImageType string `json:"imageType"`
	Status    string `json:"status"`
	RawSize   int64  `json:"rawSize"`

	// Files are the image files Morpheus holds for this record. Morpheus
	// reports them beside the record rather than inside it, and only when a
	// single image is fetched by ID, so they are populated by GetVirtualImage
	// and absent from list results.
	Files []VirtualImageFile `json:"-"`
}

// VirtualImageFile is one file held for a virtual image.
//
// Only the name is relied on. The sizes are decoded as floats because
// Morpheus reports Size in fractional gigabytes (0.2169... for a Talos
// qcow2), and a stricter type here failed every cache lookup on a real
// appliance.
type VirtualImageFile struct {
	Name string `json:"name"`
	// ContentLength is the size in bytes; Size is the same in gigabytes,
	// and the only one of the two older appliances report.
	ContentLength float64 `json:"contentLength"`
	Size          float64 `json:"size"`
}

// HasFile reports whether Morpheus holds at least one file for the image.
//
// A record without a file is what an interrupted upload leaves behind. It
// looks complete from every other field -- name, status, even a size -- and
// provisioning from it fails with "Cloud files could not be found".
func (v *VirtualImage) HasFile() bool {
	if v == nil {
		return false
	}

	for _, file := range v.Files {
		if strings.TrimSpace(file.Name) != "" {
			return true
		}
	}

	return false
}

// ResourcePoolOption is one entry from the zonePools option source.
type ResourcePoolOption struct {
	ID           int    `json:"id"`
	Name         string `json:"name"`
	ProviderType string `json:"providerType"`
}

// Instance statuses Morpheus reports. Provisioning is asynchronous, so the
// provider polls these rather than blocking on the create call.
const (
	instanceStatusRunning      = "running"
	instanceStatusProvisioning = "provisioning"
	instanceStatusStopped      = "stopped"
	instanceStatusFailed       = "failed"
)

// ListInstancesByName returns instances whose name matches exactly.
//
// Morpheus's name filter is a substring match, so "talos-1" also returns
// "talos-10". The results are filtered down to exact matches here; without
// that, scaling a cluster past nine machines makes the provider believe a
// machine it has not created yet already exists.
func (c *Client) ListInstancesByName(ctx context.Context, name string) ([]Instance, error) {
	var result struct {
		Instances []Instance `json:"instances"`
	}

	if err := c.do(ctx, request{
		method: http.MethodGet,
		path:   "/api/instances",
		query:  url.Values{"name": {name}, "max": {itoa(listPageSize)}},
		out:    &result,
	}); err != nil {
		return nil, err
	}

	exact := make([]Instance, 0, 1)

	for _, instance := range result.Instances {
		if instance.Name == name {
			exact = append(exact, instance)
		}
	}

	return exact, nil
}

// GetInstance reads a single instance by ID.
func (c *Client) GetInstance(ctx context.Context, id int) (*Instance, error) {
	var result struct {
		Instance *Instance `json:"instance"`
	}

	if err := c.do(ctx, request{
		method: http.MethodGet,
		path:   "/api/instances/" + itoa(id),
		out:    &result,
	}); err != nil {
		return nil, err
	}

	if result.Instance == nil {
		return nil, fmt.Errorf("Morpheus returned no instance for ID %d", id)
	}

	return result.Instance, nil
}

// GetInstanceHistory returns an instance's provisioning history, newest last.
//
// This is where Morpheus records why a provision failed. The instance's own
// status message is often just "Provision failed"; the step that actually
// failed, and what it said, is in here.
func (c *Client) GetInstanceHistory(ctx context.Context, id int) ([]Process, error) {
	var result struct {
		Processes []Process `json:"processes"`
	}

	if err := c.do(ctx, request{
		method: http.MethodGet,
		path:   "/api/instances/" + itoa(id) + "/history",
		out:    &result,
	}); err != nil {
		return nil, err
	}

	return result.Processes, nil
}

// CreateInstance provisions a new instance and returns it.
func (c *Client) CreateInstance(ctx context.Context, payload map[string]any) (*Instance, error) {
	var result struct {
		Instance *Instance `json:"instance"`
	}

	if err := c.do(ctx, request{
		method: http.MethodPost,
		path:   "/api/instances",
		body:   payload,
		out:    &result,
	}); err != nil {
		return nil, err
	}

	if result.Instance == nil {
		return nil, fmt.Errorf("Morpheus accepted the instance request but returned no instance")
	}

	return result.Instance, nil
}

// StartInstance powers an instance on.
func (c *Client) StartInstance(ctx context.Context, id int) error {
	return c.do(ctx, request{
		method: http.MethodPut,
		path:   "/api/instances/" + itoa(id) + "/start",
	})
}

// StopInstance powers an instance off.
func (c *Client) StopInstance(ctx context.Context, id int) error {
	return c.do(ctx, request{
		method: http.MethodPut,
		path:   "/api/instances/" + itoa(id) + "/stop",
	})
}

// DeleteInstance removes an instance and its volumes.
//
// removeVolumes is required or the boot disk is left behind on the datastore,
// filling it up one deprovisioned machine at a time. force lets an instance
// that failed to provision be removed as well; without it Morpheus refuses to
// delete an instance stuck in an error state, which is exactly the instance an
// operator most needs to clear.
func (c *Client) DeleteInstance(ctx context.Context, id int) error {
	return c.do(ctx, request{
		method: http.MethodDelete,
		path:   "/api/instances/" + itoa(id),
		query: url.Values{
			"removeVolumes": {"true"},
			"force":         {"true"},
		},
	})
}

// ListVirtualImagesByName returns virtual images whose name matches exactly.
func (c *Client) ListVirtualImagesByName(ctx context.Context, name string) ([]VirtualImage, error) {
	var result struct {
		VirtualImages []VirtualImage `json:"virtualImages"`
	}

	if err := c.do(ctx, request{
		method: http.MethodGet,
		path:   "/api/virtual-images",
		query:  url.Values{"name": {name}, "max": {itoa(listPageSize)}},
		out:    &result,
	}); err != nil {
		return nil, err
	}

	exact := make([]VirtualImage, 0, 1)

	for _, image := range result.VirtualImages {
		if image.Name == name {
			exact = append(exact, image)
		}
	}

	return exact, nil
}

// GetVirtualImage reads a single virtual image by ID.
func (c *Client) GetVirtualImage(ctx context.Context, id int) (*VirtualImage, error) {
	// The file list sits next to the record, under a key that has changed
	// name across Morpheus versions; the CLI reads both, so this does too.
	var result struct {
		VirtualImage *VirtualImage      `json:"virtualImage"`
		CloudFiles   []VirtualImageFile `json:"cloudFiles"`
		Files        []VirtualImageFile `json:"files"`
	}

	if err := c.do(ctx, request{
		method: http.MethodGet,
		path:   "/api/virtual-images/" + itoa(id),
		out:    &result,
	}); err != nil {
		return nil, err
	}

	if result.VirtualImage == nil {
		return nil, fmt.Errorf("Morpheus returned no virtual image for ID %d", id)
	}

	result.VirtualImage.Files = result.CloudFiles
	if len(result.VirtualImage.Files) == 0 {
		result.VirtualImage.Files = result.Files
	}

	return result.VirtualImage, nil
}

// CreateVirtualImage registers a virtual image record, which the image file is
// then uploaded into.
func (c *Client) CreateVirtualImage(ctx context.Context, payload map[string]any) (*VirtualImage, error) {
	var result struct {
		VirtualImage *VirtualImage `json:"virtualImage"`
	}

	if err := c.do(ctx, request{
		method: http.MethodPost,
		path:   "/api/virtual-images",
		body:   map[string]any{"virtualImage": payload},
		out:    &result,
	}); err != nil {
		return nil, err
	}

	if result.VirtualImage == nil {
		return nil, fmt.Errorf("Morpheus accepted the virtual image but returned no record")
	}

	return result.VirtualImage, nil
}

// UploadVirtualImageFile streams an image file into an existing virtual image.
func (c *Client) UploadVirtualImageFile(ctx context.Context, id int, filename, filePath string, timeout time.Duration) error {
	return c.uploadFile(
		ctx,
		"/api/virtual-images/"+itoa(id)+"/upload",
		url.Values{"filename": {filename}},
		filePath,
		timeout,
	)
}

// DeleteVirtualImage removes a virtual image.
func (c *Client) DeleteVirtualImage(ctx context.Context, id int) error {
	return c.do(ctx, request{
		method: http.MethodDelete,
		path:   "/api/virtual-images/" + itoa(id),
	})
}

// ListChecksByName returns monitoring checks whose name matches exactly.
//
// Checks are filtered with phrase, which matches by substring like every
// other Morpheus name filter, so the results are narrowed here.
func (c *Client) ListChecksByName(ctx context.Context, name string) ([]MonitoringCheck, error) {
	var result struct {
		Checks []MonitoringCheck `json:"checks"`
	}

	if err := c.do(ctx, request{
		method: http.MethodGet,
		path:   "/api/monitoring/checks",
		query:  url.Values{"phrase": {name}, "max": {itoa(listPageSize)}},
		out:    &result,
	}); err != nil {
		return nil, err
	}

	exact := make([]MonitoringCheck, 0, 1)

	for _, check := range result.Checks {
		if check.Name == name {
			exact = append(exact, check)
		}
	}

	return exact, nil
}

// CreateCheck creates a monitoring check and returns it.
func (c *Client) CreateCheck(ctx context.Context, payload map[string]any) (*MonitoringCheck, error) {
	var result struct {
		Check *MonitoringCheck `json:"check"`
	}

	if err := c.do(ctx, request{
		method: http.MethodPost,
		path:   "/api/monitoring/checks",
		body:   map[string]any{"check": payload},
		out:    &result,
	}); err != nil {
		return nil, err
	}

	if result.Check == nil {
		return nil, fmt.Errorf("Morpheus accepted the monitoring check but returned no check")
	}

	return result.Check, nil
}

// UpdateCheck replaces a monitoring check's settings.
//
// The payload has to be the whole check, not just the fields that changed:
// Morpheus resets anything left out to its default, so a config-only update
// silently turns incidents back on.
func (c *Client) UpdateCheck(ctx context.Context, id int, payload map[string]any) error {
	return c.do(ctx, request{
		method: http.MethodPut,
		path:   "/api/monitoring/checks/" + itoa(id),
		body:   map[string]any{"check": payload},
	})
}

// DeleteCheck removes a monitoring check.
func (c *Client) DeleteCheck(ctx context.Context, id int) error {
	return c.do(ctx, request{
		method: http.MethodDelete,
		path:   "/api/monitoring/checks/" + itoa(id),
	})
}

// FindCheckGroupForInstance returns the check group Morpheus created for an
// instance, or nil if there is none.
//
// Groups are found by the instance's name and then matched on its ID, since
// the name filter is a substring match and the group name is only a copy.
func (c *Client) FindCheckGroupForInstance(ctx context.Context, instance *Instance) (*CheckGroup, error) {
	var result struct {
		CheckGroups []CheckGroup `json:"checkGroups"`
	}

	if err := c.do(ctx, request{
		method: http.MethodGet,
		path:   "/api/monitoring/groups",
		query:  url.Values{"phrase": {instance.Name}, "max": {itoa(listPageSize)}},
		out:    &result,
	}); err != nil {
		return nil, err
	}

	for i := range result.CheckGroups {
		if result.CheckGroups[i].Instance.ID == instance.ID {
			return &result.CheckGroups[i], nil
		}
	}

	return nil, nil
}

// SetCheckGroupChecks replaces the membership of a check group.
func (c *Client) SetCheckGroupChecks(ctx context.Context, id int, checks []int) error {
	return c.do(ctx, request{
		method: http.MethodPut,
		path:   "/api/monitoring/groups/" + itoa(id),
		body:   map[string]any{"checkGroup": map[string]any{"checks": checks}},
	})
}

// App is the subset of a Morpheus App this provider acts on.
type App struct {
	ID            int       `json:"id"`
	Name          string    `json:"name"`
	Labels        []string  `json:"labels"`
	InstanceCount int       `json:"instanceCount"`
	AppTiers      []AppTier `json:"appTiers"`
}

// AppTier is one tier of an App and the instances in it. Morpheus reports the
// tiers only when a single App is fetched by ID.
type AppTier struct {
	Tier         ObjectRef `json:"tier"`
	AppInstances []struct {
		Instance ObjectRef `json:"instance"`
	} `json:"appInstances"`
}

// Members returns the App's instances by ID, each with the name of its tier.
func (a *App) Members() map[int]string {
	members := map[int]string{}

	for _, tier := range a.AppTiers {
		for _, member := range tier.AppInstances {
			members[member.Instance.ID] = tier.Tier.Name
		}
	}

	return members
}

// ListApps returns every App.
func (c *Client) ListApps(ctx context.Context) ([]App, error) {
	var result struct {
		Apps []App `json:"apps"`
	}

	if err := c.do(ctx, request{
		method: http.MethodGet,
		path:   "/api/apps",
		query:  url.Values{"max": {itoa(listPageSize)}},
		out:    &result,
	}); err != nil {
		return nil, err
	}

	return result.Apps, nil
}

// GetApp reads a single App by ID, tiers included.
func (c *Client) GetApp(ctx context.Context, id int) (*App, error) {
	var result struct {
		App *App `json:"app"`
	}

	if err := c.do(ctx, request{
		method: http.MethodGet,
		path:   "/api/apps/" + itoa(id),
		out:    &result,
	}); err != nil {
		return nil, err
	}

	if result.App == nil {
		return nil, fmt.Errorf("Morpheus returned no app for ID %d", id)
	}

	return result.App, nil
}

// CreateApp creates an empty App, to which instances are then added.
//
// blueprintId "existing" is Morpheus's way of saying the App is built from
// instances that already exist rather than provisioned from a blueprint.
// Morpheus creates a monitoring app beside it and keeps that app's check
// groups in step with the App's instances.
func (c *Client) CreateApp(ctx context.Context, name, description string, labels []string, group, cloud int) (*App, error) {
	var result struct {
		App *App `json:"app"`
	}

	if err := c.do(ctx, request{
		method: http.MethodPost,
		path:   "/api/apps",
		body: map[string]any{
			"blueprintId":  "existing",
			"name":         name,
			"description":  description,
			"labels":       labels,
			"group":        map[string]any{"id": group},
			"defaultCloud": map[string]any{"id": cloud},
		},
		out: &result,
	}); err != nil {
		return nil, err
	}

	if result.App == nil {
		return nil, fmt.Errorf("Morpheus accepted the app but returned no app")
	}

	return result.App, nil
}

// AddAppInstance puts an existing instance into an App's tier, creating the
// tier the first time its name is used.
func (c *Client) AddAppInstance(ctx context.Context, appID, instanceID int, tier string) error {
	return c.do(ctx, request{
		method: http.MethodPost,
		path:   "/api/apps/" + itoa(appID) + "/add-instance",
		body:   map[string]any{"instanceId": instanceID, "tierName": tier},
	})
}

// RemoveAppInstance takes an instance out of an App without touching the
// instance itself.
func (c *Client) RemoveAppInstance(ctx context.Context, appID, instanceID int) error {
	return c.do(ctx, request{
		method: http.MethodPost,
		path:   "/api/apps/" + itoa(appID) + "/remove-instance",
		body:   map[string]any{"instanceId": instanceID},
	})
}

// DeleteApp removes an App.
//
// removeInstances is the dangerous part: left to its default it deletes every
// instance in the App along with it. It is always sent off, and callers only
// delete an App they have just seen empty.
func (c *Client) DeleteApp(ctx context.Context, id int) error {
	return c.do(ctx, request{
		method: http.MethodDelete,
		path:   "/api/apps/" + itoa(id),
		query:  url.Values{"removeInstances": {"off"}},
	})
}

// listNamed reads every page of a list endpoint into a slice of NamedObject.
//
// It pages rather than asking for one large page. A single capped request
// cannot tell "this is everything" from "this is the first N", and silently
// keeping the first N produced exactly the failure this guards against: a plan
// that existed, reported as not existing, alongside a list of unrelated ones.
func (c *Client) listNamed(ctx context.Context, path, key string, query url.Values) ([]NamedObject, error) {
	if query == nil {
		query = url.Values{}
	}

	var objects []NamedObject

	for page := range listPageLimit {
		query.Set("max", itoa(listPageSize))
		query.Set("offset", itoa(page*listPageSize))

		// The response shape differs per endpoint only in the key holding the
		// array, so it is decoded generically and the key picked out afterwards.
		var raw map[string]json.RawMessage

		if err := c.do(ctx, request{
			method: http.MethodGet,
			path:   path,
			query:  query,
			out:    &raw,
		}); err != nil {
			return nil, err
		}

		batch, err := decodeNamedList(raw, key, path)
		if err != nil {
			return nil, err
		}

		objects = append(objects, batch...)

		// A short page is the last one. An exactly-full page might not be, so
		// another request is made to find out.
		if len(batch) < listPageSize {
			return objects, nil
		}
	}

	return nil, fmt.Errorf(
		"Morpheus returned more than %d %s; refusing to page further",
		listPageLimit*listPageSize, key,
	)
}

// ListGroups returns Morpheus groups (sites).
func (c *Client) ListGroups(ctx context.Context) ([]NamedObject, error) {
	return c.listNamed(ctx, "/api/groups", "groups", nil)
}

// ListClouds returns Morpheus clouds (zones).
func (c *Client) ListClouds(ctx context.Context) ([]NamedObject, error) {
	return c.listNamed(ctx, "/api/zones", "zones", nil)
}

// ListOSTypes returns the library operating system types.
//
// The path is not under /api/os-types as the field name might suggest; it is
// nested under the library's operating-systems section.
func (c *Client) ListOSTypes(ctx context.Context) ([]NamedObject, error) {
	return c.listNamed(ctx, "/api/library/operating-systems/os-types", "osTypes", nil)
}

// ListInstanceTypes returns library instance types.
func (c *Client) ListInstanceTypes(ctx context.Context) ([]NamedObject, error) {
	return c.listNamed(ctx, "/api/library/instance-types", "instanceTypes", nil)
}

// ListLayouts returns every library layout, each carrying the instance type it
// belongs to.
//
// It is deliberately unfiltered. Filtering by instance type would require
// resolving one first, which is the dependency this provider inverts: the
// layout selects the hypervisor and names its own instance type, so it is the
// thing an operator picks and everything else follows from it.
func (c *Client) ListLayouts(ctx context.Context) ([]NamedObject, error) {
	return c.listNamed(ctx, "/api/library/layouts", "instanceTypeLayouts", nil)
}

// ListServicePlans returns the service plans for one provision type.
//
// The filter matters, and the parameter name matters more. /api/service-plans
// filters on provisionTypeId; it ignores layoutId and zoneId rather than
// rejecting them, so passing those returns every plan on the appliance. On a
// Morpheus managing public clouds that is hundreds of Azure and AKS plans, and
// the one KVM plan an operator is looking for may not even be on the first
// page.
func (c *Client) ListServicePlans(ctx context.Context, provisionTypeID int) ([]NamedObject, error) {
	query := url.Values{}
	if provisionTypeID > 0 {
		query.Set("provisionTypeId", itoa(provisionTypeID))
	}

	return c.listNamed(ctx, "/api/service-plans", "servicePlans", query)
}

// ListNetworks returns networks visible to a cloud.
func (c *Client) ListNetworks(ctx context.Context, cloudID int) ([]NamedObject, error) {
	query := url.Values{}
	if cloudID > 0 {
		query.Set("zoneId", itoa(cloudID))
	}

	return c.listNamed(ctx, "/api/networks", "networks", query)
}

// ListResourcePools returns the compute pools offered for a layout, filtered to
// the MVM provider type.
func (c *Client) ListResourcePools(ctx context.Context, layoutID, cloudID int) ([]NamedObject, error) {
	query := url.Values{}
	if layoutID > 0 {
		query.Set("layoutId", itoa(layoutID))
	}

	if cloudID > 0 {
		query.Set("zoneId", itoa(cloudID))
	}

	var result struct {
		Data []ResourcePoolOption `json:"data"`
	}

	if err := c.do(ctx, request{
		method: http.MethodGet,
		path:   "/api/options/zonePools",
		query:  query,
		out:    &result,
	}); err != nil {
		return nil, err
	}

	pools := make([]NamedObject, 0, len(result.Data))

	for _, pool := range result.Data {
		// An option source lists pools for every provider the appliance knows
		// about. Anything that is not MVM cannot host this provider's VMs.
		if pool.ProviderType != "" && pool.ProviderType != mvmProviderType {
			continue
		}

		pools = append(pools, NamedObject{ID: pool.ID, Name: pool.Name})
	}

	return pools, nil
}

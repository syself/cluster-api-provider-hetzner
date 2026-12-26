/*
Copyright 2022 The Kubernetes Authors.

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

// Package fake implements fakes for important interfaces like the HCloud API.
package fake

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"k8s.io/utils/ptr"

	hcloudclient "github.com/syself/cluster-api-provider-hetzner/pkg/services/hcloud/client"
	"github.com/syself/cluster-api-provider-hetzner/pkg/utils"
)

// DefaultCPUCores defines the default CPU cores for HCloud machines' capacities.
const DefaultCPUCores = 1

// DefaultMemoryInGB defines the default memory in GB for HCloud machines' capacities.
const DefaultMemoryInGB = float32(4)

// DefaultArchitecture defines the default CPU architecture for HCloud server types.
const DefaultArchitecture = hcloud.ArchitectureX86

type cacheHCloudClient struct {
	serverCache             serverCache
	placementGroupCache     placementGroupCache
	loadBalancerCache       loadBalancerCache
	networkCache            networkCache
	serverActions           map[int64][]*hcloud.Action
	mutex                   sync.RWMutex
	serverIDCounter         int64
	placementGroupIDCounter int64
	loadBalancerIDCounter   int64
	networkIDCounter        int64
	actionIDCounter         int64
}

// NewClient gives reference to the fake client using cache for HCloud API.
func (f *cacheHCloudClientFactory) NewClient(string) hcloudclient.Client {
	return cacheHCloudClientInstance
}

// Reset implements Reset method of hcloud client interface.
func (c *cacheHCloudClient) Reset() {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	cacheHCloudClientInstance.serverCache = serverCache{}
	cacheHCloudClientInstance.networkCache = networkCache{}
	cacheHCloudClientInstance.loadBalancerCache = loadBalancerCache{}
	cacheHCloudClientInstance.placementGroupCache = placementGroupCache{}

	cacheHCloudClientInstance.serverCache = serverCache{
		idMap:   make(map[int64]*hcloud.Server),
		nameMap: make(map[string]struct{}),
	}
	cacheHCloudClientInstance.placementGroupCache = placementGroupCache{
		idMap:   make(map[int64]*hcloud.PlacementGroup),
		nameMap: make(map[string]struct{}),
	}
	cacheHCloudClientInstance.loadBalancerCache = loadBalancerCache{
		idMap:   make(map[int64]*hcloud.LoadBalancer),
		nameMap: make(map[string]struct{}),
	}
	cacheHCloudClientInstance.networkCache = networkCache{
		idMap:   make(map[int64]*hcloud.Network),
		nameMap: make(map[string]struct{}),
	}

	cacheHCloudClientInstance.serverActions = make(map[int64][]*hcloud.Action)

	cacheHCloudClientInstance.serverIDCounter = 0
	cacheHCloudClientInstance.placementGroupIDCounter = 0
	cacheHCloudClientInstance.loadBalancerIDCounter = 0
	cacheHCloudClientInstance.networkIDCounter = 0
	cacheHCloudClientInstance.actionIDCounter = 0
}

type cacheHCloudClientFactory struct{}

// cacheHCloudClientInstance is a global variable shared by all fake hcloud clients. Note: it would
// be better if we could avoid a global variable here.
var cacheHCloudClientInstance = &cacheHCloudClient{
	serverCache: serverCache{
		idMap:   make(map[int64]*hcloud.Server),
		nameMap: make(map[string]struct{}),
	},
	placementGroupCache: placementGroupCache{
		idMap:   make(map[int64]*hcloud.PlacementGroup),
		nameMap: make(map[string]struct{}),
	},
	loadBalancerCache: loadBalancerCache{
		idMap:   make(map[int64]*hcloud.LoadBalancer),
		nameMap: make(map[string]struct{}),
	},
	networkCache: networkCache{
		idMap:   make(map[int64]*hcloud.Network),
		nameMap: make(map[string]struct{}),
	},
	serverActions: make(map[int64][]*hcloud.Action),
}

// NewHCloudClientFactory creates new fake HCloud client factories using cache.
func NewHCloudClientFactory() hcloudclient.Factory {
	cacheHCloudClientInstance.Reset()
	return &cacheHCloudClientFactory{}
}

var _ = hcloudclient.Factory(&cacheHCloudClientFactory{})

type serverCache struct {
	idMap   map[int64]*hcloud.Server
	nameMap map[string]struct{}
}

type loadBalancerCache struct {
	idMap   map[int64]*hcloud.LoadBalancer
	nameMap map[string]struct{}
}

type networkCache struct {
	idMap   map[int64]*hcloud.Network
	nameMap map[string]struct{}
}

type placementGroupCache struct {
	idMap   map[int64]*hcloud.PlacementGroup
	nameMap map[string]struct{}
}

var defaultSSHKey = hcloud.SSHKey{
	ID:          1,
	Name:        "testsshkey",
	Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:2f",
}

var defaultImage = hcloud.Image{
	ID: 42,
	Labels: map[string]string{
		"caph-image-name": "my-control-plane",
	},
	Name: "my-control-plane",
}

func (c *cacheHCloudClient) CreateLoadBalancer(_ context.Context, opts hcloud.LoadBalancerCreateOpts) (*hcloud.LoadBalancer, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	// cannot have two load balancers with the same name
	if _, found := c.loadBalancerCache.nameMap[opts.Name]; found {
		return nil, fmt.Errorf("failed to create lb: already exists")
	}

	c.loadBalancerIDCounter++
	lb := &hcloud.LoadBalancer{
		ID:               c.loadBalancerIDCounter,
		Name:             opts.Name,
		Labels:           opts.Labels,
		Algorithm:        *opts.Algorithm,
		LoadBalancerType: opts.LoadBalancerType,
		Location:         opts.Location,
		PublicNet: hcloud.LoadBalancerPublicNet{
			Enabled: ptr.Deref(opts.PublicInterface, true),
			IPv4: hcloud.LoadBalancerPublicNetIPv4{
				IP: net.IP("1.2.3.4"),
			},
			IPv6: hcloud.LoadBalancerPublicNetIPv6{
				IP: net.IP("2001:db8::1"),
			},
		},
	}
	if opts.Network != nil {
		lb.PrivateNet = append(lb.PrivateNet, hcloud.LoadBalancerPrivateNet{
			IP: net.IP("10.0.0.2"),
		})
	}

	// Add load balancer to cache
	c.loadBalancerCache.idMap[lb.ID] = lb
	c.loadBalancerCache.nameMap[lb.Name] = struct{}{}
	return lb, nil
}

func (c *cacheHCloudClient) DeleteLoadBalancer(_ context.Context, id int64) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	lb, found := c.loadBalancerCache.idMap[id]
	if !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}
	delete(c.loadBalancerCache.nameMap, lb.Name)
	delete(c.loadBalancerCache.idMap, id)
	return nil
}

func (c *cacheHCloudClient) ListLoadBalancers(_ context.Context, opts hcloud.LoadBalancerListOpts) ([]*hcloud.LoadBalancer, error) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	lbs := make([]*hcloud.LoadBalancer, 0, len(c.loadBalancerCache.idMap))

	labels, err := utils.LabelSelectorToLabels(opts.LabelSelector)
	if err != nil {
		return nil, fmt.Errorf("failed to convert label selector to labels: %w", err)
	}

	for key, lb := range c.loadBalancerCache.idMap {
		// if name is set and is not correct, continue
		if opts.Name != "" && lb.Name != opts.Name {
			continue
		}

		// check for labels
		allLabelsFound := true
		for key, label := range labels {
			if val, found := lb.Labels[key]; !found || val != label {
				allLabelsFound = false
				break
			}
		}

		if allLabelsFound {
			lbs = append(lbs, c.loadBalancerCache.idMap[key])
		}
	}
	return lbs, nil
}

func (c *cacheHCloudClient) AttachLoadBalancerToNetwork(_ context.Context, lb *hcloud.LoadBalancer, opts hcloud.LoadBalancerAttachToNetworkOpts) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	// Check if loadBalancer exists
	if _, found := c.loadBalancerCache.idMap[lb.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	// Check if network exists
	network, found := c.networkCache.idMap[opts.Network.ID]
	if !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	// check if already exists
	for _, s := range c.loadBalancerCache.idMap[lb.ID].PrivateNet {
		if s.IP.Equal(network.IPRange.IP) {
			return fmt.Errorf("already added")
		}
	}

	// Add it
	c.loadBalancerCache.idMap[lb.ID].PrivateNet = append(
		c.loadBalancerCache.idMap[lb.ID].PrivateNet,
		hcloud.LoadBalancerPrivateNet{IP: network.IPRange.IP},
	)
	return nil
}

func (c *cacheHCloudClient) ChangeLoadBalancerType(_ context.Context, lb *hcloud.LoadBalancer, opts hcloud.LoadBalancerChangeTypeOpts) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	// Check if loadBalancer exists
	if _, found := c.loadBalancerCache.idMap[lb.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	// Update it
	c.loadBalancerCache.idMap[lb.ID].LoadBalancerType = opts.LoadBalancerType
	return nil
}

func (c *cacheHCloudClient) ChangeLoadBalancerAlgorithm(_ context.Context, lb *hcloud.LoadBalancer, opts hcloud.LoadBalancerChangeAlgorithmOpts) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	// Check if loadBalancer exists
	if _, found := c.loadBalancerCache.idMap[lb.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	// Update it
	c.loadBalancerCache.idMap[lb.ID].Algorithm.Type = opts.Type
	return nil
}

func (c *cacheHCloudClient) UpdateLoadBalancer(_ context.Context, lb *hcloud.LoadBalancer, opts hcloud.LoadBalancerUpdateOpts) (*hcloud.LoadBalancer, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	// Check if loadBalancer exists
	if _, found := c.loadBalancerCache.idMap[lb.ID]; !found {
		return nil, hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	// Update it
	if opts.Name != "" {
		c.loadBalancerCache.idMap[lb.ID].Name = opts.Name
	}

	// Update it
	if opts.Labels != nil {
		c.loadBalancerCache.idMap[lb.ID].Labels = opts.Labels
	}

	return c.loadBalancerCache.idMap[lb.ID], nil
}

func (c *cacheHCloudClient) AddTargetServerToLoadBalancer(_ context.Context, opts hcloud.LoadBalancerAddServerTargetOpts, lb *hcloud.LoadBalancer) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	// Check if loadBalancer exists
	if _, found := c.loadBalancerCache.idMap[lb.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	// check if already exists
	for _, s := range c.loadBalancerCache.idMap[lb.ID].Targets {
		if s.Type == hcloud.LoadBalancerTargetTypeServer && s.Server.Server.ID == opts.Server.ID {
			return hcloud.Error{Code: hcloud.ErrorCodeServerAlreadyAdded, Message: "already added"}
		}
	}

	// Add it
	c.loadBalancerCache.idMap[lb.ID].Targets = append(
		c.loadBalancerCache.idMap[lb.ID].Targets,
		hcloud.LoadBalancerTarget{
			Type:   hcloud.LoadBalancerTargetTypeServer,
			Server: &hcloud.LoadBalancerTargetServer{Server: opts.Server},
		},
	)
	return nil
}

func (c *cacheHCloudClient) DeleteTargetServerOfLoadBalancer(_ context.Context, lb *hcloud.LoadBalancer, server *hcloud.Server) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	// Check if loadBalancer exists
	if _, found := c.loadBalancerCache.idMap[lb.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	// delete it if it exists
	for i, s := range c.loadBalancerCache.idMap[lb.ID].Targets {
		if s.Type == hcloud.LoadBalancerTargetTypeServer && s.Server.Server.ID == server.ID {
			// Truncate the slice
			c.loadBalancerCache.idMap[lb.ID].Targets[i] = c.loadBalancerCache.idMap[lb.ID].Targets[len(c.loadBalancerCache.idMap[lb.ID].Targets)-1]
			c.loadBalancerCache.idMap[lb.ID].Targets = c.loadBalancerCache.idMap[lb.ID].Targets[:len(c.loadBalancerCache.idMap[lb.ID].Targets)-1]
			return nil
		}
	}
	return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
}

func (c *cacheHCloudClient) AddIPTargetToLoadBalancer(_ context.Context, opts hcloud.LoadBalancerAddIPTargetOpts, lb *hcloud.LoadBalancer) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	// Check if loadBalancer exists
	if _, found := c.loadBalancerCache.idMap[lb.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	// check if already exists
	for _, s := range c.loadBalancerCache.idMap[lb.ID].Targets {
		if s.Type == hcloud.LoadBalancerTargetTypeIP && s.IP.IP == opts.IP.String() {
			return hcloud.Error{Code: hcloud.ErrorCodeServerAlreadyAdded, Message: "already added"}
		}
	}

	// Add it
	c.loadBalancerCache.idMap[lb.ID].Targets = append(
		c.loadBalancerCache.idMap[lb.ID].Targets,
		hcloud.LoadBalancerTarget{
			Type: hcloud.LoadBalancerTargetTypeIP,
			IP:   &hcloud.LoadBalancerTargetIP{IP: opts.IP.String()},
		},
	)
	return nil
}

func (c *cacheHCloudClient) DeleteIPTargetOfLoadBalancer(_ context.Context, lb *hcloud.LoadBalancer, ip net.IP) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	// Check if loadBalancer exists
	if _, found := c.loadBalancerCache.idMap[lb.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	// delete it if it exists
	for i, s := range c.loadBalancerCache.idMap[lb.ID].Targets {
		if s.Type == hcloud.LoadBalancerTargetTypeIP && s.IP.IP == ip.String() {
			// Truncate the slice
			c.loadBalancerCache.idMap[lb.ID].Targets[i] = c.loadBalancerCache.idMap[lb.ID].Targets[len(c.loadBalancerCache.idMap[lb.ID].Targets)-1]
			c.loadBalancerCache.idMap[lb.ID].Targets = c.loadBalancerCache.idMap[lb.ID].Targets[:len(c.loadBalancerCache.idMap[lb.ID].Targets)-1]
			return nil
		}
	}
	return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
}

func (c *cacheHCloudClient) AddServiceToLoadBalancer(_ context.Context, lb *hcloud.LoadBalancer, opts hcloud.LoadBalancerAddServiceOpts) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	// Check if loadBalancer exists
	if _, found := c.loadBalancerCache.idMap[lb.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}
	if *opts.ListenPort == 0 {
		return fmt.Errorf("cannot add service with listenPort 0")
	}
	// check if already exists
	for _, s := range c.loadBalancerCache.idMap[lb.ID].Services {
		if s.ListenPort == *opts.ListenPort {
			return fmt.Errorf("already added")
		}
	}

	// Add it
	service := hcloud.LoadBalancerService{ListenPort: *opts.ListenPort, DestinationPort: *opts.DestinationPort}
	if opts.Proxyprotocol != nil {
		service.Proxyprotocol = *opts.Proxyprotocol
	}
	if hc := opts.HealthCheck; hc != nil {
		var http *serviceHealthCheckHTTP
		if hc.HTTP != nil {
			http = &serviceHealthCheckHTTP{
				Domain:      hc.HTTP.Domain,
				Path:        hc.HTTP.Path,
				Response:    hc.HTTP.Response,
				StatusCodes: hc.HTTP.StatusCodes,
				TLS:         hc.HTTP.TLS,
			}
		}
		service.HealthCheck = serviceHealthCheckFromOpts(hc.Protocol, hc.Port, hc.Interval, hc.Timeout, hc.Retries, http)
	}
	c.loadBalancerCache.idMap[lb.ID].Services = append(c.loadBalancerCache.idMap[lb.ID].Services, service)
	return nil
}

// serviceHealthCheckHTTP holds the http fields of a health check. The add and update options
// carry them in separate Go types with the same fields, so each caller copies into this one.
type serviceHealthCheckHTTP struct {
	Domain      *string
	Path        *string
	Response    *string
	StatusCodes []string
	TLS         *bool
}

// serviceHealthCheckFromOpts builds an observed health check from the fields the add and update
// options carry, so a reconcile that sets a health check is reflected back on the next read. It
// copies every field, so a test that sets one does not see the service drift from the spec forever.
func serviceHealthCheckFromOpts(
	protocol hcloud.LoadBalancerServiceProtocol,
	port *int,
	interval, timeout *time.Duration,
	retries *int,
	http *serviceHealthCheckHTTP,
) hcloud.LoadBalancerServiceHealthCheck {
	hc := hcloud.LoadBalancerServiceHealthCheck{Protocol: protocol}
	if port != nil {
		hc.Port = *port
	}
	if interval != nil {
		hc.Interval = *interval
	}
	if timeout != nil {
		hc.Timeout = *timeout
	}
	if retries != nil {
		hc.Retries = *retries
	}
	if http != nil {
		hc.HTTP = &hcloud.LoadBalancerServiceHealthCheckHTTP{StatusCodes: http.StatusCodes}
		if http.Domain != nil {
			hc.HTTP.Domain = *http.Domain
		}
		if http.Path != nil {
			hc.HTTP.Path = *http.Path
		}
		if http.Response != nil {
			hc.HTTP.Response = *http.Response
		}
		if http.TLS != nil {
			hc.HTTP.TLS = *http.TLS
		}
	}
	return hc
}

func (c *cacheHCloudClient) UpdateServiceOnLoadBalancer(_ context.Context, lb *hcloud.LoadBalancer, listenPort int, opts hcloud.LoadBalancerUpdateServiceOpts) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	// Check if loadBalancer exists
	if _, found := c.loadBalancerCache.idMap[lb.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	for i, s := range c.loadBalancerCache.idMap[lb.ID].Services {
		if s.ListenPort != listenPort {
			continue
		}
		if opts.Proxyprotocol != nil {
			c.loadBalancerCache.idMap[lb.ID].Services[i].Proxyprotocol = *opts.Proxyprotocol
		}
		if opts.DestinationPort != nil {
			c.loadBalancerCache.idMap[lb.ID].Services[i].DestinationPort = *opts.DestinationPort
		}
		if opts.Protocol != "" {
			c.loadBalancerCache.idMap[lb.ID].Services[i].Protocol = opts.Protocol
		}
		if hc := opts.HealthCheck; hc != nil {
			var http *serviceHealthCheckHTTP
			if hc.HTTP != nil {
				http = &serviceHealthCheckHTTP{
					Domain:      hc.HTTP.Domain,
					Path:        hc.HTTP.Path,
					Response:    hc.HTTP.Response,
					StatusCodes: hc.HTTP.StatusCodes,
					TLS:         hc.HTTP.TLS,
				}
			}
			c.loadBalancerCache.idMap[lb.ID].Services[i].HealthCheck = serviceHealthCheckFromOpts(hc.Protocol, hc.Port, hc.Interval, hc.Timeout, hc.Retries, http)
		}
		return nil
	}

	return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
}

func (c *cacheHCloudClient) DeleteServiceFromLoadBalancer(_ context.Context, lb *hcloud.LoadBalancer, listenPort int) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	// Check if loadBalancer exists
	if _, found := c.loadBalancerCache.idMap[lb.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	// delete if it exists
	for i, s := range c.loadBalancerCache.idMap[lb.ID].Services {
		if s.ListenPort == listenPort {
			c.loadBalancerCache.idMap[lb.ID].Services[i] = c.loadBalancerCache.idMap[lb.ID].Services[len(c.loadBalancerCache.idMap[lb.ID].Services)-1]
			c.loadBalancerCache.idMap[lb.ID].Services = c.loadBalancerCache.idMap[lb.ID].Services[:len(c.loadBalancerCache.idMap[lb.ID].Services)-1]
			return nil
		}
	}

	return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
}

func (c *cacheHCloudClient) ListImages(_ context.Context, opts hcloud.ImageListOpts) ([]*hcloud.Image, error) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	if opts.Name != "" {
		return nil, nil
	}

	labels, err := utils.LabelSelectorToLabels(opts.LabelSelector)
	if err != nil {
		return nil, fmt.Errorf("failed to convert label selector to labels: %w", err)
	}

	allLabelsFound := true
	for key, label := range labels {
		if val, found := defaultImage.Labels[key]; !found || val != label {
			allLabelsFound = false
			break
		}
	}
	if allLabelsFound {
		return []*hcloud.Image{&defaultImage}, nil
	}

	return nil, nil
}

func (c *cacheHCloudClient) CreateServer(_ context.Context, opts hcloud.ServerCreateOpts) (hcloud.ServerCreateResult, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	if _, found := c.serverCache.nameMap[opts.Name]; found {
		return hcloud.ServerCreateResult{}, fmt.Errorf("already exists")
	}

	c.serverIDCounter++
	server := &hcloud.Server{
		ID:             c.serverIDCounter,
		Name:           opts.Name,
		Labels:         opts.Labels,
		Image:          opts.Image,
		ServerType:     opts.ServerType,
		Location:       opts.Location,
		PlacementGroup: opts.PlacementGroup,
		Status:         hcloud.ServerStatusRunning,
	}
	result := hcloud.ServerCreateResult{
		Server: server,
		Action: &hcloud.Action{ID: 1},
	}

	for _, network := range opts.Networks {
		network, found := c.networkCache.idMap[network.ID]
		if !found {
			return result, hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
		}
		ip := network.IPRange.IP
		server.PrivateNet = append(server.PrivateNet, hcloud.ServerPrivateNet{IP: ip})
	}

	// Add server to cache
	c.serverCache.idMap[server.ID] = server
	c.serverCache.nameMap[server.Name] = struct{}{}
	return result, nil
}

func (c *cacheHCloudClient) RebuildServer(_ context.Context, server *hcloud.Server, opts hcloud.ServerRebuildOpts) (hcloud.ServerRebuildResult, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	s, found := c.serverCache.idMap[server.ID]
	if !found {
		return hcloud.ServerRebuildResult{}, hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	s.Image = opts.Image
	// Like the real API, a rebuild leaves the server running, whatever its status was before.
	s.Status = hcloud.ServerStatusRunning
	c.actionIDCounter++
	action := &hcloud.Action{
		ID:      c.actionIDCounter,
		Command: "rebuild_server",
		Status:  hcloud.ActionStatusSuccess,
		Started: time.Now(),
	}
	c.serverActions[server.ID] = append(c.serverActions[server.ID], action)
	return hcloud.ServerRebuildResult{Action: action}, nil
}

// ListServerActions returns the actions recorded for a server, newest first. Only rebuilds are recorded.
func (c *cacheHCloudClient) ListServerActions(_ context.Context, server *hcloud.Server, _ hcloud.ActionListOpts) ([]*hcloud.Action, error) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()

	recorded := c.serverActions[server.ID]
	actions := make([]*hcloud.Action, 0, len(recorded))
	for i := len(recorded) - 1; i >= 0; i-- {
		actions = append(actions, recorded[i])
	}
	return actions, nil
}

func (c *cacheHCloudClient) UpdateServer(_ context.Context, server *hcloud.Server, opts hcloud.ServerUpdateOpts) (*hcloud.Server, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	s, found := c.serverCache.idMap[server.ID]
	if !found {
		return nil, hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	if opts.Labels != nil {
		s.Labels = opts.Labels
	}
	if opts.Name != "" {
		delete(c.serverCache.nameMap, s.Name)
		s.Name = opts.Name
		c.serverCache.nameMap[s.Name] = struct{}{}
	}
	return s, nil
}

func (c *cacheHCloudClient) AttachServerToNetwork(_ context.Context, server *hcloud.Server, opts hcloud.ServerAttachToNetworkOpts) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	// Check if network exists
	if _, found := c.networkCache.idMap[opts.Network.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	// Check if server exists
	if _, found := c.serverCache.idMap[server.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	// check if already exists
	for _, s := range c.networkCache.idMap[opts.Network.ID].Servers {
		if s.ID == server.ID {
			return hcloud.Error{Code: hcloud.ErrorCodeServerAlreadyAttached, Message: "already attached"}
		}
	}

	// Add it
	c.networkCache.idMap[opts.Network.ID].Servers = append(c.networkCache.idMap[opts.Network.ID].Servers, server)
	return nil
}

func (c *cacheHCloudClient) DetachServerFromNetwork(_ context.Context, server *hcloud.Server, opts hcloud.ServerDetachFromNetworkOpts) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	network, found := c.networkCache.idMap[opts.Network.ID]
	if !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	for i, s := range network.Servers {
		if s.ID == server.ID {
			network.Servers = append(network.Servers[:i], network.Servers[i+1:]...)
			return nil
		}
	}
	// This is what the real API answers for a server that is not attached to the network.
	return hcloud.Error{Code: hcloud.ErrorCodeServiceError, Message: "resource not found"}
}

// DetachVolume removes the volume from the server it is attached to.
func (c *cacheHCloudClient) DetachVolume(_ context.Context, volume *hcloud.Volume) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	for _, server := range c.serverCache.idMap {
		for i, attached := range server.Volumes {
			if attached.ID != volume.ID {
				continue
			}
			remaining := make([]*hcloud.Volume, 0, len(server.Volumes)-1)
			remaining = append(remaining, server.Volumes[:i]...)
			server.Volumes = append(remaining, server.Volumes[i+1:]...)
			return nil
		}
	}
	// This is what the real API answers for a volume that is not attached to a server.
	return hcloud.Error{Code: hcloud.ErrorCodeServiceError, Message: "volume not attached to a server"}
}

func (c *cacheHCloudClient) ListServers(_ context.Context, opts hcloud.ServerListOpts) ([]*hcloud.Server, error) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	servers := make([]*hcloud.Server, 0, len(c.serverCache.idMap))

	labels, err := utils.LabelSelectorToLabels(opts.LabelSelector)
	if err != nil {
		return nil, fmt.Errorf("failed to convert label selector to labels: %w", err)
	}

	for _, s := range c.serverCache.idMap {
		allLabelsFound := true
		for key, label := range labels {
			if val, found := s.Labels[key]; !found || val != label {
				allLabelsFound = false
				break
			}
		}
		if allLabelsFound {
			servers = append(servers, s)
		}
	}
	return servers, nil
}

func (c *cacheHCloudClient) GetServer(_ context.Context, id int64) (*hcloud.Server, error) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	return c.serverCache.idMap[id], nil
}

func (c *cacheHCloudClient) ShutdownServer(_ context.Context, server *hcloud.Server) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if _, found := c.serverCache.idMap[server.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}
	c.serverCache.idMap[server.ID].Status = hcloud.ServerStatusOff
	return nil
}

func (c *cacheHCloudClient) RebootServer(_ context.Context, _ *hcloud.Server) error {
	return nil
}

func (c *cacheHCloudClient) PowerOffServer(_ context.Context, server *hcloud.Server) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if _, found := c.serverCache.idMap[server.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}
	c.serverCache.idMap[server.ID].Status = hcloud.ServerStatusOff
	return nil
}

func (c *cacheHCloudClient) PowerOnServer(_ context.Context, server *hcloud.Server) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if _, found := c.serverCache.idMap[server.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}
	c.serverCache.idMap[server.ID].Status = hcloud.ServerStatusRunning
	return nil
}

func (c *cacheHCloudClient) DeleteServer(_ context.Context, server *hcloud.Server) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	n, found := c.serverCache.idMap[server.ID]
	if !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	delete(c.serverCache.nameMap, n.Name)
	delete(c.serverCache.idMap, server.ID)
	return nil
}

func (c *cacheHCloudClient) ListServerTypes(_ context.Context) ([]*hcloud.ServerType, error) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	return []*hcloud.ServerType{
		{
			ID:           1,
			Name:         "cpx22",
			Cores:        DefaultCPUCores,
			Memory:       DefaultMemoryInGB,
			Architecture: DefaultArchitecture,
		},
		{
			ID:           2,
			Name:         "cpx22",
			Cores:        DefaultCPUCores,
			Memory:       DefaultMemoryInGB,
			Architecture: DefaultArchitecture,
		},
		{
			ID:           3,
			Name:         "cpx32",
			Cores:        DefaultCPUCores,
			Memory:       DefaultMemoryInGB,
			Architecture: DefaultArchitecture,
		},
	}, nil
}

func (c *cacheHCloudClient) GetServerType(_ context.Context, name string) (*hcloud.ServerType, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	serverType := &hcloud.ServerType{
		Cores:        DefaultCPUCores,
		Memory:       DefaultMemoryInGB,
		Architecture: DefaultArchitecture,
	}
	switch name {
	case "cpx12":
		serverType.ID = 1
		serverType.Name = "cpx12"
	case "cpx22":
		serverType.ID = 2
		serverType.Name = "cpx22"
	case "cpx32":
		serverType.ID = 3
		serverType.Name = "cpx32"
	default:
		return nil, nil
	}

	return serverType, nil
}

func (c *cacheHCloudClient) CreateNetwork(_ context.Context, opts hcloud.NetworkCreateOpts) (*hcloud.Network, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	if _, found := c.networkCache.nameMap[opts.Name]; found {
		return nil, fmt.Errorf("already exists")
	}

	c.networkIDCounter++
	network := &hcloud.Network{
		ID:      c.networkIDCounter,
		Name:    opts.Name,
		Labels:  opts.Labels,
		IPRange: opts.IPRange,
		Subnets: opts.Subnets,
	}

	// Add network to cache
	c.networkCache.idMap[network.ID] = network
	c.networkCache.nameMap[network.Name] = struct{}{}
	return network, nil
}

func (c *cacheHCloudClient) ListNetworks(_ context.Context, opts hcloud.NetworkListOpts) ([]*hcloud.Network, error) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	networks := make([]*hcloud.Network, 0, len(c.networkCache.idMap))

	labels, err := utils.LabelSelectorToLabels(opts.LabelSelector)
	if err != nil {
		return nil, fmt.Errorf("failed to convert label selector to labels: %w", err)
	}

	for _, network := range c.networkCache.idMap {
		allLabelsFound := true
		for key, label := range labels {
			if val, found := network.Labels[key]; !found || val != label {
				allLabelsFound = false
				break
			}
		}
		if allLabelsFound {
			networks = append(networks, network)
		}
	}

	return networks, nil
}

func (c *cacheHCloudClient) DeleteNetwork(_ context.Context, network *hcloud.Network) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	n, found := c.networkCache.idMap[network.ID]
	if !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}
	delete(c.networkCache.nameMap, n.Name)
	delete(c.networkCache.idMap, network.ID)
	return nil
}

func (c *cacheHCloudClient) ListSSHKeys(_ context.Context, _ hcloud.SSHKeyListOpts) ([]*hcloud.SSHKey, error) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	return []*hcloud.SSHKey{&defaultSSHKey}, nil
}

func (c *cacheHCloudClient) CreatePlacementGroup(_ context.Context, opts hcloud.PlacementGroupCreateOpts) (*hcloud.PlacementGroup, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	if _, found := c.placementGroupCache.nameMap[opts.Name]; found {
		return nil, fmt.Errorf("already exists")
	}

	c.placementGroupIDCounter++
	placementGroup := &hcloud.PlacementGroup{
		ID:     c.placementGroupIDCounter,
		Name:   opts.Name,
		Labels: opts.Labels,
		Type:   opts.Type,
	}

	// Add placementGroup to cache
	c.placementGroupCache.idMap[placementGroup.ID] = placementGroup
	c.placementGroupCache.nameMap[placementGroup.Name] = struct{}{}
	return placementGroup, nil
}

func (c *cacheHCloudClient) DeletePlacementGroup(_ context.Context, id int64) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	n, found := c.placementGroupCache.idMap[id]
	if !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	delete(c.placementGroupCache.nameMap, n.Name)
	delete(c.placementGroupCache.idMap, id)
	return nil
}

func (c *cacheHCloudClient) ListPlacementGroups(_ context.Context, opts hcloud.PlacementGroupListOpts) ([]*hcloud.PlacementGroup, error) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	placementGroups := make([]*hcloud.PlacementGroup, 0, len(c.placementGroupCache.idMap))

	labels, err := utils.LabelSelectorToLabels(opts.LabelSelector)
	if err != nil {
		return nil, fmt.Errorf("failed to convert label selector to labels: %w", err)
	}

	for _, pg := range c.placementGroupCache.idMap {
		allLabelsFound := true
		for key, label := range labels {
			if val, found := pg.Labels[key]; !found || val != label {
				allLabelsFound = false
				break
			}
		}
		if allLabelsFound {
			placementGroups = append(placementGroups, pg)
		}
	}

	return placementGroups, nil
}

func (c *cacheHCloudClient) AddServerToPlacementGroup(_ context.Context, server *hcloud.Server, pg *hcloud.PlacementGroup) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	// Check if placement group exists
	if _, found := c.placementGroupCache.idMap[pg.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	// Check if server exists
	if _, found := c.serverCache.idMap[server.ID]; !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	// check if already exists
	if isIntInList(c.placementGroupCache.idMap[pg.ID].Servers, server.ID) {
		return hcloud.Error{Code: hcloud.ErrorCodeServerAlreadyAdded, Message: "already added"}
	}

	// Add it
	c.placementGroupCache.idMap[pg.ID].Servers = append(c.placementGroupCache.idMap[pg.ID].Servers, server.ID)
	return nil
}

func (c *cacheHCloudClient) RemoveServerFromPlacementGroup(_ context.Context, server *hcloud.Server) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	cached, found := c.serverCache.idMap[server.ID]
	if !found {
		return hcloud.Error{Code: hcloud.ErrorCodeNotFound, Message: "not found"}
	}

	for _, pg := range c.placementGroupCache.idMap {
		pg.Servers = slices.DeleteFunc(pg.Servers, func(id int64) bool { return id == server.ID })
	}
	cached.PlacementGroup = nil
	return nil
}

func (c *cacheHCloudClient) EnableRescueSystem(_ context.Context, _ *hcloud.Server, _ *hcloud.ServerEnableRescueOpts) (result hcloud.ServerEnableRescueResult, reterr error) {
	return result, nil
}

func (c *cacheHCloudClient) Reboot(_ context.Context, _ *hcloud.Server) (*hcloud.Action, error) {
	action := &hcloud.Action{
		ID: 1,
	}
	return action, nil
}

func (c *cacheHCloudClient) GetAction(_ context.Context, _ int64) (*hcloud.Action, error) {
	action := &hcloud.Action{
		ID: 1,
	}
	return action, nil
}

func isIntInList(list []int64, str int64) bool {
	for _, s := range list {
		if s == str {
			return true
		}
	}
	return false
}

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

// Package hcloudclient defines and implements the interface for talking to Hetzner HCloud API.
package hcloudclient

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"runtime/debug"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	caphversion "github.com/syself/cluster-api-provider-hetzner/pkg/version"
)

// ErrUnauthorized means that the API call is unauthorized.
var ErrUnauthorized = fmt.Errorf("unauthorized")

// wrapUnauthorized wraps err as ErrUnauthorized when the hcloud API reports the call as
// unauthorized, so callers can detect it with errors.Is. It returns err unchanged otherwise.
func wrapUnauthorized(err error) error {
	if hcloud.IsError(err, hcloud.ErrorCodeUnauthorized) {
		return fmt.Errorf("%w: %w", ErrUnauthorized, err)
	}
	return err
}

// Client collects all methods used by the controller in the hcloud cloud API.
type Client interface {
	CreateLoadBalancer(context.Context, hcloud.LoadBalancerCreateOpts) (*hcloud.LoadBalancer, error)
	DeleteLoadBalancer(context.Context, int64) error
	ListLoadBalancers(context.Context, hcloud.LoadBalancerListOpts) ([]*hcloud.LoadBalancer, error)
	AttachLoadBalancerToNetwork(context.Context, *hcloud.LoadBalancer, hcloud.LoadBalancerAttachToNetworkOpts) error
	ChangeLoadBalancerType(context.Context, *hcloud.LoadBalancer, hcloud.LoadBalancerChangeTypeOpts) error
	ChangeLoadBalancerAlgorithm(context.Context, *hcloud.LoadBalancer, hcloud.LoadBalancerChangeAlgorithmOpts) error
	UpdateLoadBalancer(context.Context, *hcloud.LoadBalancer, hcloud.LoadBalancerUpdateOpts) (*hcloud.LoadBalancer, error)
	AddTargetServerToLoadBalancer(context.Context, hcloud.LoadBalancerAddServerTargetOpts, *hcloud.LoadBalancer) error
	DeleteTargetServerOfLoadBalancer(context.Context, *hcloud.LoadBalancer, *hcloud.Server) error
	AddIPTargetToLoadBalancer(context.Context, hcloud.LoadBalancerAddIPTargetOpts, *hcloud.LoadBalancer) error
	DeleteIPTargetOfLoadBalancer(context.Context, *hcloud.LoadBalancer, net.IP) error
	AddServiceToLoadBalancer(context.Context, *hcloud.LoadBalancer, hcloud.LoadBalancerAddServiceOpts) error
	UpdateServiceOnLoadBalancer(context.Context, *hcloud.LoadBalancer, int, hcloud.LoadBalancerUpdateServiceOpts) error
	DeleteServiceFromLoadBalancer(context.Context, *hcloud.LoadBalancer, int) error
	ListImages(context.Context, hcloud.ImageListOpts) ([]*hcloud.Image, error)
	CreateServer(context.Context, hcloud.ServerCreateOpts) (hcloud.ServerCreateResult, error)
	RebuildServer(context.Context, *hcloud.Server, hcloud.ServerRebuildOpts) (hcloud.ServerRebuildResult, error)
	UpdateServer(context.Context, *hcloud.Server, hcloud.ServerUpdateOpts) (*hcloud.Server, error)
	AttachServerToNetwork(context.Context, *hcloud.Server, hcloud.ServerAttachToNetworkOpts) error
	DetachServerFromNetwork(context.Context, *hcloud.Server, hcloud.ServerDetachFromNetworkOpts) error
	DetachVolume(context.Context, *hcloud.Volume) error
	ListServers(context.Context, hcloud.ServerListOpts) ([]*hcloud.Server, error)
	GetServer(context.Context, int64) (*hcloud.Server, error)
	DeleteServer(context.Context, *hcloud.Server) error
	ListServerTypes(context.Context) ([]*hcloud.ServerType, error)
	GetServerType(context.Context, string) (*hcloud.ServerType, error)
	PowerOnServer(context.Context, *hcloud.Server) error
	PowerOffServer(context.Context, *hcloud.Server) error
	ShutdownServer(context.Context, *hcloud.Server) error
	RebootServer(context.Context, *hcloud.Server) error
	CreateNetwork(context.Context, hcloud.NetworkCreateOpts) (*hcloud.Network, error)
	ListNetworks(context.Context, hcloud.NetworkListOpts) ([]*hcloud.Network, error)
	DeleteNetwork(context.Context, *hcloud.Network) error
	ListSSHKeys(context.Context, hcloud.SSHKeyListOpts) ([]*hcloud.SSHKey, error)
	CreatePlacementGroup(context.Context, hcloud.PlacementGroupCreateOpts) (*hcloud.PlacementGroup, error)
	DeletePlacementGroup(context.Context, int64) error
	ListPlacementGroups(context.Context, hcloud.PlacementGroupListOpts) ([]*hcloud.PlacementGroup, error)
	AddServerToPlacementGroup(context.Context, *hcloud.Server, *hcloud.PlacementGroup) error
	RemoveServerFromPlacementGroup(context.Context, *hcloud.Server) error

	EnableRescueSystem(context.Context, *hcloud.Server, *hcloud.ServerEnableRescueOpts) (hcloud.ServerEnableRescueResult, error)

	Reboot(context.Context, *hcloud.Server) (*hcloud.Action, error)

	GetAction(ctx context.Context, actionID int64) (*hcloud.Action, error)
	ListServerActions(context.Context, *hcloud.Server, hcloud.ActionListOpts) ([]*hcloud.Action, error)
}

// Factory is the interface for creating new Client objects.
type Factory interface {
	// NewClient returns a new Client in the real implementation, and the shared global Client in the fake implementation.
	NewClient(hcloudToken string) Client
}

// LoggingTransport is a struct for creating new logger for hcloud API.
type LoggingTransport struct {
	roundTripper http.RoundTripper
	hcloudToken  string
}

var replaceHex = regexp.MustCompile(`0x[0123456789abcdef]+`)

// RoundTrip is used for logging api calls to hcloud API.
func (lt *LoggingTransport) RoundTrip(req *http.Request) (resp *http.Response, err error) {
	stack := replaceHex.ReplaceAllString(string(debug.Stack()), "0xX")
	resp, err = lt.roundTripper.RoundTrip(req)
	token := lt.hcloudToken[:5] + "..."
	logger := ctrl.LoggerFrom(req.Context()).WithName("hcloud-api")
	req.Context()
	if err != nil {
		logger.V(1).Info("hcloud API called. Error.", "err", err, "method", req.Method, "url", req.URL, "hcloud_token", token, "stack", stack)
		return resp, err
	}
	logger.V(1).Info("hcloud API called", "statusCode", resp.StatusCode, "method", req.Method, "url", req.URL, "hcloud_token", token, "stack", stack)
	return resp, nil
}

// DebugAPICalls loggs all hcloud API calls if true.
var DebugAPICalls bool

// NewClient creates new HCloud clients.
func (f *factory) NewClient(hcloudToken string) Client {
	httpClient := &http.Client{}

	hcloudClient := realClient{client: hcloud.NewClient(
		hcloud.WithToken(hcloudToken),
		hcloud.WithApplication("cluster-api-provider-hetzner", caphversion.Get().String()),
		hcloud.WithInstrumentation(metrics.Registry),
		hcloud.WithHTTPClient(httpClient),
	)}
	if DebugAPICalls {
		httpClient.Transport = &LoggingTransport{
			roundTripper: httpClient.Transport,
			hcloudToken:  hcloudToken,
		}
	}
	return &hcloudClient
}

type factory struct{}

var _ = Factory(&factory{})

// NewFactory creates a new factory for HCloud clients.
func NewFactory() Factory {
	return &factory{}
}

var _ Client = &realClient{}

type realClient struct {
	client *hcloud.Client
}

func (c *realClient) CreateLoadBalancer(ctx context.Context, opts hcloud.LoadBalancerCreateOpts) (*hcloud.LoadBalancer, error) {
	res, _, err := c.client.LoadBalancer.Create(ctx, opts)
	return res.LoadBalancer, wrapUnauthorized(err)
}

func (c *realClient) DeleteLoadBalancer(ctx context.Context, id int64) error {
	_, _, err := c.client.LoadBalancer.DeleteWithResult(ctx, &hcloud.LoadBalancer{ID: id})
	return wrapUnauthorized(err)
}

func (c *realClient) ListLoadBalancers(ctx context.Context, opts hcloud.LoadBalancerListOpts) ([]*hcloud.LoadBalancer, error) {
	resp, err := c.client.LoadBalancer.AllWithOpts(ctx, opts)
	return resp, wrapUnauthorized(err)
}

func (c *realClient) AttachLoadBalancerToNetwork(ctx context.Context, lb *hcloud.LoadBalancer, opts hcloud.LoadBalancerAttachToNetworkOpts) error {
	_, _, err := c.client.LoadBalancer.AttachToNetwork(ctx, lb, opts)
	return wrapUnauthorized(err)
}

func (c *realClient) ChangeLoadBalancerType(ctx context.Context, lb *hcloud.LoadBalancer, opts hcloud.LoadBalancerChangeTypeOpts) error {
	_, _, err := c.client.LoadBalancer.ChangeType(ctx, lb, opts)
	return wrapUnauthorized(err)
}

func (c *realClient) ChangeLoadBalancerAlgorithm(ctx context.Context, lb *hcloud.LoadBalancer, opts hcloud.LoadBalancerChangeAlgorithmOpts) error {
	_, _, err := c.client.LoadBalancer.ChangeAlgorithm(ctx, lb, opts)
	return wrapUnauthorized(err)
}

func (c *realClient) UpdateLoadBalancer(ctx context.Context, lb *hcloud.LoadBalancer, opts hcloud.LoadBalancerUpdateOpts) (*hcloud.LoadBalancer, error) {
	res, _, err := c.client.LoadBalancer.Update(ctx, lb, opts)
	return res, wrapUnauthorized(err)
}

func (c *realClient) AddTargetServerToLoadBalancer(ctx context.Context, opts hcloud.LoadBalancerAddServerTargetOpts, lb *hcloud.LoadBalancer) error {
	_, _, err := c.client.LoadBalancer.AddServerTarget(ctx, lb, opts)
	return wrapUnauthorized(err)
}

func (c *realClient) AddIPTargetToLoadBalancer(ctx context.Context, opts hcloud.LoadBalancerAddIPTargetOpts, lb *hcloud.LoadBalancer) error {
	_, _, err := c.client.LoadBalancer.AddIPTarget(ctx, lb, opts)
	return wrapUnauthorized(err)
}

func (c *realClient) DeleteTargetServerOfLoadBalancer(ctx context.Context, lb *hcloud.LoadBalancer, server *hcloud.Server) error {
	_, _, err := c.client.LoadBalancer.RemoveServerTarget(ctx, lb, server)
	return wrapUnauthorized(err)
}

func (c *realClient) DeleteIPTargetOfLoadBalancer(ctx context.Context, lb *hcloud.LoadBalancer, ip net.IP) error {
	_, _, err := c.client.LoadBalancer.RemoveIPTarget(ctx, lb, ip)
	return wrapUnauthorized(err)
}

func (c *realClient) AddServiceToLoadBalancer(ctx context.Context, lb *hcloud.LoadBalancer, opts hcloud.LoadBalancerAddServiceOpts) error {
	_, _, err := c.client.LoadBalancer.AddService(ctx, lb, opts)
	return wrapUnauthorized(err)
}

func (c *realClient) UpdateServiceOnLoadBalancer(ctx context.Context, lb *hcloud.LoadBalancer, listenPort int, opts hcloud.LoadBalancerUpdateServiceOpts) error {
	_, _, err := c.client.LoadBalancer.UpdateService(ctx, lb, listenPort, opts)
	return wrapUnauthorized(err)
}

func (c *realClient) DeleteServiceFromLoadBalancer(ctx context.Context, lb *hcloud.LoadBalancer, listenPort int) error {
	_, _, err := c.client.LoadBalancer.DeleteService(ctx, lb, listenPort)
	return wrapUnauthorized(err)
}

func (c *realClient) ListImages(ctx context.Context, opts hcloud.ImageListOpts) ([]*hcloud.Image, error) {
	res, err := c.client.Image.AllWithOpts(ctx, opts)
	return res, wrapUnauthorized(err)
}

func (c *realClient) CreateServer(ctx context.Context, opts hcloud.ServerCreateOpts) (hcloud.ServerCreateResult, error) {
	res, _, err := c.client.Server.Create(ctx, opts)
	return res, wrapUnauthorized(err)
}

func (c *realClient) RebuildServer(ctx context.Context, server *hcloud.Server, opts hcloud.ServerRebuildOpts) (hcloud.ServerRebuildResult, error) {
	res, _, err := c.client.Server.RebuildWithResult(ctx, server, opts)
	return res, wrapUnauthorized(err)
}

func (c *realClient) UpdateServer(ctx context.Context, server *hcloud.Server, opts hcloud.ServerUpdateOpts) (*hcloud.Server, error) {
	res, _, err := c.client.Server.Update(ctx, server, opts)
	return res, wrapUnauthorized(err)
}

func (c *realClient) AttachServerToNetwork(ctx context.Context, server *hcloud.Server, opts hcloud.ServerAttachToNetworkOpts) error {
	_, _, err := c.client.Server.AttachToNetwork(ctx, server, opts)
	return wrapUnauthorized(err)
}

func (c *realClient) DetachServerFromNetwork(ctx context.Context, server *hcloud.Server, opts hcloud.ServerDetachFromNetworkOpts) error {
	_, _, err := c.client.Server.DetachFromNetwork(ctx, server, opts)
	return wrapUnauthorized(err)
}

func (c *realClient) DetachVolume(ctx context.Context, volume *hcloud.Volume) error {
	_, _, err := c.client.Volume.Detach(ctx, volume)
	return wrapUnauthorized(err)
}

func (c *realClient) ListServers(ctx context.Context, opts hcloud.ServerListOpts) ([]*hcloud.Server, error) {
	resp, err := c.client.Server.AllWithOpts(ctx, opts)
	return resp, wrapUnauthorized(err)
}

// GetServer retrieves a server by its ID.
// It returns both server and error as nil when the server does not exist, as hcloud-go's GetByID
// returns nil for non-existent server without an error.
func (c *realClient) GetServer(ctx context.Context, id int64) (*hcloud.Server, error) {
	res, _, err := c.client.Server.GetByID(ctx, id)
	return res, wrapUnauthorized(err)
}

func (c *realClient) ListServerTypes(ctx context.Context) ([]*hcloud.ServerType, error) {
	resp, err := c.client.ServerType.All(ctx)
	return resp, wrapUnauthorized(err)
}

func (c *realClient) GetServerType(ctx context.Context, name string) (*hcloud.ServerType, error) {
	res, _, err := c.client.ServerType.GetByName(ctx, name)
	return res, wrapUnauthorized(err)
}

func (c *realClient) ShutdownServer(ctx context.Context, server *hcloud.Server) error {
	_, _, err := c.client.Server.Shutdown(ctx, server)
	return wrapUnauthorized(err)
}

func (c *realClient) RebootServer(ctx context.Context, server *hcloud.Server) error {
	_, _, err := c.client.Server.Reboot(ctx, server)
	return wrapUnauthorized(err)
}

func (c *realClient) PowerOnServer(ctx context.Context, server *hcloud.Server) error {
	_, _, err := c.client.Server.Poweron(ctx, server)
	return wrapUnauthorized(err)
}

func (c *realClient) PowerOffServer(ctx context.Context, server *hcloud.Server) error {
	_, _, err := c.client.Server.Poweroff(ctx, server)
	return wrapUnauthorized(err)
}

func (c *realClient) DeleteServer(ctx context.Context, server *hcloud.Server) error {
	_, _, err := c.client.Server.DeleteWithResult(ctx, server)
	return wrapUnauthorized(err)
}

func (c *realClient) CreateNetwork(ctx context.Context, opts hcloud.NetworkCreateOpts) (*hcloud.Network, error) {
	res, _, err := c.client.Network.Create(ctx, opts)
	return res, wrapUnauthorized(err)
}

func (c *realClient) ListNetworks(ctx context.Context, opts hcloud.NetworkListOpts) ([]*hcloud.Network, error) {
	resp, err := c.client.Network.AllWithOpts(ctx, opts)
	return resp, wrapUnauthorized(err)
}

func (c *realClient) DeleteNetwork(ctx context.Context, network *hcloud.Network) error {
	_, err := c.client.Network.Delete(ctx, network)
	return wrapUnauthorized(err)
}

func (c *realClient) ListSSHKeys(ctx context.Context, opts hcloud.SSHKeyListOpts) ([]*hcloud.SSHKey, error) {
	res, _, err := c.client.SSHKey.List(ctx, opts)
	return res, wrapUnauthorized(err)
}

func (c *realClient) CreatePlacementGroup(ctx context.Context, opts hcloud.PlacementGroupCreateOpts) (*hcloud.PlacementGroup, error) {
	res, _, err := c.client.PlacementGroup.Create(ctx, opts)
	return res.PlacementGroup, wrapUnauthorized(err)
}

func (c *realClient) DeletePlacementGroup(ctx context.Context, id int64) error {
	_, err := c.client.PlacementGroup.Delete(ctx, &hcloud.PlacementGroup{ID: id})
	return wrapUnauthorized(err)
}

func (c *realClient) ListPlacementGroups(ctx context.Context, opts hcloud.PlacementGroupListOpts) ([]*hcloud.PlacementGroup, error) {
	res, err := c.client.PlacementGroup.AllWithOpts(ctx, opts)
	return res, wrapUnauthorized(err)
}

func (c *realClient) AddServerToPlacementGroup(ctx context.Context, server *hcloud.Server, pg *hcloud.PlacementGroup) error {
	_, _, err := c.client.Server.AddToPlacementGroup(ctx, server, pg)
	return wrapUnauthorized(err)
}

func (c *realClient) RemoveServerFromPlacementGroup(ctx context.Context, server *hcloud.Server) error {
	_, _, err := c.client.Server.RemoveFromPlacementGroup(ctx, server)
	return wrapUnauthorized(err)
}

func (c *realClient) EnableRescueSystem(ctx context.Context, server *hcloud.Server, rescueOpts *hcloud.ServerEnableRescueOpts) (result hcloud.ServerEnableRescueResult, reterr error) {
	result, _, err := c.client.Server.EnableRescue(ctx, server, *rescueOpts)
	if err != nil {
		return result, wrapUnauthorized(fmt.Errorf("EnableRescue failed for %d: %w", server.ID, err))
	}
	return result, nil
}

func (c *realClient) Reboot(ctx context.Context, server *hcloud.Server) (*hcloud.Action, error) {
	action, _, err := c.client.Server.Reboot(ctx, server)
	if err != nil {
		return action, wrapUnauthorized(fmt.Errorf("Reboot failed for %d: %w", server.ID, err))
	}
	return action, nil
}

func (c *realClient) ListServerActions(ctx context.Context, server *hcloud.Server, opts hcloud.ActionListOpts) ([]*hcloud.Action, error) {
	actions, _, err := c.client.Server.Action.ListFor(ctx, server, opts)
	return actions, wrapUnauthorized(err)
}

func (c *realClient) GetAction(ctx context.Context, actionID int64) (*hcloud.Action, error) {
	action, _, err := c.client.Action.GetByID(ctx, actionID)
	if err != nil {
		return action, wrapUnauthorized(fmt.Errorf("getting hcloud action failed: %w", err))
	}
	// GetByID returns a nil action and no error when the action does not exist.
	// Return an error instead, so callers can rely on the action being non-nil when err is nil.
	if action == nil {
		return nil, fmt.Errorf("hcloud action %d not found", actionID)
	}
	return action, nil
}

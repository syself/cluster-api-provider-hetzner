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

// Package robotclient contains the interface to speak to Hetzner robot API.
package robotclient

import (
	"crypto/tls"
	"net/http"
	"regexp"
	"runtime/debug"
	"time"

	"github.com/go-logr/logr"
	hrobot "github.com/syself/hrobot-go"
	"github.com/syself/hrobot-go/models"
	ctrl "sigs.k8s.io/controller-runtime"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta1"
)

// requestTimeout is the timeout for one call to the Robot API, including the time to read the body.
// Robot may still run a request after we stopped waiting for the answer. We would then send the same
// request again, for example a second reboot. A short timeout would make this more likely, so we wait
// for one minute.
const requestTimeout = time.Minute

// Client collects all methods used by the controller in the robot API.
type Client interface {
	ValidateCredentials() error

	RebootBMServer(int, infrav1.RebootType) (*models.ResetPost, error)
	ListBMServers() ([]models.Server, error)
	SetBMServerName(int, string) (*models.Server, error)
	GetBMServer(int) (*models.Server, error)
	ListSSHKeys() ([]models.Key, error)
	SetSSHKey(name, publickey string) (*models.Key, error)
	SetBootRescue(id int, fingerprint string) (*models.Rescue, error)
	GetBootRescue(id int) (*models.Rescue, error)
	DeleteBootRescue(id int) (*models.Rescue, error)
	GetReboot(int) (*models.Reset, error)
}

// Factory is the interface for creating new Client objects.
type Factory interface {
	NewClient(Credentials) Client
}

// LoggingTransport is a struct for creating new logger for robot API.
type LoggingTransport struct {
	roundTripper http.RoundTripper
	log          logr.Logger
}

var replaceHex = regexp.MustCompile(`0x[0123456789abcdef]+`)

// RoundTrip is used for logging api calls to robot API.
func (lt *LoggingTransport) RoundTrip(req *http.Request) (resp *http.Response, err error) {
	stack := replaceHex.ReplaceAllString(string(debug.Stack()), "0xX")

	resp, err = lt.roundTripper.RoundTrip(req)
	if err != nil {
		lt.log.V(1).Info("hetzner robot API. Error.", "err", err, "method", req.Method, "url", req.URL, "stack", stack)
		return resp, err
	}
	lt.log.V(1).Info("hetzner robot API called.", "statusCode", resp.StatusCode, "method", req.Method, "url", req.URL, "stack", stack)
	return resp, nil
}

// NewClient creates new robot clients.
func (f *factory) NewClient(creds Credentials) Client {
	client := &http.Client{
		Timeout: f.timeout,
		Transport: &LoggingTransport{
			roundTripper: f.transport,
			log:          ctrl.Log.WithName("robot-api"),
		},
	}
	return &realHetznerRobotClient{
		client: hrobot.NewBasicAuthClientWithCustomHttpClient(creds.Username, creds.Password, client),
	}
}

type factory struct {
	timeout time.Duration
	// transport is shared by all clients of this factory, so that they can reuse connections.
	transport http.RoundTripper
}

var _ = Factory(&factory{})

// NewFactory creates a new factory for Robot API clients.
func NewFactory() Factory {
	return &factory{timeout: requestTimeout, transport: newTransport()}
}

// newTransport returns a transport that only uses HTTP/1.1. Robot also supports HTTP/2, but there Go
// keeps using the same connection after a timeout. If that connection is dead, every retry times out
// too. With HTTP/1.1, Go closes the connection after a timeout and the retry can use a new one.
func newTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Protocols = new(http.Protocols)
	transport.Protocols.SetHTTP1(true)
	// The TLS config from Clone still offers HTTP/2 to the server, so we replace it.
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	return transport
}

var _ = Client(&realHetznerRobotClient{})

type realHetznerRobotClient struct {
	client   hrobot.RobotClient
	userName string
	password string
}

func (c *realHetznerRobotClient) UserName() string {
	return c.userName
}

func (c *realHetznerRobotClient) Password() string {
	return c.password
}

func (c *realHetznerRobotClient) ValidateCredentials() error {
	return c.client.ValidateCredentials()
}

func (c *realHetznerRobotClient) RebootBMServer(id int, rebootType infrav1.RebootType) (*models.ResetPost, error) {
	return c.client.ResetSet(id, &models.ResetSetInput{Type: string(rebootType)})
}

func (c *realHetznerRobotClient) ListBMServers() ([]models.Server, error) {
	return c.client.ServerGetList()
}

func (c *realHetznerRobotClient) ListBMKeys() ([]models.Key, error) {
	return c.client.KeyGetList()
}

func (c *realHetznerRobotClient) SetBMServerName(id int, name string) (*models.Server, error) {
	return c.client.ServerSetName(id, &models.ServerSetNameInput{Name: name})
}

func (c *realHetznerRobotClient) GetBMServer(id int) (*models.Server, error) {
	return c.client.ServerGet(id)
}

func (c *realHetznerRobotClient) ListSSHKeys() ([]models.Key, error) {
	return c.client.KeyGetList()
}

func (c *realHetznerRobotClient) SetSSHKey(name, publicKey string) (*models.Key, error) {
	return c.client.KeySet(&models.KeySetInput{Name: name, Data: publicKey})
}

func (c *realHetznerRobotClient) SetBootRescue(id int, fingerprint string) (*models.Rescue, error) {
	return c.client.BootRescueSet(id, &models.RescueSetInput{OS: "linux", AuthorizedKey: fingerprint})
}

func (c *realHetznerRobotClient) GetBootRescue(id int) (*models.Rescue, error) {
	return c.client.BootRescueGet(id)
}

func (c *realHetznerRobotClient) DeleteBootRescue(id int) (*models.Rescue, error) {
	return c.client.BootRescueDelete(id)
}

func (c *realHetznerRobotClient) GetReboot(id int) (*models.Reset, error) {
	return c.client.ResetGet(id)
}

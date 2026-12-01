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

package loadbalancer

import (
	"slices"
	"testing"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"k8s.io/utils/ptr"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta1"
)

func TestHealthCheckDiffers(t *testing.T) {
	const servicePort = 6443
	tests := []struct {
		name     string
		observed hcloud.LoadBalancerServiceHealthCheck
		desired  *infrav1.LoadBalancerHealthCheckSpec
		want     bool
	}{
		{
			name:    "nil desired never differs",
			desired: nil,
			want:    false,
		},
		{
			name:     "https readyz check matches when the load balancer reports it as http with TLS",
			observed: hcloud.LoadBalancerServiceHealthCheck{Protocol: "http", Port: servicePort, HTTP: &hcloud.LoadBalancerServiceHealthCheckHTTP{Path: "/readyz", TLS: true}},
			desired:  &infrav1.LoadBalancerHealthCheckSpec{Protocol: "https", Path: ptr.To("/readyz")},
			want:     false,
		},
		{
			name:     "protocol change from tcp to https",
			observed: hcloud.LoadBalancerServiceHealthCheck{Protocol: "tcp", Port: servicePort},
			desired:  &infrav1.LoadBalancerHealthCheckSpec{Protocol: "https", Path: ptr.To("/readyz")},
			want:     true,
		},
		{
			name:     "path change",
			observed: hcloud.LoadBalancerServiceHealthCheck{Protocol: "http", Port: servicePort, HTTP: &hcloud.LoadBalancerServiceHealthCheckHTTP{Path: "/healthz", TLS: true}},
			desired:  &infrav1.LoadBalancerHealthCheckSpec{Protocol: "https", Path: ptr.To("/readyz")},
			want:     true,
		},
		{
			name:     "tls flips when https desired but observed is plain http",
			observed: hcloud.LoadBalancerServiceHealthCheck{Protocol: "http", Port: servicePort, HTTP: &hcloud.LoadBalancerServiceHealthCheckHTTP{Path: "/readyz", TLS: false}},
			desired:  &infrav1.LoadBalancerHealthCheckSpec{Protocol: "https", Path: ptr.To("/readyz")},
			want:     true,
		},
		{
			name:     "custom port differs from default",
			observed: hcloud.LoadBalancerServiceHealthCheck{Protocol: "tcp", Port: servicePort},
			desired:  &infrav1.LoadBalancerHealthCheckSpec{Protocol: "tcp", Port: ptr.To(8443)},
			want:     true,
		},
		{
			name:     "interval differs",
			observed: hcloud.LoadBalancerServiceHealthCheck{Protocol: "tcp", Port: servicePort, Interval: 15 * time.Second},
			desired:  &infrav1.LoadBalancerHealthCheckSpec{Protocol: "tcp", IntervalSeconds: ptr.To(5)},
			want:     true,
		},
		{
			name:     "status codes differ",
			observed: hcloud.LoadBalancerServiceHealthCheck{Protocol: "http", Port: servicePort, HTTP: &hcloud.LoadBalancerServiceHealthCheckHTTP{Path: "/readyz", TLS: true, StatusCodes: []string{"2??"}}},
			desired:  &infrav1.LoadBalancerHealthCheckSpec{Protocol: "https", Path: ptr.To("/readyz"), StatusCodes: []string{"200"}},
			want:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := healthCheckDiffers(tt.observed, tt.desired, servicePort); got != tt.want {
				t.Errorf("healthCheckDiffers() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHealthCheckAddOpts(t *testing.T) {
	if got := healthCheckAddOpts(nil, 6443); got != nil {
		t.Fatalf("healthCheckAddOpts(nil) = %v, want nil so the service keeps the default TCP check", got)
	}

	hc := fullHealthCheckSpec()
	got := healthCheckAddOpts(hc, 6443)
	if got == nil {
		t.Fatal("healthCheckAddOpts() = nil, want opts")
	}
	if string(got.Protocol) != "http" {
		t.Errorf("Protocol = %q, want http, because the API takes an https check as http with TLS", got.Protocol)
	}
	if got.Port == nil || *got.Port != 6443 {
		t.Errorf("Port = %v, want the service port 6443", got.Port)
	}
	if got.Retries == nil || *got.Retries != 2 {
		t.Errorf("Retries = %v, want 2", got.Retries)
	}
	if got.Interval == nil || *got.Interval != 5*time.Second {
		t.Errorf("Interval = %v, want 5s from intervalSeconds 5", got.Interval)
	}
	if got.Timeout == nil || *got.Timeout != 3*time.Second {
		t.Errorf("Timeout = %v, want 3s from timeoutSeconds 3", got.Timeout)
	}
	if got.HTTP == nil || got.HTTP.Path == nil || *got.HTTP.Path != "/readyz" {
		t.Fatalf("HTTP path = %v, want /readyz", got.HTTP)
	}
	if got.HTTP.Domain == nil || *got.HTTP.Domain != "example.com" {
		t.Errorf("HTTP.Domain = %v, want example.com", got.HTTP.Domain)
	}
	if got.HTTP.Response == nil || *got.HTTP.Response != "ok" {
		t.Errorf("HTTP.Response = %v, want ok", got.HTTP.Response)
	}
	if !slices.Equal(got.HTTP.StatusCodes, []string{"200"}) {
		t.Errorf("HTTP.StatusCodes = %v, want [200]", got.HTTP.StatusCodes)
	}
	if got.HTTP.TLS == nil || !*got.HTTP.TLS {
		t.Errorf("HTTP.TLS = %v, want true for https", got.HTTP.TLS)
	}
}

// fullHealthCheckSpec sets every field, so a builder that drops one is caught.
func fullHealthCheckSpec() *infrav1.LoadBalancerHealthCheckSpec {
	return &infrav1.LoadBalancerHealthCheckSpec{
		Protocol:        "https",
		Path:            ptr.To("/readyz"),
		Domain:          ptr.To("example.com"),
		Response:        ptr.To("ok"),
		StatusCodes:     []string{"200"},
		IntervalSeconds: ptr.To(5),
		TimeoutSeconds:  ptr.To(3),
		Retries:         ptr.To(2),
	}
}

func TestHealthCheckAddOptsTCPHasNoHTTP(t *testing.T) {
	got := healthCheckAddOpts(&infrav1.LoadBalancerHealthCheckSpec{Protocol: "tcp"}, 6443)
	if got == nil {
		t.Fatal("healthCheckAddOpts() = nil, want opts")
	}
	if got.HTTP != nil {
		t.Errorf("HTTP = %v, want nil for a tcp check", got.HTTP)
	}
}

func TestHealthCheckCreateOpts(t *testing.T) {
	if got := healthCheckCreateOpts(nil, 6443); got != nil {
		t.Fatalf("healthCheckCreateOpts(nil) = %v, want nil so the service keeps the default TCP check", got)
	}

	got := healthCheckCreateOpts(fullHealthCheckSpec(), 6443)
	if got == nil {
		t.Fatal("healthCheckCreateOpts() = nil, want opts")
	}
	if string(got.Protocol) != "http" {
		t.Errorf("Protocol = %q, want http, because the API takes an https check as http with TLS", got.Protocol)
	}
	if got.Port == nil || *got.Port != 6443 {
		t.Errorf("Port = %v, want the service port 6443", got.Port)
	}
	if got.Retries == nil || *got.Retries != 2 {
		t.Errorf("Retries = %v, want 2", got.Retries)
	}
	if got.Interval == nil || *got.Interval != 5*time.Second {
		t.Errorf("Interval = %v, want 5s from intervalSeconds 5", got.Interval)
	}
	if got.Timeout == nil || *got.Timeout != 3*time.Second {
		t.Errorf("Timeout = %v, want 3s from timeoutSeconds 3", got.Timeout)
	}
	if got.HTTP == nil || got.HTTP.Path == nil || *got.HTTP.Path != "/readyz" {
		t.Fatalf("HTTP path = %v, want /readyz", got.HTTP)
	}
	if got.HTTP.Domain == nil || *got.HTTP.Domain != "example.com" {
		t.Errorf("HTTP.Domain = %v, want example.com", got.HTTP.Domain)
	}
	if got.HTTP.Response == nil || *got.HTTP.Response != "ok" {
		t.Errorf("HTTP.Response = %v, want ok", got.HTTP.Response)
	}
	if !slices.Equal(got.HTTP.StatusCodes, []string{"200"}) {
		t.Errorf("HTTP.StatusCodes = %v, want [200]", got.HTTP.StatusCodes)
	}
	if got.HTTP.TLS == nil || !*got.HTTP.TLS {
		t.Errorf("HTTP.TLS = %v, want true for https", got.HTTP.TLS)
	}
}

func TestHealthCheckCreateOptsTCPHasNoHTTP(t *testing.T) {
	got := healthCheckCreateOpts(&infrav1.LoadBalancerHealthCheckSpec{Protocol: "tcp"}, 6443)
	if got == nil {
		t.Fatal("healthCheckCreateOpts() = nil, want opts")
	}
	if got.HTTP != nil {
		t.Errorf("HTTP = %v, want nil for a tcp check", got.HTTP)
	}
}

func TestHealthCheckMigratesToHTTP(t *testing.T) {
	tests := []struct {
		name     string
		observed hcloud.LoadBalancerServiceHealthCheck
		desired  *infrav1.LoadBalancerHealthCheckSpec
		want     bool
	}{
		{
			name:    "nil desired is not a migration",
			desired: nil,
			want:    false,
		},
		{
			name:     "tcp to http is a gated migration",
			observed: hcloud.LoadBalancerServiceHealthCheck{Protocol: "tcp"},
			desired:  &infrav1.LoadBalancerHealthCheckSpec{Protocol: "http", Path: ptr.To("/readyz")},
			want:     true,
		},
		{
			name:     "tcp to https is a gated migration",
			observed: hcloud.LoadBalancerServiceHealthCheck{Protocol: "tcp"},
			desired:  &infrav1.LoadBalancerHealthCheckSpec{Protocol: "https", Path: ptr.To("/readyz")},
			want:     true,
		},
		{
			name:     "tcp to tcp is not a migration",
			observed: hcloud.LoadBalancerServiceHealthCheck{Protocol: "tcp"},
			desired:  &infrav1.LoadBalancerHealthCheckSpec{Protocol: "tcp"},
			want:     false,
		},
		{
			name:     "a path change within http is not a migration",
			observed: hcloud.LoadBalancerServiceHealthCheck{Protocol: "http", HTTP: &hcloud.LoadBalancerServiceHealthCheckHTTP{Path: "/healthz"}},
			desired:  &infrav1.LoadBalancerHealthCheckSpec{Protocol: "http", Path: ptr.To("/readyz")},
			want:     false,
		},
		{
			name:     "https observed as http with TLS is not a migration",
			observed: hcloud.LoadBalancerServiceHealthCheck{Protocol: "http", HTTP: &hcloud.LoadBalancerServiceHealthCheckHTTP{Path: "/readyz", TLS: true}},
			desired:  &infrav1.LoadBalancerHealthCheckSpec{Protocol: "https", Path: ptr.To("/readyz")},
			want:     false,
		},
		{
			name:     "http to https stays within http and is not gated as a tcp migration",
			observed: hcloud.LoadBalancerServiceHealthCheck{Protocol: "http", HTTP: &hcloud.LoadBalancerServiceHealthCheckHTTP{Path: "/readyz"}},
			desired:  &infrav1.LoadBalancerHealthCheckSpec{Protocol: "https", Path: ptr.To("/readyz")},
			want:     false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := healthCheckMigratesToHTTP(tt.observed, tt.desired); got != tt.want {
				t.Errorf("healthCheckMigratesToHTTP() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHealthCheckUpdateOpts(t *testing.T) {
	if got := healthCheckUpdateOpts(nil, 6443); got != nil {
		t.Fatalf("healthCheckUpdateOpts(nil) = %v, want nil", got)
	}

	hc := fullHealthCheckSpec()
	hc.Port = ptr.To(8443)
	got := healthCheckUpdateOpts(hc, 6443)
	if got == nil {
		t.Fatal("healthCheckUpdateOpts() = nil, want opts")
	}
	if string(got.Protocol) != "http" {
		t.Errorf("Protocol = %q, want http, because the API takes an https check as http with TLS", got.Protocol)
	}
	if got.Port == nil || *got.Port != 8443 {
		t.Errorf("Port = %v, want the explicit 8443", got.Port)
	}
	if got.Interval == nil || *got.Interval != 5*time.Second {
		t.Errorf("Interval = %v, want 5s from intervalSeconds 5", got.Interval)
	}
	if got.Timeout == nil || *got.Timeout != 3*time.Second {
		t.Errorf("Timeout = %v, want 3s from timeoutSeconds 3", got.Timeout)
	}
	if got.HTTP == nil || got.HTTP.Path == nil || *got.HTTP.Path != "/readyz" {
		t.Fatalf("HTTP path = %v, want /readyz", got.HTTP)
	}
	if !slices.Equal(got.HTTP.StatusCodes, []string{"200"}) {
		t.Errorf("HTTP.StatusCodes = %v, want [200]", got.HTTP.StatusCodes)
	}
	if got.HTTP.TLS == nil || !*got.HTTP.TLS {
		t.Errorf("HTTP.TLS = %v, want true for https", got.HTTP.TLS)
	}
}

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

package loadbalancer

import (
	"net"
	"time"

	"github.com/go-logr/logr"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/utils/ptr"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta2"
)

var _ = Describe("Loadbalancer", func() {
	Context("hcloud cluster has network attached", func() {
		var sts *infrav1.LoadBalancerStatus
		BeforeEach(func() {
			sts = statusFromHCloudLB(lb, true, 443, logr.Discard())
		})

		It("should have two targets", func() {
			Expect(sts.Target).To(Equal(targets))
		})
		It("should have the right ip addresses", func() {
			Expect(sts.IPv4).To(Equal(ipv4))
			Expect(sts.IPv6).To(Equal(ipv6))
		})
		It("should have the right internal IP", func() {
			Expect(sts.InternalIP).To(Equal(internalIP))
		})
		It("should be unprotected", func() {
			Expect(sts.Protected).To(Equal(ptr.To(protected)))
		})
		It("should have proxy protocol disabled", func() {
			Expect(sts.ProxyProtocolEnabled).To(Equal(ptr.To(false)))
		})
	})
	Context("hcloud cluster has no network attached", func() {
		var sts *infrav1.LoadBalancerStatus
		BeforeEach(func() {
			sts = statusFromHCloudLB(lb, false, 443, logr.Discard())
		})

		It("should have two targets", func() {
			Expect(sts.Target).To(Equal(targets))
		})
		It("should have the right ip addresses", func() {
			Expect(sts.IPv4).To(Equal(ipv4))
			Expect(sts.IPv6).To(Equal(ipv6))
		})
		It("should have no internal IP", func() {
			Expect(sts.InternalIP).To(Equal(""))
		})
		It("should be unprotected", func() {
			Expect(sts.Protected).To(Equal(ptr.To(protected)))
		})
	})
	Context("hcloud load balancer has no public addresses", func() {
		It("leaves the ip addresses empty", func() {
			sts := statusFromHCloudLB(&hcloud.LoadBalancer{}, false, 6443, logr.Discard())
			Expect(sts.IPv4).To(BeEmpty())
			Expect(sts.IPv6).To(BeEmpty())
		})
		It("leaves IPv4 empty when it is unspecified (0.0.0.0)", func() {
			lbWithUnspecifiedIPv4 := &hcloud.LoadBalancer{
				PublicNet: hcloud.LoadBalancerPublicNet{
					IPv4: hcloud.LoadBalancerPublicNetIPv4{
						IP: net.ParseIP("0.0.0.0"),
					},
				},
			}
			sts := statusFromHCloudLB(lbWithUnspecifiedIPv4, false, 6443, logr.Discard())
			Expect(sts.IPv4).To(BeEmpty())
			Expect(sts.IPv6).To(BeEmpty())
		})
	})
	Context("proxy protocol detection", func() {
		It("reports enabled when the kube-API service has proxy protocol on", func() {
			lbWithProxyProtocol := &hcloud.LoadBalancer{
				Services: []hcloud.LoadBalancerService{
					{ListenPort: 6443, Proxyprotocol: true},
				},
			}
			sts := statusFromHCloudLB(lbWithProxyProtocol, false, 6443, logr.Discard())
			Expect(sts.ProxyProtocolEnabled).To(Equal(ptr.To(true)))
		})
		It("reports disabled when the kube-API port has no matching service", func() {
			sts := statusFromHCloudLB(lb, false, 6443, logr.Discard())
			Expect(sts.ProxyProtocolEnabled).To(Equal(ptr.To(false)))
		})
	})
})

var _ = Describe("createOptsFromSpec", func() {
	var hetznerCluster *infrav1.HetznerCluster
	var wantCreateOpts hcloud.LoadBalancerCreateOpts
	BeforeEach(func() {
		lbType := "lb11"
		lbRegion := "fsn1"
		controlPlaneEndpointPort := 22
		lbPort := 6443
		var networkID int64 = 42

		hetznerCluster = &infrav1.HetznerCluster{
			Spec: infrav1.HetznerClusterSpec{
				ControlPlaneLoadBalancer: infrav1.LoadBalancerSpec{
					Name:      nil,
					Algorithm: infrav1.LoadBalancerAlgorithmTypeLeastConnections,
					Type:      lbType,
					Region:    infrav1.Region(lbRegion),
					Port:      int32(lbPort),
				},
				ControlPlaneEndpoint: infrav1.APIEndpoint{Port: int32(controlPlaneEndpointPort)},
			},
			Status: infrav1.HetznerClusterStatus{
				Network: &infrav1.NetworkStatus{ID: networkID},
			},
		}
		hetznerCluster.Name = "hetzner-cluster"

		publicInterface := true
		proxyprotocol := false

		wantCreateOpts = hcloud.LoadBalancerCreateOpts{
			LoadBalancerType: &hcloud.LoadBalancerType{Name: lbType},
			Name:             "",
			Algorithm:        &hcloud.LoadBalancerAlgorithm{Type: hcloud.LoadBalancerAlgorithmTypeLeastConnections},
			Location:         &hcloud.Location{Name: lbRegion},
			Network:          &hcloud.Network{ID: networkID},
			Labels:           map[string]string{hetznerCluster.ClusterTagKey(): string(infrav1.ResourceLifecycleOwned)},
			PublicInterface:  &publicInterface,
			Services: []hcloud.LoadBalancerCreateOptsService{
				{
					Protocol:        hcloud.LoadBalancerServiceProtocolTCP,
					ListenPort:      &controlPlaneEndpointPort,
					DestinationPort: &lbPort,
					Proxyprotocol:   &proxyprotocol,
				},
			},
		}
	})

	It("creates specs for cluster without network", func() {
		hetznerCluster.Status.Network = nil
		wantCreateOpts.Network = nil

		createOpts := createOptsFromSpec(hetznerCluster)

		// ignore random name
		createOpts.Name = ""

		Expect(createOpts).To(Equal(wantCreateOpts))
	})

	It("creates specs for cluster with network", func() {
		createOpts := createOptsFromSpec(hetznerCluster)

		// ignore random name
		createOpts.Name = ""

		Expect(createOpts).To(Equal(wantCreateOpts))
	})

	It("creates specs for cluster without load balancer name set", func() {
		hetznerCluster.Spec.ControlPlaneLoadBalancer.Name = nil

		createOpts := createOptsFromSpec(hetznerCluster)

		// should generate correct name
		Expect(createOpts.Name).To(HavePrefix("hetzner-cluster-kube-apiserver-"))

		// should be the same for all other specs
		createOpts.Name = ""
		wantCreateOpts.Name = ""
		Expect(createOpts).To(Equal(wantCreateOpts))
	})

	It("uses a zero listen port until the control plane endpoint is filled in", func() {
		hetznerCluster.Spec.ControlPlaneEndpoint = infrav1.APIEndpoint{}

		createOpts := createOptsFromSpec(hetznerCluster)

		Expect(*createOpts.Services[0].ListenPort).To(Equal(0))
	})

	It("omits the health check when the spec doesn't set one", func() {
		createOpts := createOptsFromSpec(hetznerCluster)

		Expect(createOpts.Services[0].HealthCheck).To(BeNil())
	})

	It("carries an http health check into the kube-API service", func() {
		hetznerCluster.Spec.ControlPlaneLoadBalancer.HealthCheck = &infrav1.LoadBalancerHealthCheckSpec{
			Protocol:        "http",
			IntervalSeconds: 5,
			TimeoutSeconds:  2,
			Retries:         5,
			Domain:          ptr.To("example.com"),
			Path:            ptr.To("/readyz"),
			Response:        ptr.To("ok"),
			StatusCodes:     []string{"200"},
		}

		createOpts := createOptsFromSpec(hetznerCluster)

		port := int(hetznerCluster.Spec.ControlPlaneLoadBalancer.Port)
		interval := 5 * time.Second
		timeout := 2 * time.Second
		retries := 5
		domain := "example.com"
		path := "/readyz"
		response := "ok"
		tls := false
		Expect(createOpts.Services[0].HealthCheck).To(Equal(&hcloud.LoadBalancerCreateOptsServiceHealthCheck{
			Protocol: hcloud.LoadBalancerServiceProtocolHTTP,
			Port:     &port,
			Interval: &interval,
			Timeout:  &timeout,
			Retries:  &retries,
			HTTP: &hcloud.LoadBalancerCreateOptsServiceHealthCheckHTTP{
				Domain:      &domain,
				Path:        &path,
				Response:    &response,
				StatusCodes: []string{"200"},
				TLS:         &tls,
			},
		}))
	})
})

var _ = Describe("health check option builders", func() {
	const servicePort = 6443

	spec := func(protocol string) *infrav1.LoadBalancerHealthCheckSpec {
		return &infrav1.LoadBalancerHealthCheckSpec{
			Protocol:        protocol,
			IntervalSeconds: 5,
			TimeoutSeconds:  2,
			Retries:         5,
			Domain:          ptr.To("example.com"),
			Path:            ptr.To("/readyz"),
		}
	}

	Describe("healthCheckCreateOpts", func() {
		It("returns nil when the spec is nil", func() {
			Expect(healthCheckCreateOpts(nil, servicePort)).To(BeNil())
		})

		It("omits the HTTP sub-options for a tcp health check", func() {
			opts := healthCheckCreateOpts(spec("tcp"), servicePort)
			Expect(opts.Protocol).To(Equal(hcloud.LoadBalancerServiceProtocolTCP))
			Expect(opts.HTTP).To(BeNil())
		})

		It("sends an https health check as http with TLS", func() {
			opts := healthCheckCreateOpts(spec("https"), servicePort)
			Expect(opts.Protocol).To(Equal(hcloud.LoadBalancerServiceProtocolHTTP))
			Expect(opts.HTTP).NotTo(BeNil())
			Expect(*opts.HTTP.TLS).To(BeTrue())
			Expect(*opts.HTTP.Domain).To(Equal("example.com"))
			Expect(*opts.HTTP.Path).To(Equal("/readyz"))
		})

		It("defaults Port to the service port when the spec leaves it unset", func() {
			opts := healthCheckCreateOpts(spec("tcp"), servicePort)
			Expect(*opts.Port).To(Equal(servicePort))
		})

		It("uses the spec's Port when set", func() {
			hc := spec("tcp")
			hc.Port = 8443
			opts := healthCheckCreateOpts(hc, servicePort)
			Expect(*opts.Port).To(Equal(8443))
		})
	})

	Describe("healthCheckAddOpts", func() {
		It("returns nil when the spec is nil", func() {
			Expect(healthCheckAddOpts(nil, servicePort)).To(BeNil())
		})

		It("mirrors the spec for an http health check", func() {
			opts := healthCheckAddOpts(spec("http"), servicePort)
			Expect(opts.Protocol).To(Equal(hcloud.LoadBalancerServiceProtocolHTTP))
			Expect(*opts.Retries).To(Equal(5))
			Expect(*opts.HTTP.TLS).To(BeFalse())
		})

		It("sends an https health check as http with TLS", func() {
			opts := healthCheckAddOpts(spec("https"), servicePort)
			Expect(opts.Protocol).To(Equal(hcloud.LoadBalancerServiceProtocolHTTP))
			Expect(*opts.HTTP.TLS).To(BeTrue())
		})
	})

	Describe("healthCheckUpdateOpts", func() {
		It("returns nil when the spec is nil", func() {
			Expect(healthCheckUpdateOpts(nil, servicePort)).To(BeNil())
		})

		It("mirrors the spec for an http health check", func() {
			opts := healthCheckUpdateOpts(spec("http"), servicePort)
			Expect(opts.Protocol).To(Equal(hcloud.LoadBalancerServiceProtocolHTTP))
			Expect(*opts.Interval).To(Equal(5 * time.Second))
			Expect(*opts.HTTP.Domain).To(Equal("example.com"))
		})

		It("sends an https health check as http with TLS", func() {
			opts := healthCheckUpdateOpts(spec("https"), servicePort)
			Expect(opts.Protocol).To(Equal(hcloud.LoadBalancerServiceProtocolHTTP))
			Expect(*opts.HTTP.TLS).To(BeTrue())
		})
	})

	Describe("healthCheckDiffers", func() {
		// lb.Services[0] (destination port 80, listen port 443) is an http health check on port
		// 4711, with domain "example.com", path "/", response, status codes 2??/3??, interval 15s,
		// timeout 10s, retries 3, TLS false (see loadbalancer_suite_test.go).
		const destinationPort = 80
		var got hcloud.LoadBalancerServiceHealthCheck
		BeforeEach(func() {
			got = lb.Services[0].HealthCheck
		})

		It("reports no update needed when the spec matches the live state", func() {
			want := &infrav1.LoadBalancerHealthCheckSpec{
				Protocol:        "http",
				Port:            4711,
				IntervalSeconds: 15,
				TimeoutSeconds:  10,
				Retries:         3,
				Domain:          ptr.To("example.com"),
				Path:            ptr.To("/"),
				Response:        ptr.To(`{"status": "ok"}`),
				StatusCodes:     []string{"2??", "3??"},
			}
			Expect(healthCheckDiffers(got, want, destinationPort)).To(BeFalse())
		})

		It("ignores fields the spec leaves unset", func() {
			want := &infrav1.LoadBalancerHealthCheckSpec{Protocol: "http", Port: 4711}
			Expect(healthCheckDiffers(got, want, destinationPort)).To(BeFalse())
		})

		It("treats status codes as a set, ignoring order", func() {
			want := &infrav1.LoadBalancerHealthCheckSpec{
				Protocol:    "http",
				Port:        4711,
				StatusCodes: []string{"3??", "2??"},
			}
			Expect(healthCheckDiffers(got, want, destinationPort)).To(BeFalse())
		})

		It("reports an update when the protocol differs", func() {
			want := &infrav1.LoadBalancerHealthCheckSpec{Protocol: "tcp"}
			Expect(healthCheckDiffers(got, want, destinationPort)).To(BeTrue())
		})

		It("reports an update when the port isn't set and falls back to the destination port", func() {
			want := &infrav1.LoadBalancerHealthCheckSpec{Protocol: "http"}
			Expect(healthCheckDiffers(got, want, destinationPort)).To(BeTrue())
		})

		It("reports an update when the interval differs", func() {
			want := &infrav1.LoadBalancerHealthCheckSpec{
				Protocol:        "http",
				Port:            4711,
				IntervalSeconds: 30,
			}
			Expect(healthCheckDiffers(got, want, destinationPort)).To(BeTrue())
		})

		It("reports an update when the path differs", func() {
			want := &infrav1.LoadBalancerHealthCheckSpec{
				Protocol: "http",
				Port:     4711,
				Path:     ptr.To("/readyz"),
			}
			Expect(healthCheckDiffers(got, want, destinationPort)).To(BeTrue())
		})

		It("reports an update when statusCodes differ", func() {
			want := &infrav1.LoadBalancerHealthCheckSpec{
				Protocol:    "http",
				Port:        4711,
				StatusCodes: []string{"200"},
			}
			Expect(healthCheckDiffers(got, want, destinationPort)).To(BeTrue())
		})

		It("reports an update when switching from http to https", func() {
			want := &infrav1.LoadBalancerHealthCheckSpec{Protocol: "https", Port: 4711}
			Expect(healthCheckDiffers(got, want, destinationPort)).To(BeTrue())
		})

		It("reports no update for an https spec when the load balancer reports http with TLS", func() {
			// copy HTTP before changing it, because got shares it with the lb fixture.
			http := *got.HTTP
			http.TLS = true
			got.HTTP = &http
			want := &infrav1.LoadBalancerHealthCheckSpec{Protocol: "https", Port: 4711}
			Expect(healthCheckDiffers(got, want, destinationPort)).To(BeFalse())
		})

		It("treats an empty protocol as tcp and reports the mismatch against the http fixture", func() {
			want := &infrav1.LoadBalancerHealthCheckSpec{}
			Expect(healthCheckDiffers(got, want, destinationPort)).To(BeTrue())
		})
	})

	Describe("healthCheckMigratesToHTTP", func() {
		It("is false when the spec is nil", func() {
			Expect(healthCheckMigratesToHTTP(hcloud.LoadBalancerServiceHealthCheck{Protocol: hcloud.LoadBalancerServiceProtocolTCP}, nil)).To(BeFalse())
		})

		It("is true when switching from tcp to http", func() {
			got := hcloud.LoadBalancerServiceHealthCheck{Protocol: hcloud.LoadBalancerServiceProtocolTCP}
			want := &infrav1.LoadBalancerHealthCheckSpec{Protocol: "http"}
			Expect(healthCheckMigratesToHTTP(got, want)).To(BeTrue())
		})

		It("is true when switching from tcp to https", func() {
			got := hcloud.LoadBalancerServiceHealthCheck{Protocol: hcloud.LoadBalancerServiceProtocolTCP}
			want := &infrav1.LoadBalancerHealthCheckSpec{Protocol: "https"}
			Expect(healthCheckMigratesToHTTP(got, want)).To(BeTrue())
		})

		It("is false when staying on tcp", func() {
			got := hcloud.LoadBalancerServiceHealthCheck{Protocol: hcloud.LoadBalancerServiceProtocolTCP}
			want := &infrav1.LoadBalancerHealthCheckSpec{Protocol: "tcp"}
			Expect(healthCheckMigratesToHTTP(got, want)).To(BeFalse())
		})

		It("is false when moving within http/https (path change or http to https)", func() {
			got := hcloud.LoadBalancerServiceHealthCheck{Protocol: hcloud.LoadBalancerServiceProtocolHTTP}
			want := &infrav1.LoadBalancerHealthCheckSpec{Protocol: "https"}
			Expect(healthCheckMigratesToHTTP(got, want)).To(BeFalse())
		})

		It("is false when switching back to tcp from http", func() {
			got := hcloud.LoadBalancerServiceHealthCheck{Protocol: hcloud.LoadBalancerServiceProtocolHTTP}
			want := &infrav1.LoadBalancerHealthCheckSpec{Protocol: "tcp"}
			Expect(healthCheckMigratesToHTTP(got, want)).To(BeFalse())
		})
	})
})

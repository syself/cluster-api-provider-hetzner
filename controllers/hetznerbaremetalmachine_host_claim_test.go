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

package controllers

import (
	"context"
	"fmt"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta2"
	"github.com/syself/cluster-api-provider-hetzner/test/helpers"
)

// hostListBarrier holds the first two lists of hosts until both were answered. Both
// reconciles then see the host as free, like two workers that run at the same time.
type hostListBarrier struct {
	client.Client
	mu    sync.Mutex
	calls int
	both  chan struct{}
}

func (c *hostListBarrier) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if _, ok := list.(*infrav1.HetznerBareMetalHostList); !ok {
		return nil
	}
	c.mu.Lock()
	c.calls++
	n := c.calls
	if n == 2 {
		close(c.both)
	}
	c.mu.Unlock()
	if n <= 2 {
		select {
		case <-c.both:
		case <-time.After(10 * time.Second):
		}
	}
	return nil
}

var _ = Describe("two HetznerBareMetalMachines and one free host", func() {
	// setup creates a cluster, nHosts hosts and nMachines machines. The controller of the test
	// environment is pointed at another namespace, so that only the test itself reconciles.
	setup := func(nHosts, nMachines int) (string, []reconcile.Request, *HetznerBareMetalMachineReconciler) {
		ns, finish, err := testEnv.ResetAndCreateNamespace(ctx, "double-claim")
		Expect(err).NotTo(HaveOccurred())
		resetter := testEnv.Resetter.(*ControllerResetter)
		resetter.HetznerBareMetalMachineReconciler.Namespace = "not-used"
		resetter.HetznerBareMetalHostReconciler.Namespace = "not-used"
		resetter.HetznerClusterReconciler.Namespace = "not-used"
		finish()

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: ns.Name},
			Spec: clusterv1.ClusterSpec{InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: infrav1.GroupVersion.Group, Kind: "HetznerCluster", Name: "c1",
			}},
		}
		Expect(testEnv.Create(ctx, cluster)).To(Succeed())
		Expect(testEnv.Create(ctx, &infrav1.HetznerCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: ns.Name},
			Spec:       helpers.GetDefaultHetznerClusterSpec(),
		})).To(Succeed())
		Expect(testEnv.Create(ctx, getDefaultHetznerSecret(ns.Name))).To(Succeed())

		for i := range nHosts {
			Expect(testEnv.Create(ctx, helpers.BareMetalHost(fmt.Sprintf("host-%d", i), ns.Name, helpers.WithRootDeviceHintWWN()))).To(Succeed())
		}
		reqs := make([]reconcile.Request, 0, nMachines)
		for i := range nMachines {
			name := fmt.Sprintf("machine-%d", i)
			m := &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name, Labels: map[string]string{clusterv1.ClusterNameLabel: "c1"}},
				Spec: clusterv1.MachineSpec{
					ClusterName:       "c1",
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{APIGroup: infrav1.GroupVersion.Group, Kind: "HetznerBareMetalMachine", Name: name},
					Bootstrap:         clusterv1.Bootstrap{DataSecretName: ptr.To("bootstrap-secret")},
				},
			}
			Expect(testEnv.Create(ctx, m)).To(Succeed())
			Expect(testEnv.Create(ctx, &infrav1.HetznerBareMetalMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name: name, Namespace: ns.Name, Labels: map[string]string{clusterv1.ClusterNameLabel: "c1"},
					OwnerReferences: []metav1.OwnerReference{{APIVersion: clusterv1.GroupVersion.String(), Kind: "Machine", Name: name, UID: m.UID}},
				},
				Spec: getDefaultHetznerBareMetalMachineSpec(),
			})).To(Succeed())
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: ns.Name, Name: name}})
		}
		Eventually(func(g Gomega) {
			hosts := &infrav1.HetznerBareMetalHostList{}
			g.Expect(testEnv.List(ctx, hosts, client.InNamespace(ns.Name))).To(Succeed())
			g.Expect(hosts.Items).To(HaveLen(nHosts))
			hbmms := &infrav1.HetznerBareMetalMachineList{}
			g.Expect(testEnv.List(ctx, hbmms, client.InNamespace(ns.Name))).To(Succeed())
			g.Expect(hbmms.Items).To(HaveLen(nMachines))
			machines := &clusterv1.MachineList{}
			g.Expect(testEnv.List(ctx, machines, client.InNamespace(ns.Name))).To(Succeed())
			g.Expect(machines.Items).To(HaveLen(nMachines))
			g.Expect(testEnv.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "c1"}, &infrav1.HetznerCluster{})).To(Succeed())
		}, 10*time.Second).Should(Succeed())

		return ns.Name, reqs, &HetznerBareMetalMachineReconciler{
			Client:              testEnv.GetClient(),
			APIReader:           testEnv.GetAPIReader(),
			HCloudClientFactory: testEnv.HCloudClientFactory,
			EventRecorder:       record.NewFakeRecorder(10000),
			Namespace:           ns.Name,
		}
	}

	It("moves the machine that lost the host to another host", func() {
		ns, reqs, r := setup(1, 2)
		r.Client = &hostListBarrier{Client: testEnv.GetClient(), both: make(chan struct{})}

		var wg sync.WaitGroup
		for _, req := range reqs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer GinkgoRecover()
				// The machine that lost may get an error here. It has to recover from that below.
				_, _ = r.Reconcile(ctx, req)
			}()
		}
		wg.Wait()

		Expect(testEnv.Create(ctx, helpers.BareMetalHost("host-1", ns, helpers.WithRootDeviceHintWWN()))).To(Succeed())

		Eventually(func(g Gomega) {
			for _, req := range reqs {
				_, err := r.Reconcile(ctx, req)
				g.Expect(err).NotTo(HaveOccurred())
			}

			// Each machine has its own host, and the host references that machine.
			hosts := &infrav1.HetznerBareMetalHostList{}
			g.Expect(testEnv.GetAPIReader().List(ctx, hosts, client.InNamespace(ns))).To(Succeed())
			g.Expect(hosts.Items).To(HaveLen(2))
			for _, host := range hosts.Items {
				g.Expect(host.Spec.ConsumerRef.Name).NotTo(BeEmpty())
				hbmm := &infrav1.HetznerBareMetalMachine{}
				g.Expect(testEnv.GetAPIReader().Get(ctx, client.ObjectKey{Namespace: ns, Name: host.Spec.ConsumerRef.Name}, hbmm)).To(Succeed())
				g.Expect(hbmm.Annotations).To(HaveKeyWithValue(infrav1.HostAnnotation, ns+"/"+host.Name))
				g.Expect(host.OwnerReferences).To(HaveLen(1))
				g.Expect(host.OwnerReferences[0].Name).To(Equal(hbmm.Name))
			}
		}, 20*time.Second, 200*time.Millisecond).Should(Succeed())
	})
})

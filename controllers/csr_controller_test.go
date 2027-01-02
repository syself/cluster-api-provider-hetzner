/*
Copyright 2023 The Kubernetes Authors.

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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta2"
)

func Test_isCSRFromNode(t *testing.T) {
	testIsCSRFromNode := []struct {
		name        string
		csrUserName string
		expectBool  bool
	}{
		{
			name:        "csr from node",
			csrUserName: "system:node:testnode",
			expectBool:  true,
		},
		{
			name:        "csr not from node",
			csrUserName: "system:object:otherobject",
			expectBool:  false,
		},
	}

	for _, tt := range testIsCSRFromNode {
		gotBool := isCSRFromNode(&certificatesv1.CertificateSigningRequest{
			Spec: certificatesv1.CertificateSigningRequestSpec{Username: tt.csrUserName},
		})
		if gotBool != tt.expectBool {
			t.Fatalf("Testcase %q: got %v, want %v", tt.name, gotBool, tt.expectBool)
		}
	}
}

func Test_hcloudMachineNameFromCSR(t *testing.T) {
	testHCloudMachineNameFromCSR := []struct {
		name                    string
		csrUserName             string
		expectHCloudMachineName string
	}{
		{
			name:                    "first hcloud machine name",
			csrUserName:             "system:node:testnode",
			expectHCloudMachineName: "testnode",
		},
		{
			name:                    "second hcloud machine name",
			csrUserName:             "system:node:otherobject",
			expectHCloudMachineName: "otherobject",
		},
	}

	for _, tt := range testHCloudMachineNameFromCSR {
		gotName := hcloudMachineNameFromCSR(&certificatesv1.CertificateSigningRequest{
			Spec: certificatesv1.CertificateSigningRequestSpec{Username: tt.csrUserName},
		})
		if gotName != tt.expectHCloudMachineName {
			t.Fatalf("Testcase %q: got %v, want %v", tt.name, gotName, tt.expectHCloudMachineName)
		}
	}
}

func Test_bmMachineNameFromCSR(t *testing.T) {
	testBMMachineNameFromCSR := []struct {
		name                string
		csrUserName         string
		expectBMMachineName string
	}{
		{
			name:                "first bm machine name",
			csrUserName:         "system:node:bm-testnode",
			expectBMMachineName: "testnode",
		},
		{
			name:                "second bm machine name",
			csrUserName:         "system:node:bm-otherobject",
			expectBMMachineName: "otherobject",
		},
	}

	for _, tt := range testBMMachineNameFromCSR {
		gotName := bmMachineNameFromCSR(&certificatesv1.CertificateSigningRequest{
			Spec: certificatesv1.CertificateSigningRequestSpec{Username: tt.csrUserName},
		})
		if gotName != tt.expectBMMachineName {
			t.Fatalf("Testcase %q: got %v, want %v", tt.name, gotName, tt.expectBMMachineName)
		}
	}
}

func Test_machineNameFromCSR(t *testing.T) {
	testMachineNameFromCSR := []struct {
		name              string
		csrUserName       string
		isHCloudMachine   bool
		expectMachineName string
	}{
		{
			name:              "first hcloud machine name",
			csrUserName:       "system:node:testnode",
			isHCloudMachine:   true,
			expectMachineName: "testnode",
		},
		{
			name:              "first bm machine name",
			csrUserName:       "system:node:bm-testnode",
			isHCloudMachine:   false,
			expectMachineName: "testnode",
		},
		{
			name:              "second hcloud machine name",
			csrUserName:       "system:node:otherobject",
			isHCloudMachine:   true,
			expectMachineName: "otherobject",
		},
		{
			name:              "second bm machine name",
			csrUserName:       "system:node:bm-otherobject",
			isHCloudMachine:   false,
			expectMachineName: "otherobject",
		},
	}

	for _, tt := range testMachineNameFromCSR {
		gotName := machineNameFromCSR(&certificatesv1.CertificateSigningRequest{
			Spec: certificatesv1.CertificateSigningRequestSpec{Username: tt.csrUserName},
		}, tt.isHCloudMachine)
		if gotName != tt.expectMachineName {
			t.Fatalf("Testcase %q: got %v, want %v", tt.name, gotName, tt.expectMachineName)
		}
	}
}

func Test_getx509CSR(t *testing.T) {
	testGetx509CSR := []struct {
		name        string
		csrRequest  []byte
		expectError bool
	}{
		{
			name:        "invalid request",
			csrRequest:  []byte("invalid request"),
			expectError: true,
		},
		{
			name: "correct request",
			csrRequest: []byte(`-----BEGIN CERTIFICATE REQUEST-----
MIIBODCB3gIBADBDMRUwEwYDVQQKEwxzeXN0ZW06bm9kZXMxKjAoBgNVBAMTIXN5
c3RlbTpub2RlOmJtLXRlc3RpbmctbWQtMS1tbGx3aDBZMBMGByqGSM49AgEGCCqG
SM49AwEHA0IABCqjw5YPkFiK2AHSxmdYTXIDAwl6YrOwixAHwl6W3sqcjt+C9xqG
lNcGj4PxuTr+VtSDa15FJyTT4gttEbOYhiigOTA3BgkqhkiG9w0BCQ4xKjAoMCYG
A1UdEQQfMB2CFWJtLXRlc3RpbmctbWQtMS1tbGx3aIcEiPNFpzAKBggqhkjOPQQD
AgNJADBGAiEAjMlzuDr3YddabxkKF5Wm/xZgmAN8IbZMoqP7vvrl0mkCIQDrda1J
+F6glIbLmASRT9ar3jcVLLcHjaqZFy6quhCSsQ==
-----END CERTIFICATE REQUEST-----`),
			expectError: false,
		},
	}

	for _, tt := range testGetx509CSR {
		_, gotError := getx509CSR(&certificatesv1.CertificateSigningRequest{
			Spec: certificatesv1.CertificateSigningRequestSpec{Request: tt.csrRequest},
		})
		if (gotError != nil) != tt.expectError {
			t.Fatalf("Testcase %q: got %v (%v), want %v.", tt.name, gotError != nil, gotError, tt.expectError)
		}
	}
}

type csrTestManagementCluster struct {
	client.Client
	namespace string
}

func (c csrTestManagementCluster) Namespace() string {
	return c.namespace
}

func buildSignedKubeletCSR(t *testing.T, commonName string, dnsNames []string, ips []net.IP) []byte {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}

	tmpl := x509.CertificateRequest{
		Subject: pkix.Name{
			CommonName:   commonName,
			Organization: []string{"system:nodes"},
		},
		DNSNames:    dnsNames,
		IPAddresses: ips,
	}

	der, err := x509.CreateCertificateRequest(rand.Reader, &tmpl, key)
	if err != nil {
		t.Fatalf("failed to create x509 CSR: %v", err)
	}

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

func drainRecordedEvents(rec *record.FakeRecorder) []string {
	close(rec.Events)
	var events []string
	for e := range rec.Events {
		events = append(events, e)
	}
	return events
}

func TestGuestCSRReconcilerEvents(t *testing.T) {
	const testNamespace = "default"
	const hcloudNode = "my-hcloud-node"
	const bmMachine = "my-bm-node"
	const bmNode = infrav1.BareMetalHostNamePrefix + bmMachine
	allowedIP := net.ParseIP("195.201.236.66")
	disallowedIP := net.ParseIP("10.0.0.99")

	validHCloudPEM := buildSignedKubeletCSR(t, nodePrefix+hcloudNode, []string{hcloudNode}, []net.IP{allowedIP})
	invalidHCloudPEM := buildSignedKubeletCSR(t, nodePrefix+hcloudNode, []string{hcloudNode}, []net.IP{disallowedIP})
	invalidBMPEM := buildSignedKubeletCSR(t, nodePrefix+bmNode, []string{bmNode}, []net.IP{disallowedIP})

	newMCluster := func(t *testing.T, objs ...client.Object) ManagementCluster {
		t.Helper()
		s := runtime.NewScheme()
		if err := infrav1.AddToScheme(s); err != nil {
			t.Fatalf("add infrav1 scheme: %v", err)
		}
		return csrTestManagementCluster{
			Client:    fakeclient.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build(),
			namespace: testNamespace,
		}
	}

	hcloudMachineObj := &infrav1.HCloudMachine{
		ObjectMeta: metav1.ObjectMeta{Name: hcloudNode, Namespace: testNamespace},
		Status: infrav1.HCloudMachineStatus{
			Addresses: []clusterv1.MachineAddress{
				{Type: clusterv1.MachineExternalIP, Address: allowedIP.String()},
			},
		},
	}

	bmMachineObj := &infrav1.HetznerBareMetalMachine{
		ObjectMeta: metav1.ObjectMeta{Name: bmMachine, Namespace: testNamespace},
		Status: infrav1.HetznerBareMetalMachineStatus{
			Addresses: []clusterv1.MachineAddress{
				{Type: clusterv1.MachineExternalIP, Address: allowedIP.String()},
			},
		},
	}

	testCases := []struct {
		name               string
		csr                *certificatesv1.CertificateSigningRequest
		mClusterObjs       []client.Object
		approvalStatusCode int
		wantErr            bool
		wantUpdateCalls    int
		wantCondType       certificatesv1.RequestConditionType
		wantCondReason     string
		wantEventPrefixes  []string
	}{
		{
			name: "denied CSRTooOld emits Warning CSRTooOld and not CSRApproved",
			csr: &certificatesv1.CertificateSigningRequest{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "csr-too-old",
					CreationTimestamp: metav1.NewTime(time.Now().Add(-2 * time.Hour)),
				},
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Username: nodePrefix + hcloudNode,
				},
			},
			wantUpdateCalls: 1,
			wantCondType:    certificatesv1.CertificateDenied,
			wantCondReason:  "CSRTooOld",
			wantEventPrefixes: []string{
				`Warning CSRTooOld csr for "system:node:my-hcloud-node" is too old`,
			},
		},
		{
			name: "denied CSRValidationFailed for HCloudMachine emits Warning and not CSRApproved",
			csr: &certificatesv1.CertificateSigningRequest{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "csr-invalid-hcloud",
					CreationTimestamp: metav1.Now(),
				},
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Username: nodePrefix + hcloudNode,
					Request:  invalidHCloudPEM,
				},
			},
			mClusterObjs:    []client.Object{hcloudMachineObj},
			wantUpdateCalls: 1,
			wantCondType:    certificatesv1.CertificateDenied,
			wantCondReason:  "CSRValidationFailed",
			wantEventPrefixes: []string{
				"Warning CSRValidationFailed failed to validate kubelet csr:",
			},
		},
		{
			name: "denied CSRValidationFailed for BareMetalMachine emits Warning and not CSRApproved",
			csr: &certificatesv1.CertificateSigningRequest{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "csr-invalid-bm",
					CreationTimestamp: metav1.Now(),
				},
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Username: nodePrefix + bmNode,
					Request:  invalidBMPEM,
				},
			},
			mClusterObjs:    []client.Object{bmMachineObj},
			wantUpdateCalls: 1,
			wantCondType:    certificatesv1.CertificateDenied,
			wantCondReason:  "CSRValidationFailed",
			wantEventPrefixes: []string{
				"Warning CSRValidationFailed failed to validate kubelet csr:",
			},
		},
		{
			name: "approved CSR emits Normal CSRApproved",
			csr: &certificatesv1.CertificateSigningRequest{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "csr-valid-hcloud",
					CreationTimestamp: metav1.Now(),
				},
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Username: nodePrefix + hcloudNode,
					Request:  validHCloudPEM,
				},
			},
			mClusterObjs:    []client.Object{hcloudMachineObj},
			wantUpdateCalls: 1,
			wantCondType:    certificatesv1.CertificateApproved,
			wantCondReason:  "CSRValidationSucceed",
			wantEventPrefixes: []string{
				`Normal CSRApproved approved csr for "system:node:my-hcloud-node"`,
			},
		},
		{
			name: "already decided CSR emits no events",
			csr: &certificatesv1.CertificateSigningRequest{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "csr-decided",
					CreationTimestamp: metav1.Now(),
				},
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Username: nodePrefix + hcloudNode,
				},
				Status: certificatesv1.CertificateSigningRequestStatus{
					Conditions: []certificatesv1.CertificateSigningRequestCondition{
						{Type: certificatesv1.CertificateApproved, Status: "True"},
					},
				},
			},
			wantUpdateCalls: 0,
		},
		{
			name: "empty username CSR is ignored and emits no events",
			csr: &certificatesv1.CertificateSigningRequest{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "csr-empty-user",
					CreationTimestamp: metav1.Now(),
				},
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Username: "",
				},
			},
			wantUpdateCalls: 0,
		},
		{
			name: "UpdateApproval failure emits ApprovalFailed and not CSRApproved",
			csr: &certificatesv1.CertificateSigningRequest{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "csr-approval-err",
					CreationTimestamp: metav1.Now(),
				},
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Username: nodePrefix + hcloudNode,
					Request:  validHCloudPEM,
				},
			},
			mClusterObjs:       []client.Object{hcloudMachineObj},
			approvalStatusCode: http.StatusInternalServerError,
			wantErr:            true,
			wantUpdateCalls:    1,
			wantEventPrefixes: []string{
				"Warning ApprovalFailed approval of csr failed:",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu          sync.Mutex
				updateCalls int
				sentCSR     certificatesv1.CertificateSigningRequest
			)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}

				mu.Lock()
				updateCalls++
				unmarshalErr := json.Unmarshal(body, &sentCSR)
				mu.Unlock()
				if unmarshalErr != nil {
					http.Error(w, unmarshalErr.Error(), http.StatusBadRequest)
					return
				}

				w.Header().Set("Content-Type", "application/json")
				if tc.approvalStatusCode != 0 {
					w.WriteHeader(tc.approvalStatusCode)
					_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"internal error","code":500}`))
					return
				}
				_, _ = w.Write(body)
			}))
			defer srv.Close()

			cs, err := kubernetes.NewForConfig(&rest.Config{
				Host: srv.URL,
				ContentConfig: rest.ContentConfig{
					ContentType: "application/json",
				},
			})
			if err != nil {
				t.Fatalf("new clientset: %v", err)
			}

			scheme := runtime.NewScheme()
			if err := certificatesv1.AddToScheme(scheme); err != nil {
				t.Fatalf("add certificatesv1 scheme: %v", err)
			}

			rec := record.NewFakeRecorder(10)
			reconciler := &GuestCSRReconciler{
				Client:        fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(tc.csr.DeepCopy()).Build(),
				clientSet:     cs,
				mCluster:      newMCluster(t, tc.mClusterObjs...),
				EventRecorder: rec,
			}

			_, err = reconciler.Reconcile(context.Background(), reconcile.Request{
				NamespacedName: types.NamespacedName{Name: tc.csr.Name},
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("Reconcile() error = %v, wantErr %v", err, tc.wantErr)
			}

			mu.Lock()
			gotCalls := updateCalls
			gotConditions := sentCSR.Status.Conditions
			mu.Unlock()

			if gotCalls != tc.wantUpdateCalls {
				t.Fatalf("UpdateApproval calls = %d, want %d", gotCalls, tc.wantUpdateCalls)
			}

			if tc.wantCondType != "" {
				if len(gotConditions) != 1 {
					t.Fatalf("sent conditions len = %d, want 1", len(gotConditions))
				}
				if gotConditions[0].Type != tc.wantCondType || gotConditions[0].Reason != tc.wantCondReason {
					t.Fatalf("sent condition = (%s, %s), want (%s, %s)",
						gotConditions[0].Type, gotConditions[0].Reason, tc.wantCondType, tc.wantCondReason)
				}
			}

			events := drainRecordedEvents(rec)
			if len(events) != len(tc.wantEventPrefixes) {
				t.Fatalf("got events %q, want prefixes %q", events, tc.wantEventPrefixes)
			}
			for i, wantPrefix := range tc.wantEventPrefixes {
				if !strings.HasPrefix(events[i], wantPrefix) {
					t.Fatalf("event[%d] = %q, want prefix %q", i, events[i], wantPrefix)
				}
			}
		})
	}
}

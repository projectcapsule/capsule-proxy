//go:build e2e

// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	capsulerbac "github.com/projectcapsule/capsule/pkg/api/rbac"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

var _ = Describe("Forwarded client certificate authentication", Serial, Label("xfcc", "authentication"), func() {
	It("requires a matching hash and a trusted client certificate while preserving tenant isolation", func() {
		f := newAccessFixture()
		f.addTenant("a", capsulerbac.OwnerListSpec{f.owner(capsulerbac.UserOwner, "alice", "admin")}, "a")
		f.addTenant("b", capsulerbac.OwnerListSpec{f.owner(capsulerbac.UserOwner, "bob", "admin")}, "b")
		endpoint := globalAccessProxy(f, false, "--auth-preferred-types=AuthType(3)", "--xfcc-header-name=X-Client-Cert")
		// This transport sends neither a bearer token nor a TLS client certificate.
		// All identity claims must pass through the changed XFCC provider.
		httpClient, err := rest.HTTPClientFor(rest.AnonymousClientConfig(endpoint))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(httpClient.CloseIdleConnections)
		request := func(path, header string) (int, []byte) {
			r, err := http.NewRequestWithContext(context.Background(), http.MethodGet, endpoint.Host+path, nil)
			Expect(err).NotTo(HaveOccurred())
			if header != "" {
				r.Header.Set("X-Client-Cert", header)
			}
			response, err := httpClient.Do(r)
			Expect(err).NotTo(HaveOccurred())
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			Expect(err).NotTo(HaveOccurred())
			return response.StatusCode, body
		}
		headerFor := func(certPEM []byte, hash bool) string {
			block, _ := pem.Decode(certPEM)
			Expect(block).NotTo(BeNil())
			header := `Cert="` + url.QueryEscape(string(certPEM)) + `"`
			if hash {
				header += fmt.Sprintf(";Hash=%x", sha256.Sum256(block.Bytes))
			}
			return header
		}
		certificates := map[string][]byte{}
		for _, actor := range []struct{ user, own, other string }{{"alice", "a", "b"}, {"bob", "b", "a"}} {
			credentials, err := clientcmd.BuildConfigFromFlags("", filepath.Join("..", "hack", actor.user+".kubeconfig"))
			Expect(err).NotTo(HaveOccurred())
			Expect(credentials.CertData).NotTo(BeEmpty())
			certificates[actor.user] = credentials.CertData
			Eventually(func(g Gomega) {
				status, body := request("/api/v1/namespaces", headerFor(credentials.CertData, true))
				g.Expect(status).To(Equal(http.StatusOK), "%s", body)
				list := &corev1.NamespaceList{}
				g.Expect(json.Unmarshal(body, list)).To(Succeed())
				names := []string{}
				for _, ns := range list.Items {
					names = append(names, ns.Name)
				}
				g.Expect(names).To(ConsistOf(f.namespaces[actor.own]))
			}, accessTimeout, defaultPollInterval).Should(Succeed())
			status, body := request("/api/v1/namespaces/"+f.namespaces[actor.other], headerFor(credentials.CertData, true))
			Expect(status).To(Equal(http.StatusNotFound), "%s must not see the other tenant: %s", actor.user, body)
			status, body = request("/api/v1/namespaces/"+f.namespaces[actor.other]+"/secrets", headerFor(credentials.CertData, true))
			Expect(status).To(Equal(http.StatusForbidden), "%s must not read another tenant's secrets: %s", actor.user, body)
		}

		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		forged := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "system:admin", Organization: []string{"system:masters"}}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
		der, err := x509.CreateCertificate(rand.Reader, forged, forged, &key.PublicKey, key)
		Expect(err).NotTo(HaveOccurred())
		forgedPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		for _, tc := range []struct{ name, header string }{
			{"missing header", ""},
			{"trusted certificate missing hash", headerFor(certificates["alice"], false)},
			{"empty hash", headerFor(certificates["alice"], false) + `;Hash=""`},
			{"blank hash", headerFor(certificates["alice"], false) + `;Hash="   "`},
			{"wrong hash", headerFor(certificates["alice"], false) + `;Hash=deadbeef`},
			{"self-signed admin without hash", headerFor(forgedPEM, false)},
			{"self-signed admin with matching hash", headerFor(forgedPEM, true)},
		} {
			By(tc.name)
			for _, path := range []string{"/api/v1/namespaces", "/api", "/api/v1/namespaces/" + f.namespaces["b"] + "/secrets"} {
				status, body := request(path, tc.header)
				Expect(status).To(Equal(http.StatusForbidden), "%s at %s: %s", tc.name, path, body)
				failure := &metav1.Status{}
				Expect(json.Unmarshal(body, failure)).To(Succeed())
				Expect(failure.Message).To(ContainSubstring("no authentication provider available"))
			}
		}

		// Compare the same native authorization and selected namespace. The proxy
		// sample additionally includes XFCC verification and Pod port forwarding.
		credentials, err := clientcmd.BuildConfigFromFlags("", filepath.Join("..", "hack", "alice.kubeconfig"))
		Expect(err).NotTo(HaveOccurred())
		directConfig := rest.AnonymousClientConfig(cfg)
		directConfig.CertData, directConfig.KeyData = credentials.CertData, credentials.KeyData
		direct, err := kubernetes.NewForConfig(directConfig)
		Expect(err).NotTo(HaveOccurred())
		for _, mode := range []string{"direct", "proxy"} {
			start := time.Now()
			for range 30 {
				if mode == "direct" {
					ns, err := direct.CoreV1().Namespaces().Get(context.Background(), f.namespaces["a"], metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(ns.Name).To(Equal(f.namespaces["a"]))
				} else {
					status, body := request("/api/v1/namespaces/"+f.namespaces["a"], headerFor(credentials.CertData, true))
					Expect(status).To(Equal(http.StatusOK), "%s", body)
				}
			}
			elapsed := time.Since(start)
			AddReportEntry("xfcc-namespace-get-"+mode, map[string]any{"requests": 30, "mean": (elapsed / 30).String(), "requests_per_second": 30 / elapsed.Seconds()})
		}
	})
})

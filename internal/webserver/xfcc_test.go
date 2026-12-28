// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package webserver

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/gorilla/mux"
	"k8s.io/client-go/rest"

	"github.com/projectcapsule/capsule-proxy/internal/modules/namespace"
	"github.com/projectcapsule/capsule-proxy/internal/options"
	"github.com/projectcapsule/capsule-proxy/internal/request"
)

func TestXFCCForwardingBoundary(t *testing.T) {
	isolateCapsuleIdentities(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "client-ca"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: promotedUsername, Organization: []string{"tenant-users"}}, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	// The forged certificate carries exactly the administrator claims from the report.
	leaf.Subject = pkix.Name{CommonName: "system:admin", Organization: []string{"system:masters"}}
	forgedDER, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	header := func(der []byte, hash bool) string {
		value := `Cert="` + url.QueryEscape(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))) + `"`
		if hash {
			value += fmt.Sprintf(";Hash=%x", sha256.Sum256(der))
		}
		return value
	}
	f := newGlobalAccessFixture(t, true, true, true)
	listener, err := options.NewKube([]request.AuthType{request.XForwardedClientCert}, []string{"system:masters"}, nil, "", &rest.Config{Host: "https://api.example", BearerToken: "proxy-token"}, nil, "", false, []string{"10.0.0.0/8"}, "X-Client-Cert", []string{"/api"}, nil, true, true)
	if err != nil {
		t.Fatal(err)
	}
	server, err := options.NewServer(false, 9001, "", "", &rest.Config{TLSClientConfig: rest.TLSClientConfig{CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})}})
	if err != nil {
		t.Fatal(err)
	}
	filter, err := NewKubeFilter(listener, server, f.filter.gates, nil, f.client, globalAccessManager{cl: f.client}, nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := f.filter.reverseProxy.Transport
	f.filter = filter.(*kubeFilter)
	f.filter.log = logr.Discard()
	f.filter.reverseProxy.Transport = transport
	f.filter.writer, f.filter.managerReader = f.writer, f.reader
	f.nativeStatus = http.StatusAccepted
	router := mux.NewRouter()
	root := router.PathPrefix("").Subrouter()
	f.filter.registerRootMiddlewares(root)
	f.filter.registerModule(root, namespace.List(nil, f.client))
	root.PathPrefix("/").HandlerFunc(f.filter.impersonateHandler)
	for _, tc := range []struct {
		name, path, header, source string
		want                       int
	}{
		{"tenant list", "/api/v1/namespaces", header(leafDER, true), "10.1.2.3:1234", 200},
		{"allowed path", "/api", header(leafDER, true), "10.1.2.3:1234", 202},
		{"native pass-through", "/api/v1/namespaces/tenant-a-ns/pods", header(leafDER, true), "10.1.2.3:1234", 202},
		{"missing hash", "/api/v1/namespaces", header(leafDER, false), "10.1.2.3:1234", 403},
		{"forged admin without hash", "/api/v1/namespaces", header(forgedDER, false), "10.1.2.3:1234", 403},
		{"forged admin matching hash", "/api/v1/namespaces", header(forgedDER, true), "10.1.2.3:1234", 403},
		{"forged admin allowed path", "/api", header(forgedDER, true), "10.1.2.3:1234", 403},
		{"forged admin fallback", "/api/v1/namespaces/tenant-b-ns/pods", header(forgedDER, true), "10.1.2.3:1234", 403},
		{"untrusted source", "/api/v1/namespaces", header(leafDER, true), "192.0.2.1:1234", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := f.forwarded.Load() + f.native.Load()
			lookups := f.reader.otherLists.Load() + f.reader.globalLists.Load()
			r := httptest.NewRequest(http.MethodGet, tc.path, nil)
			r.RemoteAddr = tc.source
			r.Header.Set("X-Client-Cert", tc.header)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, r)
			if response.Code != tc.want {
				t.Fatalf("status=%d: %s", response.Code, response.Body.String())
			}
			if tc.want == 403 {
				if f.forwarded.Load()+f.native.Load() != before || f.reader.otherLists.Load()+f.reader.globalLists.Load() != lookups {
					t.Fatal("rejected XFCC performed lookups or reached upstream")
				}
				return
			}
			if f.forwarded.Load()+f.native.Load() != before+1 || response.Header().Get("X-Upstream") != "preserved" {
				t.Fatal("upstream behavior not preserved")
			}
			if tc.want == 200 {
				if !strings.Contains(response.Body.String(), `"name":"tenant-a-ns"`) || strings.Contains(response.Body.String(), `"name":"tenant-b-ns"`) {
					t.Fatal("tenant isolation lost")
				}
			} else if f.last.Load().Header.Get("Impersonate-User") != promotedUsername {
				t.Fatal("incorrect upstream identity")
			}
		})
	}
	if f.writer.tokens.Load() != 0 || f.writer.reviews.Load() != 0 {
		t.Fatal("XFCC authentication performed unnecessary API reviews")
	}
}

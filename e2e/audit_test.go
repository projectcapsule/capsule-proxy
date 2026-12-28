//go:build e2e

// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	capsulerbac "github.com/projectcapsule/capsule/pkg/api/rbac"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type auditEvent struct {
	Event, RequestID, AuditID, Username, EffectiveUsername, Verb, Mode string
	RequestURI, UpstreamURI, CaptureStatus, Outcome                    string
	UpstreamStatus, ResponseStatus, Parts, Part, ReturnedCount         int
	ReturnedObjects                                                    []struct {
		Name, Namespace, EventType, ResourceVersion string
	} `json:"returned_objects"`
}

func auditLogs(f *accessFixture) func(string) []auditEvent {
	ctx := context.Background()
	pods := &corev1.PodList{}
	Expect(k8sClient.List(ctx, pods, client.MatchingLabels{accessRunLabel: f.id})).To(Succeed())
	Expect(pods.Items).To(HaveLen(1))
	pod := pods.Items[0]
	admin, err := kubernetes.NewForConfig(cfg)
	Expect(err).NotTo(HaveOccurred())
	return func(id string) []auditEvent {
		raw, err := admin.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: "capsule-proxy"}).DoRaw(ctx)
		Expect(err).NotTo(HaveOccurred())
		var events []auditEvent
		for _, line := range bytes.Split(raw, []byte("\n")) {
			if !bytes.Contains(line, []byte(`"logger":"audit"`)) {
				continue
			}
			var event auditEvent
			Expect(json.Unmarshal(line, &event)).To(Succeed())
			if event.AuditID == id || id == "" {
				Expect(string(line)).NotTo(ContainSubstring("audit-secret-content"))
				Expect(string(line)).NotTo(ContainSubstring(base64.StdEncoding.EncodeToString([]byte("audit-secret-content"))))
				events = append(events, event)
			}
		}
		return events
	}
}

var _ = Describe("Request audit", Serial, Label("audit"), func() {
	var f *accessFixture
	var endpoint *rest.Config
	var logs func(string) []auditEvent
	var httpClient *http.Client
	var namespace, other string

	setup := func(args ...string) {
		f = newAccessFixture()
		f.addTenant("a", capsulerbac.OwnerListSpec{
			f.owner(capsulerbac.UserOwner, f.subjects["owner"].username, "admin"),
		}, "a")
		f.addTenant("b", capsulerbac.OwnerListSpec{
			f.owner(capsulerbac.UserOwner, f.subjects["other"].username, "admin"),
		}, "b")
		namespace, other = f.namespaces["a"], f.namespaces["b"]
		f.waitPermission("owner", "a", "", "secrets", true)
		endpoint = globalAccessProxy(f, false, args...)
		logs = auditLogs(f)
		endpoint.Impersonate = rest.ImpersonationConfig{
			UserName: f.subjects["owner"].username,
			Groups:   f.subjects["owner"].groups,
		}
		var err error
		httpClient, err = rest.HTTPClientFor(endpoint)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(httpClient.CloseIdleConnections)
	}

	request := func(ctx context.Context, path, accept string) *http.Response {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.Host+path, nil)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Accept", accept)
		req.Header.Set("Audit-ID", "client-supplied")
		resp, err := httpClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		return resp
	}
	read := func(path, accept string, code int) (string, []byte) {
		ctx, cancel := context.WithTimeout(context.Background(), accessTimeout)
		defer cancel()
		resp := request(ctx, path, accept)
		defer resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(code))
		body, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return resp.Header.Get("Audit-ID"), body
	}
	completed := func(id string) []auditEvent {
		_, err := uuid.Parse(id)
		Expect(err).NotTo(HaveOccurred())
		var events []auditEvent
		Eventually(func(g Gomega) {
			events = logs(id)
			g.Expect(events).NotTo(BeEmpty())
			g.Expect(events[len(events)-1].Event).To(BeElementOf("request_completed", "watch_finished"))
		}, accessTimeout, defaultPollInterval).Should(Succeed())
		for _, event := range events {
			Expect(event.RequestID).To(Equal(id))
			Expect(event.EffectiveUsername).To(Equal(f.subjects["owner"].username))
			Expect(event.Username).NotTo(BeEmpty())
			Expect(event.Username).NotTo(Equal(event.EffectiveUsername))
		}
		return events
	}

	It("keeps the original identity and selectors, captures every returned secret and records a cross-tenant denial", func() {
		setup(
			"--audit-enabled=true",
			"--zap-log-level=error",
			"--audit-verbs=*=*",
			"--audit-verbs=deployments.apps=create,update",
			"--audit-returned-object=secrets",
		)
		path := "/api/v1/namespaces?labelSelector=" + accessRunLabel + "%3D" + f.id
		id, body := read(path, "application/json", http.StatusOK)
		var namespaces corev1.NamespaceList
		Expect(json.Unmarshal(body, &namespaces)).To(Succeed())
		Expect(namespaces.Items).To(HaveLen(1))
		Expect(namespaces.Items[0].Name).To(Equal(namespace))

		events := completed(id)
		Expect(events).To(HaveLen(1))
		Expect(events[0].Mode).To(Equal("selector"))
		Expect(events[0].RequestURI).To(Equal(path))
		Expect(events[0].UpstreamURI).To(ContainSubstring(namespace))
		Expect(events[0].UpstreamURI).NotTo(ContainSubstring(other))
		Expect(events[0].UpstreamStatus).To(Equal(200))
		Expect(events[0].ResponseStatus).To(Equal(200))

		var expected []string
		for i := range 52 {
			name := fmt.Sprintf("audit-%02d", i)
			expected = append(expected, name)
			f.create(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: namespace,
					Labels:    map[string]string{accessRunLabel: f.id},
				},
				Data: map[string][]byte{"value": []byte("audit-secret-content")},
			})
		}
		secrets := "/api/v1/namespaces/" + namespace + "/secrets"
		for _, accept := range []string{"application/json", "application/vnd.kubernetes.protobuf"} {
			id, body = read(secrets+"?labelSelector="+accessRunLabel+"%3D"+f.id, accept, http.StatusOK)
			obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			list, ok := obj.(*corev1.SecretList)
			Expect(ok).To(BeTrue())
			var names []string
			for _, secret := range list.Items {
				Expect(secret.Namespace).To(Equal(namespace))
				Expect(secret.Data["value"]).To(Equal([]byte("audit-secret-content")))
				names = append(names, secret.Name)
			}
			Expect(names).To(ConsistOf(expected))

			events = completed(id)
			last := events[len(events)-1]
			Expect(last.CaptureStatus).To(Equal("complete"), "capture of %s", accept)
			Expect(last.ReturnedCount).To(Equal(52))
			Expect(last.Parts).To(Equal(len(events) - 1))
			var logged []string
			for i, event := range events[:len(events)-1] {
				Expect(event.Part).To(Equal(i + 1))
				for _, obj := range event.ReturnedObjects {
					Expect(obj.Namespace).To(Equal(namespace))
					logged = append(logged, obj.Name)
				}
			}
			Expect(logged).To(Equal(names))
		}
		id, body = read(secrets+"/audit-00", "application/json", http.StatusOK)
		var secret corev1.Secret
		Expect(json.Unmarshal(body, &secret)).To(Succeed())
		Expect(secret.Name).To(Equal("audit-00"))
		Expect(secret.Namespace).To(Equal(namespace))
		events = completed(id)
		Expect(events[0].ReturnedObjects).To(HaveLen(1))
		Expect(events[0].ReturnedObjects[0].Name).To(Equal("audit-00"))
		id, body = read("/api/v1/namespaces/"+other+"/secrets", "application/json", http.StatusForbidden)
		var failure metav1.Status
		Expect(json.Unmarshal(body, &failure)).To(Succeed())
		Expect(failure.Reason).To(Equal(metav1.StatusReasonForbidden))
		events = completed(id)
		Expect(events).To(HaveLen(1))
		Expect(events[0].Outcome).To(Equal("denied"))
		Expect(events[0].ResponseStatus).To(Equal(403))
		deployments := "/apis/apps/v1/namespaces/" + namespace + "/deployments"
		id, _ = read(deployments, "application/json", http.StatusOK)
		Expect(id).To(Equal("client-supplied"))
		Expect(logs("client-supplied")).To(BeEmpty())
		// A forbidden write is still in scope. The identically scoped read is excluded.
		for _, method := range []string{http.MethodPost, http.MethodPut} {
			target := "/apis/apps/v1/namespaces/" + other + "/deployments"
			if method == http.MethodPut {
				target += "/foreign"
			}
			req, err := http.NewRequestWithContext(context.Background(), method, endpoint.Host+target, strings.NewReader("{}"))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Content-Type", "application/json")
			resp, err := httpClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Body.Close()).To(Succeed())
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
			events = completed(resp.Header.Get("Audit-ID"))
			Expect(events).To(HaveLen(1))
			Expect(events[0].Verb).To(Equal(map[string]string{http.MethodPost: "create", http.MethodPut: "update"}[method]))
			Expect(events[0].Outcome).To(Equal("denied"))
		}
	})

	It("records repeated watch events and finishes the stream on cancellation", func() {
		setup("--audit-enabled=true", "--audit-returned-object=secrets", "--audit-watch-returned-objects=true")
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "audit-watch", Namespace: namespace}}
		f.create(secret)
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		path := "/api/v1/namespaces/" + namespace + "/secrets?watch=true&fieldSelector=metadata.name%3Daudit-watch" +
			"&sendInitialEvents=true&allowWatchBookmarks=true&resourceVersionMatch=NotOlderThan"
		resp := request(ctx, path, "application/json")
		defer resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(200))
		id := resp.Header.Get("Audit-ID")
		stream := bufio.NewReader(resp.Body)
		for {
			line, err := stream.ReadString('\n')
			Expect(err).NotTo(HaveOccurred())
			if strings.Contains(line, "k8s.io/initial-events-end") {
				break
			}
		}
		Eventually(func() int { return len(logs(id)) }, accessTimeout, defaultPollInterval).Should(BeNumerically(">=", 3))
		for i := 0; i < 2; i++ {
			secret.Data = map[string][]byte{"value": []byte(fmt.Sprintf("audit-secret-content-%d", i))}
			Expect(k8sClient.Update(context.Background(), secret)).To(Succeed())
			_, err := stream.ReadString('\n')
			Expect(err).NotTo(HaveOccurred())
		}
		cancel()
		events := completed(id)
		Expect(events[0].Event).To(Equal("watch_started"))
		Expect(events[2].Event).To(Equal("watch_initial_complete"))
		last := events[len(events)-1]
		Expect(last.Event).To(Equal("watch_finished"))
		Expect(last.ReturnedCount).To(Equal(3))
		Expect(last.Outcome).To(Equal("aborted"))
		Expect(events[3].ReturnedObjects).To(HaveLen(2))
		Expect(events[3].ReturnedObjects[0].EventType).To(Equal("MODIFIED"))
		Expect(events[3].ReturnedObjects[1].EventType).To(Equal("MODIFIED"))
		Expect(events[3].ReturnedObjects[0].ResourceVersion).NotTo(Equal(events[3].ReturnedObjects[1].ResourceVersion))
	})

	It("leaves requests untouched when auditing is disabled", func() {
		setup("--audit-enabled=false", "--audit-returned-object=secrets", "--zap-log-level=4")
		id, _ := read("/api/v1/namespaces/"+namespace+"/secrets", "application/json", http.StatusOK)
		Expect(id).To(Equal("client-supplied"))
		Expect(logs("")).To(BeEmpty())
	})
})

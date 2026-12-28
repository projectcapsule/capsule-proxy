// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	apirequest "k8s.io/apiserver/pkg/endpoints/request"

	"github.com/projectcapsule/capsule-proxy/internal/request"
	"github.com/projectcapsule/capsule-proxy/internal/webserver/middleware"
)

type stateKey struct{}

type state struct {
	auditor                                  *Auditor
	info                                     *apirequest.RequestInfo
	started                                  time.Time
	id, mode, username, effectiveUsername    string
	peerIP, clientIP, method                 string
	requestURI, upstreamURI, upstreamAuditID string
	redacted, truncated                      bool
	upstreamStatus, responseStatus           int
	upstreamError, writeError                bool
	responseBytes                            int64
	captureObjects                           bool
	capture                                  *capture
	captureStatus                            string
	mu                                       sync.Mutex
}

func (a *Auditor) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_healthz" {
			next.ServeHTTP(w, r)

			return
		}

		info, err := a.resolver.NewRequestInfo(r)

		key := info.Resource
		if info.APIGroup != "" {
			key += "." + info.APIGroup
		}

		if err == nil && info.IsResourceRequest && info.Resource != "" && !a.includes(key, info.Verb) {
			next.ServeHTTP(w, r)

			return
		}

		s := &state{
			auditor:       a,
			info:          info,
			started:       time.Now(),
			id:            uuid.NewString(),
			mode:          localMode,
			method:        r.Method,
			captureStatus: "not_requested",
			captureObjects: err == nil && info.Subresource == "" && a.returnedObjects.Has(key) &&
				(info.Verb == getVerb || info.Verb == listVerb || (info.Verb == watchVerb && a.watchObjects)),
		}

		s.peerIP, s.clientIP = a.addresses(r)
		s.requestURI = s.uri(r.RequestURI)

		ctx := context.WithValue(r.Context(), stateKey{}, s)
		ctx = request.WithIdentityObserver(ctx, func(username, effective string) {
			s.username, s.effectiveUsername = username, effective
		})

		defer func() {
			if recovered := recover(); recovered != nil {
				s.writeError = true
				s.finish(ctx)
				panic(recovered)
			}

			s.finish(ctx)
		}()

		next.ServeHTTP(middleware.ObserveResponse(w, s), r.WithContext(ctx))
	})
}

func SetMode(ctx context.Context, mode string) {
	if s, ok := ctx.Value(stateKey{}).(*state); ok {
		s.mode = mode
	}
}

type transport struct{ http.RoundTripper }

func (a *Auditor) Transport(base http.RoundTripper) http.RoundTripper {
	return transport{base}
}

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) {
	s, ok := req.Context().Value(stateKey{}).(*state)
	if !ok {
		return t.RoundTripper.RoundTrip(req)
	}

	if s.mode == localMode {
		s.mode = "passthrough"
	}

	outgoing := req.Clone(req.Context())
	outgoing.Header.Set("Audit-Id", s.id)
	s.upstreamURI = s.uri(outgoing.URL.RequestURI())

	res, err := t.RoundTripper.RoundTrip(outgoing)
	if err != nil {
		s.upstreamError = true

		return res, err
	}

	s.upstreamStatus = res.StatusCode
	if id := res.Header.Get("Audit-Id"); id != "" && id != s.id {
		s.upstreamAuditID = id
	}
	// ReverseProxy needs the original io.ReadWriteCloser for exec and port-forward.
	if res.StatusCode != http.StatusSwitchingProtocols {
		res.Body = &observedBody{ReadCloser: res.Body, state: s}
	}

	return res, nil
}

type observedBody struct {
	io.ReadCloser

	state *state
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		b.state.upstreamError = true
	}

	return n, err
}

func (s *state) ResponseStarted(header http.Header, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.responseStatus != 0 {
		return
	}

	s.responseStatus = status
	if status < 200 || status >= 300 {
		return
	}

	if s.info.Verb == watchVerb {
		s.emit("watch_started", s.summary())
	}

	if s.captureObjects {
		s.capture, s.captureStatus = startCapture(s, header)
	}
}

func (s *state) ResponseWritten(data []byte, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.responseBytes += int64(len(data))

	s.writeError = s.writeError || err != nil
	if s.capture != nil && len(data) > 0 {
		s.capture.write(data)
	}
}

func (s *state) common() []zap.Field {
	fields := []zap.Field{
		zap.Int("schemaVersion", 1),
		zap.String("requestID", s.id),
		zap.String("verb", s.info.Verb),
		zap.String("apiGroup", s.info.APIGroup),
		zap.String("resource", s.info.Resource),
	}

	if s.upstreamURI != "" {
		fields = append(fields, zap.String("auditID", s.id))
	}

	if s.username != "" {
		fields = append(fields, zap.String("username", s.username))
	}

	if s.effectiveUsername != "" {
		fields = append(fields, zap.String("effectiveUsername", s.effectiveUsername))
	}

	if s.info.Namespace != "" {
		fields = append(fields, zap.String("namespace", s.info.Namespace))
	}

	return fields
}

func (s *state) summary() []zap.Field {
	fields := append(s.common(),
		zap.String("method", s.method),
		zap.String("mode", s.mode),
		zap.String("requestURI", s.requestURI),
		zap.String("peerIP", s.peerIP),
		zap.String("apiVersion", s.info.APIVersion),
	)

	if s.clientIP != "" {
		fields = append(fields, zap.String("clientIP", s.clientIP))
	}

	if s.info.Name != "" {
		fields = append(fields, zap.String("name", s.info.Name))
	}

	if s.info.Subresource != "" {
		fields = append(fields, zap.String("subresource", s.info.Subresource))
	}

	if s.upstreamURI != "" {
		fields = append(fields, zap.String("upstreamURI", s.upstreamURI))
	}

	if s.upstreamAuditID != "" {
		fields = append(fields, zap.String("upstreamAuditID", s.upstreamAuditID))
	}

	if s.upstreamStatus != 0 {
		fields = append(fields, zap.Int("upstreamStatus", s.upstreamStatus))
	}

	if s.responseStatus != 0 {
		fields = append(fields, zap.Int("responseStatus", s.responseStatus))
	}

	if s.redacted {
		fields = append(fields, zap.Bool("uriRedacted", true))
	}

	if s.truncated {
		fields = append(fields, zap.Bool("uriTruncated", true))
	}

	return fields
}

func (s *state) emit(event string, fields []zap.Field) {
	s.auditor.logger.Info("request audit", append(fields, zap.String("event", event))...)
}

func (s *state) finish(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()

	outcome, reason := outcomeCompleted, "upstream_eof"

	switch {
	case ctx.Err() != nil:
		outcome, reason = outcomeAborted, "client_cancelled"
	case s.writeError:
		outcome, reason = outcomeAborted, "write_error"
	case s.upstreamError:
		outcome, reason = failed, "upstream_error"
	case s.responseStatus == http.StatusUnauthorized || s.responseStatus == http.StatusForbidden:
		outcome = "denied"
	case s.responseStatus >= 400 || s.responseStatus == 0:
		outcome = failed
	}

	event := "request_completed"

	fields := s.summary()
	if s.info.Verb == watchVerb && s.responseStatus >= 200 && s.responseStatus < 300 {
		event = "watch_finished"

		fields = append(fields, zap.String("endReason", reason))
	}

	if s.capture != nil {
		result := s.capture.close()

		s.captureStatus = result.status
		if outcome != outcomeCompleted && result.status == captureComplete {
			s.captureStatus = capturePartial
		}

		fields = append(fields, zap.Int("returnedCount", result.count), zap.Int("parts", result.parts))
		if s.info.Verb == listVerb && s.captureStatus == captureComplete {
			fields = append(fields, zap.Bool("hasMore", result.more))
		}

		if result.streamError != 0 {
			fields = append(fields, zap.Int("streamErrorCode", result.streamError))
			outcome = failed
		}
	}

	fields = append(fields,
		zap.String("outcome", outcome),
		zap.Int64("responseBytes", s.responseBytes),
		zap.Int64("durationMs", time.Since(s.started).Milliseconds()),
		zap.String("captureStatus", s.captureStatus),
	)
	s.emit(event, fields)
}

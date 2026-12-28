// Copyright 2020-2025 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"strconv"

	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

//nolint:gochecknoinits
func init() {
	metrics.Registry.MustRegister(totalRequests, httpDuration)
}

type httpResponseWriter struct {
	http.ResponseWriter

	statusCode int
	written    bool
	observer   ResponseObserver
}

// ResponseObserver sees the final headers and only the bytes accepted by the writer.
type ResponseObserver interface {
	ResponseStarted(header http.Header, status int)
	ResponseWritten(data []byte, err error)
}

func ObserveResponse(w http.ResponseWriter, observer ResponseObserver) http.ResponseWriter {
	rw := NewHTTPResponseWriter(w)
	rw.observer = observer

	return rw
}

// NewHTTPResponseWriter tracks responses while preserving HTTP capabilities.
func NewHTTPResponseWriter(w http.ResponseWriter) *httpResponseWriter {
	return &httpResponseWriter{ResponseWriter: w, statusCode: http.StatusOK}
}

func (h *httpResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := h.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("writer is not http.Hijacker")
	}

	conn, buffer, err := hijacker.Hijack()
	if err == nil {
		if h.observer != nil && !h.written {
			h.observer.ResponseStarted(h.Header(), http.StatusSwitchingProtocols)
		}

		h.written = true
	}

	return conn, buffer, err
}

func (h *httpResponseWriter) WriteHeader(statusCode int) {
	first := !h.written
	if statusCode >= http.StatusOK || statusCode == http.StatusSwitchingProtocols {
		h.written = true
	}

	h.statusCode = statusCode
	h.ResponseWriter.WriteHeader(statusCode)

	if h.observer != nil && first && h.written {
		h.observer.ResponseStarted(h.Header(), statusCode)
	}
}

// Write records implicit successful responses as well as explicit errors.
func (h *httpResponseWriter) Write(body []byte) (int, error) {
	if h.observer != nil && !h.written {
		h.observer.ResponseStarted(h.Header(), http.StatusOK)
	}

	h.written = true

	n, err := h.ResponseWriter.Write(body)
	if h.observer != nil {
		h.observer.ResponseWritten(body[:n], err)
	}

	return n, err
}

// Written reports whether a middleware has completed the response.
func (h *httpResponseWriter) Written() bool { return h.written }

// FlushError preserves streaming and records the implicitly written headers.
func (h *httpResponseWriter) FlushError() error {
	err := http.NewResponseController(h.ResponseWriter).Flush()
	if err == nil {
		if h.observer != nil && !h.written {
			h.observer.ResponseStarted(h.Header(), http.StatusOK)
		}

		h.written = true
	} else if h.observer != nil {
		h.observer.ResponseWritten(nil, err)
	}

	return err
}

// Flush preserves the http.Flusher interface for existing handlers.
func (h *httpResponseWriter) Flush() { _ = h.FlushError() }

// Unwrap preserves ResponseController flushing, streaming and protocol upgrades.
func (h *httpResponseWriter) Unwrap() http.ResponseWriter { return h.ResponseWriter }

//nolint:gochecknoglobals
var totalRequests = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "capsule_proxy_requests_total",
		Help: "Number of requests",
	},
	[]string{"path", "status"},
)

//nolint:gochecknoglobals
var httpDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
	Name: "capsule_proxy_response_time_seconds",
	Help: "Duration of capsule proxy requests.",
}, []string{"path"})

func MetricsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := mux.CurrentRoute(r)
		path, _ := route.GetPathTemplate()

		timer := prometheus.NewTimer(httpDuration.WithLabelValues(path))

		rw := NewHTTPResponseWriter(w)
		next.ServeHTTP(rw, r)

		statusCode := rw.statusCode

		totalRequests.WithLabelValues(path, strconv.Itoa(statusCode)).Inc()

		timer.ObserveDuration()
	})
}

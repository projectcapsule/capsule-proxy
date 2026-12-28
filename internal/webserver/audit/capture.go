// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"sync"
	"time"

	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

const (
	partBytes     = 32 * 1024
	watchInterval = 30 * time.Second
	gzipEncoding  = "gzip"
)

var errInvalidResponse = errors.New("invalid Kubernetes response")

type object struct {
	Namespace       string `json:"namespace,omitempty"`
	Name            string `json:"name"`
	UID             string `json:"uid,omitempty"`
	ResourceVersion string `json:"resourceVersion,omitempty"`
	EventType       string `json:"eventType,omitempty"`
}

type result struct {
	status       string
	count, parts int
	more         bool
	streamError  int
}

// A pipe applies backpressure to the parser without retaining the whole response.
// Only the bytes accepted by the downstream writer are passed to it.
type capture struct {
	writer  *io.PipeWriter
	done    chan struct{}
	verb    string
	logger  *zap.Logger
	result  result
	mu      sync.Mutex
	timer   *time.Timer
	objects []object
	bytes   int
}

func startCapture(s *state, header http.Header) (*capture, string) {
	media, params, err := mime.ParseMediaType(header.Get("Content-Type"))

	encoding := header.Get("Content-Encoding")
	if err != nil || (media != runtime.ContentTypeJSON && media != runtime.ContentTypeProtobuf) ||
		(encoding != "" && encoding != "identity" && encoding != gzipEncoding) || params["as"] == tableKind {
		return nil, "unsupported"
	}

	reader, writer := io.Pipe()

	c := &capture{
		writer: writer,
		done:   make(chan struct{}),
		verb:   s.info.Verb,
		logger: s.auditor.logger.With(s.common()...),
	}

	go func() {
		defer close(c.done)
		defer reader.Close()

		err := c.decode(reader, media, encoding)
		c.mu.Lock()
		defer c.mu.Unlock()

		c.flush()

		switch {
		case err == nil:
			c.result.status = captureComplete
		case c.result.count > 0:
			c.result.status = capturePartial
		default:
			c.result.status = failed
		}
	}()

	return c, capturePartial
}

func (c *capture) decode(r io.Reader, media, encoding string) error {
	if encoding == gzipEncoding {
		z, err := gzip.NewReader(r)
		if err != nil {
			return err
		}
		defer z.Close()

		r = z
	}

	if media == runtime.ContentTypeProtobuf {
		return c.protobuf(r)
	}

	return c.json(r)
}

func (c *capture) write(p []byte) {
	// A decode failure closes the reader. Never return its error to the client.
	_, _ = c.writer.Write(p)
}

func (c *capture) close() result {
	_ = c.writer.Close()
	<-c.done

	return c.result
}

func (c *capture) record(obj object, initialEnd bool, code int) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	switch obj.EventType {
	case "BOOKMARK":
		if initialEnd {
			c.flush()
			c.logger.Info("request audit",
				zap.String("event", "watch_initial_complete"),
				zap.Int("returnedCount", c.result.count),
				zap.Int("parts", c.result.parts),
			)
		}

		return nil
	case watchError:
		c.result.streamError = code
		if code == 0 {
			c.result.streamError = http.StatusInternalServerError
		}

		return nil
	case "", "ADDED", "MODIFIED", "DELETED":
	default:
		return errInvalidResponse
	}

	if obj.Name == "" || (c.verb == watchVerb && obj.EventType == "") {
		return errInvalidResponse
	}
	// Reserve space for the envelope and separators. Never split an object.
	encoded, err := json.Marshal(obj)
	if err != nil {
		return err
	}

	if len(encoded) > partBytes-2048 {
		return errInvalidResponse
	}

	if c.bytes+len(encoded)+1 > partBytes-2048 {
		c.flush()
	}

	if c.verb == watchVerb && len(c.objects) == 0 {
		c.timer = time.AfterFunc(watchInterval, func() {
			c.mu.Lock()
			defer c.mu.Unlock()

			c.flush()
		})
	}

	c.objects = append(c.objects, obj)
	c.bytes += len(encoded) + 1
	c.result.count++

	return nil
}

// Called under mu, including by the watch timer. The decoder is the only
// producer and its final flush precedes the terminal request event.
func (c *capture) flush() {
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}

	if len(c.objects) == 0 {
		return
	}

	c.result.parts++
	c.logger.Info("request audit",
		zap.String("event", "returned_objects"),
		zap.Int("part", c.result.parts),
		zap.Any("returned_objects", c.objects),
	)

	c.objects = c.objects[:0]
	c.bytes = 0
}

func (c *capture) metadata(meta metav1.ObjectMeta, event string, code int) error {
	obj := object{
		Name:            meta.Name,
		Namespace:       meta.Namespace,
		UID:             string(meta.UID),
		ResourceVersion: meta.ResourceVersion,
		EventType:       event,
	}

	return c.record(obj, meta.Annotations[metav1.InitialEventsAnnotationKey] == "true", code)
}

// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"encoding/json"
	"errors"
	"io"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type jsonObject struct {
	Metadata metav1.ObjectMeta `json:"metadata"`
	Code     int               `json:"code"`
}

// Reset the read budget per object. The decoder can buffer a single object
// but must never grow with the number of items in a list or events in a watch.
const maxJSONItemBytes = 16 << 20

func (c *capture) json(r io.Reader) error {
	limit := &io.LimitedReader{R: r, N: maxJSONItemBytes}
	decoder := json.NewDecoder(limit)

	switch c.verb {
	case watchVerb:
		for {
			var event struct {
				Type   string     `json:"type"`
				Object jsonObject `json:"object"`
			}

			limit.N = maxJSONItemBytes

			err := decoder.Decode(&event)
			if errors.Is(err, io.EOF) && limit.N > 0 {
				return nil
			}

			if err != nil {
				return err
			}

			if err = c.metadata(event.Object.Metadata, event.Type, event.Object.Code); err != nil {
				return err
			}
		}
	case getVerb:
		var item jsonObject
		if err := decoder.Decode(&item); err != nil {
			return err
		}

		if err := c.metadata(item.Metadata, "", 0); err != nil {
			return err
		}
	case listVerb:
		if err := c.jsonList(decoder, limit); err != nil {
			return err
		}
	}

	if _, err := decoder.Token(); !errors.Is(err, io.EOF) || limit.N == 0 {
		return errInvalidResponse
	}

	return nil
}

func (c *capture) jsonList(decoder *json.Decoder, limit *io.LimitedReader) error {
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return errInvalidResponse
	}

	seen := false

	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return err
		}

		switch key {
		case "metadata":
			var meta metav1.ListMeta
			if err := decoder.Decode(&meta); err != nil {
				return err
			}

			c.result.more = meta.Continue != ""
		case "items":
			if token, err := decoder.Token(); err != nil || token != json.Delim('[') || seen {
				return errInvalidResponse
			}

			seen = true

			for decoder.More() {
				var item jsonObject

				limit.N = maxJSONItemBytes

				if err := decoder.Decode(&item); err != nil {
					return err
				}

				if err := c.metadata(item.Metadata, "", 0); err != nil {
					return err
				}
			}

			if token, err := decoder.Token(); err != nil || token != json.Delim(']') {
				return errInvalidResponse
			}
		default:
			// TypeMeta includes scalar fields such as kind and apiVersion.
			var ignored json.RawMessage
			if err := decoder.Decode(&ignored); err != nil {
				return err
			}
		}
	}

	if token, err := decoder.Token(); err != nil || token != json.Delim('}') || !seen {
		return errInvalidResponse
	}

	return nil
}

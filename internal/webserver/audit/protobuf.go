// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Kubernetes wraps objects in runtime.Unknown. Its Raw field contains either
// an object (metadata field 1) or a list (ListMeta field 1, repeated items 2).
// Read length-delimited fields directly so a list never needs a full buffer.
func (c *capture) protobuf(r io.Reader) error {
	input := bufio.NewReader(r)
	if c.verb == watchVerb {
		return c.protobufWatch(input)
	}

	return readEnvelope(input, func(raw io.Reader) error {
		if c.verb == getVerb {
			return c.protobufObject(raw, "")
		}

		return readFields(raw, func(field uint64, data io.Reader) error {
			switch field {
			case 1:
				var meta metav1.ListMeta
				if err := readMetadata(data, &meta); err != nil {
					return err
				}

				c.result.more = meta.Continue != ""
			case 2:
				return c.protobufObject(data, "")
			}

			return nil
		})
	})
}

func (c *capture) protobufWatch(input io.Reader) error {
	for {
		var length uint32
		if err := binary.Read(input, binary.BigEndian, &length); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}

			return err
		}

		if length > maxJSONItemBytes {
			return errInvalidResponse
		}

		frame := make([]byte, length)
		if _, err := io.ReadFull(input, frame); err != nil {
			return err
		}

		var event metav1.WatchEvent
		if err := event.Unmarshal(frame); err != nil {
			return err
		}

		err := readEnvelope(bytes.NewReader(event.Object.Raw), func(raw io.Reader) error {
			if event.Type == watchError {
				var status metav1.Status
				if err := readMetadata(raw, &status); err != nil {
					return err
				}

				return c.record(object{EventType: event.Type}, false, int(status.Code))
			}

			return c.protobufObject(raw, event.Type)
		})
		if err != nil {
			return err
		}
	}
}

func (c *capture) protobufObject(raw io.Reader, event string) error {
	var meta metav1.ObjectMeta

	err := readFields(raw, func(field uint64, data io.Reader) error {
		if field == 1 {
			return readMetadata(data, &meta)
		}

		return nil
	})
	if err != nil {
		return err
	}

	return c.metadata(meta, event, 0)
}

func readMetadata(r io.Reader, value interface{ Unmarshal([]byte) error }) error {
	data, err := io.ReadAll(io.LimitReader(r, maxJSONItemBytes+1))
	if err != nil {
		return err
	}

	if len(data) > maxJSONItemBytes {
		return errInvalidResponse
	}

	return value.Unmarshal(data)
}

func readEnvelope(r io.Reader, consume func(io.Reader) error) error {
	var prefix [4]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil || string(prefix[:]) != "k8s\x00" {
		return errInvalidResponse
	}

	var kind runtime.TypeMeta

	seen := false

	err := readFields(r, func(field uint64, data io.Reader) error {
		switch field {
		case 1:
			return readMetadata(data, &kind)
		case 2:
			if seen || kind.Kind == tableKind {
				return errInvalidResponse
			}

			seen = true

			return consume(data)
		}

		return nil
	})
	if err != nil {
		return err
	}

	if !seen {
		return errInvalidResponse
	}

	return nil
}

// A nested reader must consume its entire declared field, even when the
// metadata parser skips a large data field. Truncated messages are partial.
func readFields(r io.Reader, visit func(uint64, io.Reader) error) error {
	input := bufio.NewReader(r)
	for {
		tag, err := binary.ReadUvarint(input)
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil || tag>>3 == 0 {
			return errInvalidResponse
		}

		var length uint64

		switch tag & 7 {
		case 0:
			if _, err := binary.ReadUvarint(input); err != nil {
				return err
			}

			continue
		case 1:
			length = 8
		case 2:
			length, err = binary.ReadUvarint(input)
			if err != nil || length > math.MaxInt64 {
				return errInvalidResponse
			}
		case 5:
			length = 4
		default:
			return errInvalidResponse
		}

		field := &io.LimitedReader{R: input, N: int64(length)}
		if tag&7 == 2 {
			if err := visit(tag>>3, field); err != nil {
				return err
			}
		}

		if _, err := io.Copy(io.Discard, field); err != nil {
			return err
		}

		if field.N != 0 {
			return io.ErrUnexpectedEOF
		}
	}
}

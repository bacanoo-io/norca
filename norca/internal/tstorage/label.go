// Modified by Norca contributors: a name is appended to a buffer, and the labels
// of the caller are neither sorted nor cut in place.

package tstorage

import (
	"cmp"
	"slices"

	"github.com/bacanoo-io/norca/norca/internal/tstorage/internal/encoding"
)

const (
	// The maximum length of label name.
	//
	// Longer names are truncated.
	maxLabelNameLen = 256

	// The maximum length of label value.
	//
	// Longer values are truncated.
	maxLabelValueLen = 16 * 1024
)

// Label is a time-series label.
// A label with missing name or value is invalid.
type Label struct {
	Name  string
	Value string
}

// marshalMetricName builds a unique bytes by encoding labels.
func marshalMetricName(metric string, labels []Label) string {
	return string(appendMetricName(nil, metric, labels))
}

// appendMetricName appends what marshalMetricName returns to dst. It leaves
// the labels of the caller as they are.
func appendMetricName(dst []byte, metric string, labels []Label) []byte {
	if len(labels) == 0 {
		return append(dst, metric...)
	}
	var few [8]Label // no allocation for the usual number of labels
	sorted := append(few[:0], labels...)
	slices.SortFunc(sorted, func(a, b Label) int { return cmp.Compare(a.Name, b.Name) })

	dst = encoding.MarshalUint16(dst, uint16(len(metric)))
	dst = append(dst, metric...)
	for _, label := range sorted {
		if label.Name == "" || label.Value == "" {
			continue // invalid
		}
		name := label.Name[:min(len(label.Name), maxLabelNameLen)]
		value := label.Value[:min(len(label.Value), maxLabelValueLen)]
		dst = encoding.MarshalUint16(dst, uint16(len(name)))
		dst = append(dst, name...)
		dst = encoding.MarshalUint16(dst, uint16(len(value)))
		dst = append(dst, value...)
	}
	return dst
}

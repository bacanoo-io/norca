// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backlog

import (
	"errors"
	"fmt"
	"math"
	"strconv"
)

// config is the parsed options of a backlog check.
type config struct {
	target       float64
	threshold    float64
	maxScaleUp   int64 // 0 when not set
	maxScaleDown int64 // 0 when not set
}

// parseConfig parses and validates the options of a backlog check.
func parseConfig(opts map[string]string) (*config, error) {
	c := &config{}

	t := opts[keyTarget]
	if t == "" {
		return nil, errors.New("missing required field `target`")
	}
	target, err := strconv.ParseFloat(t, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid value for `target`: %q is not a number", t)
	}
	if math.IsNaN(target) || math.IsInf(target, 0) || target <= 0 {
		return nil, fmt.Errorf("invalid value for `target`: %q must be a finite number above 0", t)
	}
	c.target = target

	c.threshold = defaultThreshold
	if th := opts[keyThreshold]; th != "" {
		v, err := strconv.ParseFloat(th, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid value for `threshold`: %q is not a number", th)
		}
		if math.IsNaN(v) || v < 0 || v >= 1 {
			return nil, fmt.Errorf("invalid value for `threshold`: %q must be 0 or more and below 1", th)
		}
		c.threshold = v
	}

	for _, k := range []string{keyMaxScaleUp, keyMaxScaleDown} {
		s := opts[k]
		if s == "" {
			continue
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid value for `%s`: %q is not an integer", k, s)
		}
		if n <= 0 {
			return nil, fmt.Errorf("invalid value for `%s`: %q must be above 0", k, s)
		}
		if k == keyMaxScaleUp {
			c.maxScaleUp = n
		} else {
			c.maxScaleDown = n
		}
	}
	return c, nil
}

// ValidateConfig checks the parameters of a backlog check, as they are
// checked when the strategy runs. It is used to validate builtin policies at
// submission.
func ValidateConfig(opts map[string]string) error {
	_, err := parseConfig(opts)
	return err
}

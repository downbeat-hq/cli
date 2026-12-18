package api

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Assertion is a rule on a value a job reports with its success ping, such
// as rows > 0. A success that breaks one counts as a failure. The metric
// "duration" is the run time in seconds, measured by Downbeat.
type Assertion struct {
	Metric string  `json:"metric" jsonschema:"the value's name as the job reports it, or duration (run time in seconds)"`
	Op     string  `json:"op" jsonschema:"one of < <= > >= == !="`
	Value  float64 `json:"value" jsonschema:"the number to compare with; seconds for duration"`
}

var assertOps = []string{"<=", ">=", "==", "!=", "<", ">"} // two-character first

// ParseAssertions reads rules separated by commas or new lines, each
// "metric op number" such as "rows > 0" or "duration < 30m" (a duration
// may end in s, m or h).
func ParseAssertions(text string) ([]Assertion, error) {
	out := []Assertion{}
	for _, rule := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == '\n' }) {
		rule = strings.TrimSpace(rule)
		if rule == "" {
			continue
		}
		a, err := parseAssertion(rule)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func parseAssertion(rule string) (Assertion, error) {
	for _, op := range assertOps {
		name, val, ok := strings.Cut(rule, op)
		if !ok {
			continue
		}
		a := Assertion{Metric: strings.ToLower(strings.TrimSpace(name)), Op: op}
		val = strings.TrimSpace(val)
		mult := 1.0
		if a.Metric == "duration" {
			for suffix, m := range map[string]float64{"h": 3600, "m": 60, "s": 1} {
				if strings.HasSuffix(val, suffix) {
					mult, val = m, strings.TrimSuffix(val, suffix)
					break
				}
			}
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return a, fmt.Errorf("%q: the value must be a number", rule)
		}
		a.Value = f * mult
		if !ValidMetric(a.Metric+":0") && a.Metric != "duration" {
			return a, fmt.Errorf("%q: a metric name is a lower-case letter, then lower-case letters, digits or _ (at most 40)", rule)
		}
		return a, nil
	}
	return Assertion{}, fmt.Errorf("%q: write a rule as metric, comparison, number, such as rows > 0", rule)
}

// String writes the rule the way people type it: rows > 0, duration < 30m.
func (a Assertion) String() string {
	v := strconv.FormatFloat(a.Value, 'f', -1, 64)
	if a.Metric == "duration" {
		switch {
		case a.Value >= 3600 && math.Mod(a.Value, 3600) == 0:
			v = strconv.FormatFloat(a.Value/3600, 'f', -1, 64) + "h"
		case a.Value >= 60 && math.Mod(a.Value, 60) == 0:
			v = strconv.FormatFloat(a.Value/60, 'f', -1, 64) + "m"
		default:
			v += "s"
		}
	}
	return a.Metric + " " + a.Op + " " + v
}

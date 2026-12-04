// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ottlrelabel

import (
	"context"
	"slices"
	"strings"

	"github.com/prometheus/common/model"
	"github.com/prometheus/otlptranslator"
	"go.opentelemetry.io/collector/pdata/pcommon"
)

// Status describes why a datapoint or one of its constituent series was rejected.
type Status uint8

const (
	Accepted Status = iota
	RuleDrop
	InvalidInput
	AmbiguousLabels
	InvalidOutput
)

// Edit describes a write or deletion against the original OTLP attribute key.
type Edit struct {
	Key    string
	Value  string
	Remove bool
}

// Result holds the effective series name, structural label value, and OTLP edits.
type Result struct {
	Name       string
	Structural string
	Edits      []Edit
}

type attribute struct {
	key   string
	value pcommon.Value
}

// Batch owns scratch state for one batch. It reads native pdata values through
// an index of keys and stores only the writes made by the OTTL statements.
type Batch struct {
	program        *Program
	namer          otlptranslator.LabelNamer
	names          map[string]string
	attributes     map[string]attribute
	writes         map[string]string
	reserved       string
	name           string
	structural     string
	rejected       bool
}

// NewBatch makes an evaluator for a single caller. Batches are not concurrent.
func (p *Program) NewBatch() *Batch {
	return &Batch{
		program: p, namer: otlptranslator.LabelNamer{PreserveMultipleUnderscores: true},
		names: make(map[string]string), attributes: make(map[string]attribute), writes: make(map[string]string),
	}
}

// Begin indexes the next datapoint's attribute keys. Reserved is the synthetic
// label used for histograms or summaries ("le" or "quantile"), or empty.
func (b *Batch) Begin(attrs pcommon.Map, reserved string) Status {
	clear(b.attributes)
	b.reserved = reserved
	for key, value := range attrs.All() {
		label, found := b.names[key]
		if !found {
			var err error
			label, err = b.namer.Build(key)
			if err != nil || !model.LegacyValidation.IsValidLabelName(label) {
				return InvalidInput
			}
			b.names[key] = label
		}
		if _, found := b.attributes[label]; found || label == model.MetricNameLabel || label == reserved {
			return AmbiguousLabels
		}
		b.attributes[label] = attribute{key: key, value: value}
	}
	return Accepted
}

// Evaluate runs rules from the original datapoint state, with an optional
// synthetic value for the reserved label. Returned edits are owned by the caller.
func (b *Batch) Evaluate(ctx context.Context, name, structural string) (Result, Status, error) {
	clear(b.writes)
	b.name, b.structural, b.rejected = name, structural, false
	for _, stmt := range b.program.statements {
		if _, _, err := stmt.Execute(ctx, b); err != nil {
			return Result{}, Accepted, err
		}
		if b.rejected {
			return Result{}, RuleDrop, nil
		}
	}
	result := Result{Name: b.get(model.MetricNameLabel), Structural: b.get(b.reserved)}
	if !model.LegacyValidation.IsValidMetricName(result.Name) {
		return Result{}, InvalidOutput, nil
	}
	for label, original := range b.attributes {
		if strings.HasPrefix(label, "__tmp") {
			if original.value.AsString() != "" {
				result.Edits = append(result.Edits, Edit{Key: original.key, Remove: true})
			}
			continue
		}
		// Only string attributes can produce invalid UTF-8 in AsString. Check
		// the untouched strings without formatting numeric or structured values.
		if _, edited := b.writes[label]; !edited && original.value.Type() == pcommon.ValueTypeStr &&
			!model.LabelValue(original.value.Str()).IsValid() {
			return Result{}, InvalidOutput, nil
		}
	}
	for label, value := range b.writes {
		if strings.HasPrefix(label, "__tmp") {
			continue
		}
		if value != "" && (!model.LegacyValidation.IsValidLabelName(label) || !model.LabelValue(value).IsValid()) {
			return Result{}, InvalidOutput, nil
		}
		if label == model.MetricNameLabel || label == b.reserved {
			continue
		}
		original, found := b.attributes[label]
		if found {
			if original.value.AsString() != value {
				result.Edits = append(result.Edits, Edit{Key: original.key, Value: value, Remove: value == ""})
			}
		} else if value != "" {
			projected, err := b.namer.Build(label)
			if err != nil || projected != label {
				return Result{}, InvalidOutput, nil
			}
			result.Edits = append(result.Edits, Edit{Key: label, Value: value})
		}
	}
	slices.SortFunc(result.Edits, func(a, b Edit) int { return strings.Compare(a.Key, b.Key) })
	return result, Accepted, nil
}

func (b *Batch) get(label string) string {
	if value, found := b.writes[label]; found {
		return value
	}
	if label == model.MetricNameLabel {
		return b.name
	}
	if label == b.reserved {
		return b.structural
	}
	if attr, found := b.attributes[label]; found {
		return attr.value.AsString()
	}
	return ""
}

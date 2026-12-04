// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package prometheusrelabelprocessor

import (
	"context"
	"slices"
	"strings"

	"github.com/prometheus/common/model"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"

	"github.com/open-telemetry/opentelemetry-collector-contrib/processor/prometheusrelabelprocessor/ottlrelabel"
)

type attributeEdit = ottlrelabel.Edit

type pointResult struct {
	name  string
	edits []attributeEdit
}

type pointEvaluator func(context.Context, pcommon.Map, point, string) (pointResult, dropReason, error)

var ottlStatus = [...]dropReason{
	ottlrelabel.Accepted: accepted, ottlrelabel.RuleDrop: ruleDrop,
	ottlrelabel.InvalidInput: invalidInput, ottlrelabel.AmbiguousLabels: ambiguousLabels,
	ottlrelabel.InvalidOutput: invalidOutput,
}

func newOTTLEvaluation(program *ottlrelabel.Program) pointEvaluator {
	if program == nil {
		return nil
	}
	batch := program.NewBatch()
	return func(ctx context.Context, attrs pcommon.Map, pt point, family string) (pointResult, dropReason, error) {
		var reserved string
		switch pt.kind {
		case pmetric.MetricTypeHistogram:
			reserved = "le"
		case pmetric.MetricTypeSummary:
			reserved = "quantile"
		}
		if status := batch.Begin(attrs, reserved); status != ottlrelabel.Accepted {
			return pointResult{}, ottlStatus[status], nil
		}
		if reserved == "" || program.FamilyInvariant() {
			if !pt.constituents(nil) {
				return pointResult{}, invalidInput, nil
			}
			result, status, err := batch.Evaluate(ctx, family, "")
			return pointResult{name: result.Name, edits: result.Edits}, ottlStatus[status], err
		}
		return evaluateFamily(ctx, batch, pt, family)
	}
}

func evaluateFamily(ctx context.Context, batch *ottlrelabel.Batch, pt point, family string) (pointResult, dropReason, error) {
	var result pointResult
	var evalErr error
	var reason dropReason
	kept, total := 0, 0
	valid := pt.constituents(func(suffix, _, value string) {
		total++
		if evalErr != nil {
			return
		}
		var evaluated ottlrelabel.Result
		var status ottlrelabel.Status
		evaluated, status, evalErr = batch.Evaluate(ctx, family+suffix, value)
		if evalErr != nil || status == ottlrelabel.RuleDrop {
			return
		}
		if status != ottlrelabel.Accepted {
			reason = ottlStatus[status]
			return
		}
		name, ok := strings.CutSuffix(evaluated.Name, suffix)
		if !ok || !model.LegacyValidation.IsValidMetricName(name) || evaluated.Structural != value {
			reason = incompleteFamily
			return
		}
		if kept == 0 {
			result = pointResult{name: name, edits: evaluated.Edits}
		} else if (result.name != name || !slices.Equal(result.edits, evaluated.Edits)) && reason == accepted {
			reason = incompleteFamily
		}
		kept++
	})
	switch {
	case evalErr != nil:
		return pointResult{}, accepted, evalErr
	case !valid:
		return pointResult{}, invalidInput, nil
	case reason != accepted:
		return pointResult{}, reason, nil
	case kept == 0:
		return pointResult{}, ruleDrop, nil
	case kept != total:
		return pointResult{}, incompleteFamily, nil
	default:
		return result, accepted, nil
	}
}

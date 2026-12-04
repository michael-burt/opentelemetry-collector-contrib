// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package prometheusrelabelprocessor

import (
	"math"
	"strconv"

	"go.opentelemetry.io/collector/pdata/pmetric"
)

func (pt point) constituents(visit func(suffix, structural, value string)) bool {
	switch pt.kind {
	case pmetric.MetricTypeHistogram:
		bounds := pt.histogram.ExplicitBounds()
		counts := pt.histogram.BucketCounts()
		// OTLP permits histograms that report count and sum without buckets.
		// Like the classic Remote Write translator, project their count as the +Inf bucket.
		if (bounds.Len() != 0 || counts.Len() != 0) && counts.Len() != bounds.Len()+1 {
			return false
		}
		prev := math.Inf(-1)
		for i := range bounds.Len() {
			bound := bounds.At(i)
			if math.IsNaN(bound) || math.IsInf(bound, 0) || bound <= prev {
				return false
			}
			prev = bound
			if visit != nil {
				visit("_bucket", "le", strconv.FormatFloat(bound, 'f', -1, 64))
			}
		}
		if visit != nil {
			visit("_bucket", "le", "+Inf")
			visit("_count", "", "")
			if pt.histogram.HasSum() {
				visit("_sum", "", "")
			}
		}
	case pmetric.MetricTypeSummary:
		quantiles := pt.summary.QuantileValues()
		prev := -1.0
		for i := range quantiles.Len() {
			q := quantiles.At(i).Quantile()
			if math.IsNaN(q) || q < 0 || q > 1 || q <= prev {
				return false
			}
			prev = q
			if visit != nil {
				visit("", "quantile", strconv.FormatFloat(q, 'f', -1, 64))
			}
		}
		if visit != nil {
			visit("_count", "", "")
			visit("_sum", "", "")
		}
	default:
		if visit != nil {
			visit("", "", "")
		}
	}
	return true
}

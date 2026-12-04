// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package prometheusremotewrite

import (
	"errors"
	"strings"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/prompb"
	"go.uber.org/multierr"

	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/translator/prometheus/relabelconfig"
)

var errInvalidRelabeledSeries = errors.New("write relabeling produced an invalid metric name or label set")
var errRelabeledSeriesCollision = errors.New("write relabeling mapped distinct series to the same label set")

type relabeledSeries struct {
	source   labels.Labels
	collided bool
}

type seriesRelabeler struct {
	rules        []*relabel.Config
	scheme       model.ValidationScheme
	scratch      labels.ScratchBuilder
	builder      *labels.Builder
	keyBuffer    []byte
	destinations map[string]*relabeledSeries
	errs         error
}

func newSeriesRelabeler(settings Settings) *seriesRelabeler {
	if len(settings.WriteRelabelConfigs) == 0 {
		return nil
	}
	_, utf8Allowed := getTranslationConfiguration(settings)
	scheme := model.LegacyValidation
	if utf8Allowed {
		scheme = model.UTF8Validation
	}
	return &seriesRelabeler{
		rules: settings.WriteRelabelConfigs, scheme: scheme,
		scratch: labels.NewScratchBuilder(0), builder: labels.NewBuilder(labels.EmptyLabels()),
		destinations: make(map[string]*relabeledSeries),
	}
}

func (r *seriesRelabeler) apply(input []prompb.Label) ([]prompb.Label, *relabeledSeries) {
	r.scratch.Reset()
	for _, label := range input {
		r.scratch.Add(label.Name, label.Value)
	}
	r.scratch.Sort()
	initial := r.scratch.Labels()
	r.builder.Reset(initial)
	keep, valid := relabelconfig.Apply(r.builder, r.rules, r.scheme)
	if !valid {
		r.recordError(errInvalidRelabeledSeries)
	}
	if !keep || !valid {
		return nil, nil
	}
	result := r.builder.Labels()

	// Include unchanged destinations. A later rename can collide with one of them.
	r.keyBuffer = result.Bytes(r.keyBuffer)
	series := r.destinations[string(r.keyBuffer)]
	if series == nil {
		series = &relabeledSeries{source: initial}
		r.destinations[string(r.keyBuffer)] = series
	} else if series.collided {
		return nil, nil
	} else if !labels.Equal(series.source, initial) {
		// Invalidate samples already collected for this destination as well.
		series.collided = true
		r.recordError(errRelabeledSeriesCollision)
		return nil, nil
	}

	if labels.Equal(initial, result) {
		return input, series
	}
	out := make([]prompb.Label, 0, result.Len())
	result.Range(func(label labels.Label) {
		out = append(out, prompb.Label{Name: label.Name, Value: label.Value})
	})
	return out, series
}

func (r *seriesRelabeler) recordError(err error) {
	if !errors.Is(r.errs, err) {
		r.errs = multierr.Append(r.errs, err)
	}
}

func (r *seriesRelabeler) err() error {
	if r == nil {
		return nil
	}
	return r.errs
}

func seriesName(ls []prompb.Label) string {
	for _, label := range ls {
		if label.Name == model.MetricNameLabel {
			return label.Value
		}
	}
	return ""
}

// relabeledFamily returns the v1 metadata name for a surviving series. A
// flattened family member without its role suffix cannot carry family metadata.
func relabeledFamily(family, before, after string) string {
	if before == family {
		return after
	}
	suffix, ok := strings.CutPrefix(before, family)
	if !ok {
		return ""
	}
	name, ok := strings.CutSuffix(after, suffix)
	if !ok {
		return ""
	}
	return name
}

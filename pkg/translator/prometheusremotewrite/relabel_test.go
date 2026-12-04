// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package prometheusremotewrite

import (
	"testing"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	writev2 "github.com/prometheus/prometheus/prompb/io/prometheus/write/v2"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"

	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/translator/prometheus/relabelconfig"
)

func TestWriteRelabelSeriesAndMetadata(t *testing.T) {
	md := pmetric.NewMetrics()
	ms := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics()
	m := ms.AppendEmpty()
	m.SetName("latency")
	m.SetDescription("request latency")
	h := m.SetEmptyHistogram()
	h.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
	p := h.DataPoints().AppendEmpty()
	p.ExplicitBounds().FromRaw([]float64{1})
	p.BucketCounts().FromRaw([]uint64{1, 1})
	p.SetCount(2)
	p.SetSum(3)
	p.SetTimestamp(1000000)
	p.Exemplars().AppendEmpty().SetDoubleValue(.5)

	rules, err := (relabelconfig.Rules{
		{"source_labels": []string{"destination", "le"}, "regex": "test;1", "action": "drop"},
		{"source_labels": []string{"__name__"}, "regex": "latency_(.+)", "target_label": "__name__", "replacement": "renamed_$1"},
	}).Compile(model.LegacyValidation)
	require.NoError(t, err)
	settings := Settings{ExternalLabels: map[string]string{"destination": "test"}, WriteRelabelConfigs: rules}
	v1, metadata, err := FromMetricsWithMetadata(md, settings)
	require.NoError(t, err)
	require.Len(t, v1, 3)
	require.Len(t, metadata, 1)
	require.Equal(t, "renamed", metadata[0].MetricFamilyName)
	require.Equal(t, m.Description(), metadata[0].Help)
	names := make(map[string]bool)
	for _, ts := range v1 {
		require.Empty(t, ts.Exemplars, "exemplars from the dropped bucket must not move")
		names[seriesName(ts.Labels)] = true
	}
	require.Equal(t, map[string]bool{"renamed_bucket": true, "renamed_count": true, "renamed_sum": true}, names)

	v2, symbols, err := FromMetricsV2(md, settings)
	require.NoError(t, err)
	require.Len(t, v2, 3)
	builder := labels.NewScratchBuilder(0)
	for _, ts := range v2 {
		ls, decodeErr := ts.ToLabels(&builder, symbols.Symbols())
		require.NoError(t, decodeErr)
		require.True(t, names[ls.Get("__name__")])
		require.NotEqual(t, "1", ls.Get("le"))
		require.Empty(t, ts.Exemplars)
		require.Equal(t, m.Description(), symbols.Symbols()[ts.Metadata.HelpRef])
	}
}

func TestWriteRelabelCollision(t *testing.T) {
	rules, err := (relabelconfig.Rules{
		{"regex": "zone", "action": "labeldrop"},
	}).Compile(model.LegacyValidation)
	require.NoError(t, err)
	settings := Settings{WriteRelabelConfigs: rules}
	for _, tc := range []struct {
		name  string
		zones []string
	}{
		{name: "unchanged first", zones: []string{"", "east"}},
		{name: "relabeled first", zones: []string{"east", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := pmetric.NewMetrics()
			ms := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics()
			for _, name := range []string{"temperature", "pressure"} {
				m := ms.AppendEmpty()
				m.SetName(name)
				points := m.SetEmptyGauge().DataPoints()
				for i, zone := range tc.zones {
					p := points.AppendEmpty()
					p.SetTimestamp(pcommon.Timestamp(i+1) * 1_000_000)
					p.SetIntValue(int64(i + 1))
					if zone != "" {
						p.Attributes().PutStr("zone", zone)
					}
				}
				if name == "temperature" {
					for i := range 2 {
						p := points.AppendEmpty()
						p.SetTimestamp(pcommon.Timestamp(i+1) * 1_000_000)
						p.SetIntValue(int64(i + 1))
						p.Attributes().PutStr("region", "west")
						p.Attributes().PutStr("zone", "coast")
					}
				}
			}

			v1, metadata, err := FromMetricsWithMetadata(md, settings)
			require.ErrorIs(t, err, errRelabeledSeriesCollision)
			require.Len(t, v1, 1)
			require.Len(t, metadata, 1)
			require.Equal(t, "temperature", metadata[0].MetricFamilyName)
			for _, ts := range v1 {
				require.Equal(t, "temperature", seriesName(ts.Labels))
				require.Len(t, ts.Labels, 2)
				require.Len(t, ts.Samples, 2)
			}

			v2, symbols, err := FromMetricsV2(md, settings)
			require.ErrorIs(t, err, errRelabeledSeriesCollision)
			require.Len(t, v2, 1)
			builder := labels.NewScratchBuilder(0)
			for _, ts := range v2 {
				ls, err := ts.ToLabels(&builder, symbols.Symbols())
				require.NoError(t, err)
				require.Equal(t, "temperature", ls.Get("__name__"))
				require.Equal(t, "west", ls.Get("region"))
				require.Empty(t, ls.Get("zone"))
				require.Len(t, ts.Samples, 2)
			}
		})
	}
}

func TestWriteRelabelTargetInfoCollision(t *testing.T) {
	md := pmetric.NewMetrics()
	for _, instance := range []string{"red", "blue"} {
		rm := md.ResourceMetrics().AppendEmpty()
		rm.Resource().Attributes().PutStr("service.name", "api")
		rm.Resource().Attributes().PutStr("service.instance.id", instance)
		rm.Resource().Attributes().PutStr("region", "west")
		m := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		m.SetName("temperature")
		p := m.SetEmptyGauge().DataPoints().AppendEmpty()
		p.SetTimestamp(1_000_000)
		p.SetIntValue(10)
	}
	rules, err := (relabelconfig.Rules{
		{"source_labels": []string{"__name__"}, "regex": "target_info", "target_label": "instance", "replacement": ""},
	}).Compile(model.LegacyValidation)
	require.NoError(t, err)
	settings := Settings{WriteRelabelConfigs: rules}

	v1, err := FromMetrics(md, settings)
	require.ErrorIs(t, err, errRelabeledSeriesCollision)
	require.Len(t, v1, 2)
	for _, ts := range v1 {
		require.Equal(t, "temperature", seriesName(ts.Labels))
	}
	v2, symbols, err := FromMetricsV2(md, settings)
	require.ErrorIs(t, err, errRelabeledSeriesCollision)
	require.Len(t, v2, 2)
	builder := labels.NewScratchBuilder(0)
	for _, ts := range v2 {
		ls, err := ts.ToLabels(&builder, symbols.Symbols())
		require.NoError(t, err)
		require.Equal(t, "temperature", ls.Get("__name__"))
	}
}

func TestWriteRelabelV2SampleKinds(t *testing.T) {
	rules, err := (relabelconfig.Rules{
		{"source_labels": []string{"__name__"}, "regex": "temperature|latency", "target_label": "__name__", "replacement": "renamed"},
	}).Compile(model.LegacyValidation)
	require.NoError(t, err)
	settings := Settings{ConvertExplicitHistogramsToNHCB: true, WriteRelabelConfigs: rules}
	for _, tc := range []struct {
		name          string
		histogramName string
	}{
		{name: "same source label set", histogramName: "temperature"},
		{name: "different source label sets", histogramName: "latency"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := pmetric.NewMetrics()
			ms := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics()
			gauge := ms.AppendEmpty()
			gauge.SetName("temperature")
			gp := gauge.SetEmptyGauge().DataPoints().AppendEmpty()
			gp.SetTimestamp(1_000_000)
			gp.SetIntValue(1)

			histogram := ms.AppendEmpty()
			histogram.SetName(tc.histogramName)
			h := histogram.SetEmptyHistogram()
			h.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
			p := h.DataPoints().AppendEmpty()
			p.SetTimestamp(2_000_000)
			p.ExplicitBounds().FromRaw([]float64{1})
			p.BucketCounts().FromRaw([]uint64{1, 0})
			p.SetCount(1)
			p.SetSum(1)

			v2, symbols, err := FromMetricsV2(md, settings)
			if tc.histogramName != gauge.Name() {
				require.ErrorIs(t, err, errRelabeledSeriesCollision)
				require.Empty(t, v2)
				return
			}
			require.NoError(t, err)
			require.Len(t, v2, 2)
			builder := labels.NewScratchBuilder(0)
			var types []writev2.Metadata_MetricType
			for _, ts := range v2 {
				ls, err := ts.ToLabels(&builder, symbols.Symbols())
				require.NoError(t, err)
				require.Equal(t, "renamed", ls.Get("__name__"))
				require.True(t, (len(ts.Samples) == 0) != (len(ts.Histograms) == 0))
				types = append(types, ts.Metadata.Type)
			}
			require.ElementsMatch(t, []writev2.Metadata_MetricType{writev2.Metadata_METRIC_TYPE_GAUGE, writev2.Metadata_METRIC_TYPE_HISTOGRAM}, types)
		})
	}
}

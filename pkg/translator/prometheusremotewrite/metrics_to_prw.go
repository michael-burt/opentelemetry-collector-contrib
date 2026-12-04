// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package prometheusremotewrite // import "github.com/open-telemetry/opentelemetry-collector-contrib/pkg/translator/prometheusremotewrite"

import (
	"errors"
	"fmt"
	"sort"
	"strconv"

	"github.com/prometheus/otlptranslator"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/prompb"
	prom "github.com/prometheus/prometheus/storage/remote/otlptranslator/prometheusremotewrite"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.uber.org/multierr"
)

type Settings struct {
	WriteRelabelConfigs []*relabel.Config
	Namespace           string
	ExternalLabels      map[string]string
	DisableTargetInfo   bool
	DisableScopeInfo    bool
	AddMetricSuffixes   bool
	TranslationStrategy string
	SendMetadata        bool
	// ConvertExplicitHistogramsToNHCB converts explicit-bucket histograms to NHCB (schema -53) instead of classic series.
	ConvertExplicitHistogramsToNHCB bool
	// KeepClassicHistograms also emits the classic series alongside NHCB; no effect unless ConvertExplicitHistogramsToNHCB is set.
	KeepClassicHistograms bool
}

// FromMetrics converts pmetric.Metrics to Prometheus remote write format.
func FromMetrics(md pmetric.Metrics, settings Settings) (map[string]*prompb.TimeSeries, error) {
	series, _, err := fromMetrics(md, settings, false)
	return series, err
}

// FromMetricsWithMetadata translates v1 series together with metadata for the
// families that survive write relabeling.
func FromMetricsWithMetadata(md pmetric.Metrics, settings Settings) (map[string]*prompb.TimeSeries, []*prompb.MetricMetadata, error) {
	return fromMetrics(md, settings, true)
}

func fromMetrics(md pmetric.Metrics, settings Settings, wantMetadata bool) (map[string]*prompb.TimeSeries, []*prompb.MetricMetadata, error) {
	c := newPrometheusConverter(settings)
	if wantMetadata && c.relabeler != nil {
		c.familySeries = make(map[string]map[*relabeledSeries]struct{})
	}
	err := multierr.Append(c.fromMetrics(md, settings), c.relabeler.err())
	tss := c.timeSeries()
	out := make(map[string]*prompb.TimeSeries, len(tss))
	for i := range tss {
		out[strconv.Itoa(i)] = &tss[i]
	}
	if !wantMetadata {
		return out, nil, err
	}
	if c.relabeler == nil {
		mds, mdErr := OtelMetricsToMetadata(md, settings)
		return out, mds, multierr.Append(err, mdErr)
	}
	metadata := make(map[string]*prompb.MetricMetadata)
	for _, family := range c.outputMetadata {
		for series := range family.series {
			if series.collided {
				continue
			}
			entry := family.entry
			name := entry.MetricFamilyName
			existing, ok := metadata[name]
			if !ok {
				metadata[name] = entry
			} else if existing != nil && (existing.Type != entry.Type || existing.Unit != entry.Unit || existing.Help != entry.Help) {
				metadata[name] = nil
			}
			break
		}
	}
	mds := make([]*prompb.MetricMetadata, 0, len(metadata))
	for _, entry := range metadata {
		if entry != nil {
			mds = append(mds, entry)
		}
	}
	sort.Slice(mds, func(i, j int) bool { return mds[i].MetricFamilyName < mds[j].MetricFamilyName })
	return out, mds, err
}

type relabeledFamilyMetadata struct {
	entry  *prompb.MetricMetadata
	series map[*relabeledSeries]struct{}
}

// prometheusConverter converts from OTel write format to Prometheus write format.
type prometheusConverter struct {
	relabeler      *seriesRelabeler
	relabeled      map[*prompb.TimeSeries]*relabeledSeries
	family         string
	familySeries   map[string]map[*relabeledSeries]struct{}
	outputMetadata []relabeledFamilyMetadata

	unique    map[uint64]*prompb.TimeSeries
	conflicts map[uint64][]*prompb.TimeSeries

	metricNamer otlptranslator.MetricNamer
	labelNamer  otlptranslator.LabelNamer
	unitNamer   otlptranslator.UnitNamer
}

func getTranslationConfiguration(settings Settings) (withSuffixes, utf8Allowed bool) {
	withSuffixes = settings.AddMetricSuffixes
	utf8Allowed = false

	if settings.TranslationStrategy == "" {
		return withSuffixes, utf8Allowed
	}

	switch settings.TranslationStrategy {
	case "UnderscoreEscapingWithSuffixes":
		return true, false
	case "UnderscoreEscapingWithoutSuffixes":
		return false, false
	case "NoUTF8EscapingWithSuffixes":
		return true, true
	case "NoTranslation":
		return false, true
	default:
		return withSuffixes, utf8Allowed
	}
}

func newPrometheusConverter(settings Settings) *prometheusConverter {
	withSuffixes, utf8Allowed := getTranslationConfiguration(settings)

	return &prometheusConverter{
		relabeler:   newSeriesRelabeler(settings),
		unique:      map[uint64]*prompb.TimeSeries{},
		conflicts:   map[uint64][]*prompb.TimeSeries{},
		metricNamer: otlptranslator.MetricNamer{WithMetricSuffixes: withSuffixes, Namespace: settings.Namespace, UTF8Allowed: utf8Allowed},
		labelNamer:  otlptranslator.LabelNamer{PreserveMultipleUnderscores: true, UTF8Allowed: utf8Allowed},
		unitNamer:   otlptranslator.UnitNamer{UTF8Allowed: utf8Allowed},
	}
}

// fromMetrics converts pmetric.Metrics to Prometheus remote write format.
func (c *prometheusConverter) fromMetrics(md pmetric.Metrics, settings Settings) (errs error) {
	resourceMetricsSlice := md.ResourceMetrics()
	var targetInfoCandidates []targetInfoCandidate
	if !settings.DisableTargetInfo && resourceMetricsSlice.Len() > 1 {
		targetInfoCandidates = make([]targetInfoCandidate, 0, resourceMetricsSlice.Len())
	}
	for i := 0; i < resourceMetricsSlice.Len(); i++ {
		resourceMetrics := resourceMetricsSlice.At(i)
		resource := resourceMetrics.Resource()
		scopeMetricsSlice := resourceMetrics.ScopeMetrics()
		// keep track of the most recent timestamp in the ResourceMetrics for
		// use with the "target" info metric
		var mostRecentTimestamp pcommon.Timestamp
		for j := 0; j < scopeMetricsSlice.Len(); j++ {
			scopeMetrics := scopeMetricsSlice.At(j)
			metricSlice := scopeMetrics.Metrics()
			scope := scopeMetrics.Scope()
			schemaURL := scopeMetrics.SchemaUrl()

			// TODO: decide if instrumentation library information should be exported as labels
			for k := 0; k < metricSlice.Len(); k++ {
				metric := metricSlice.At(k)

				if !isValidAggregationTemporality(metric) {
					errs = multierr.Append(errs, fmt.Errorf("invalid temporality and type combination for metric %q", metric.Name()))
					continue
				}

				promName, err := c.metricNamer.Build(prom.TranslatorMetricFromOtelMetric(metric))
				if err != nil {
					errs = multierr.Append(errs, err)
					continue
				}

				mostRecentTimestamp = max(mostRecentTimestamp, mostRecentTimestampInMetric(metric))
				if c.familySeries != nil {
					c.family = promName
					clear(c.familySeries)
				}

				// handle individual metrics based on type
				//exhaustive:enforce
				switch metric.Type() {
				case pmetric.MetricTypeGauge:
					dataPoints := metric.Gauge().DataPoints()
					if dataPoints.Len() == 0 {
						errs = multierr.Append(errs, fmt.Errorf("empty data points. %s is dropped", metric.Name()))
						break
					}
					errs = multierr.Append(errs, c.addGaugeNumberDataPoints(dataPoints, resource, scope, schemaURL, settings, promName))
				case pmetric.MetricTypeSum:
					dataPoints := metric.Sum().DataPoints()
					if dataPoints.Len() == 0 {
						errs = multierr.Append(errs, fmt.Errorf("empty data points. %s is dropped", metric.Name()))
						break
					}
					if metric.Sum().IsMonotonic() {
						errs = multierr.Append(errs, c.addSumNumberDataPoints(dataPoints, resource, scope, schemaURL, metric, settings, promName))
					} else {
						errs = multierr.Append(errs, c.addGaugeNumberDataPoints(dataPoints, resource, scope, schemaURL, settings, promName))
					}
				case pmetric.MetricTypeHistogram:
					dataPoints := metric.Histogram().DataPoints()
					if dataPoints.Len() == 0 {
						errs = multierr.Append(errs, fmt.Errorf("empty data points. %s is dropped", metric.Name()))
						break
					}
					errs = multierr.Append(errs, c.addHistogramDataPoints(dataPoints, resource, scope, schemaURL, settings, promName))
				case pmetric.MetricTypeExponentialHistogram:
					dataPoints := metric.ExponentialHistogram().DataPoints()
					if dataPoints.Len() == 0 {
						errs = multierr.Append(errs, fmt.Errorf("empty data points. %s is dropped", metric.Name()))
						break
					}
					errs = multierr.Append(errs, c.addExponentialHistogramDataPoints(
						dataPoints,
						resource,
						scope,
						schemaURL,
						settings,
						promName,
					))
				case pmetric.MetricTypeSummary:
					dataPoints := metric.Summary().DataPoints()
					if dataPoints.Len() == 0 {
						errs = multierr.Append(errs, fmt.Errorf("empty data points. %s is dropped", metric.Name()))
						break
					}
					errs = multierr.Append(errs, c.addSummaryDataPoints(dataPoints, resource, scope, schemaURL, settings, promName))
				default:
					errs = multierr.Append(errs, errors.New("unsupported metric type"))
				}
				for family, series := range c.familySeries {
					c.outputMetadata = append(c.outputMetadata, relabeledFamilyMetadata{
						entry: &prompb.MetricMetadata{
							MetricFamilyName: family, Type: otelMetricTypeToPromMetricType(metric),
							Help: metric.Description(), Unit: c.unitNamer.Build(metric.Unit()),
						},
						series: series,
					})
				}
			}
		}
		c.family = ""
		if !settings.DisableTargetInfo && mostRecentTimestamp != 0 {
			if resourceMetricsSlice.Len() == 1 {
				errs = multierr.Append(errs, c.addResourceTargetInfo(resource, settings, mostRecentTimestamp))
			} else {
				targetInfoCandidates = append(targetInfoCandidates, targetInfoCandidate{
					resource:  resource,
					timestamp: mostRecentTimestamp,
				})
			}
		}
	}
	for _, cand := range selectTargetInfoResources(targetInfoCandidates, settings) {
		errs = multierr.Append(errs, c.addResourceTargetInfo(cand.resource, settings, cand.timestamp))
	}

	return errs
}

// timeSeries returns a slice of the prompb.TimeSeries that were converted from OTel format.
func (c *prometheusConverter) timeSeries() []prompb.TimeSeries {
	conflicts := 0
	for _, ts := range c.conflicts {
		conflicts += len(ts)
	}
	allTS := make([]prompb.TimeSeries, 0, len(c.unique)+conflicts)
	add := func(ts *prompb.TimeSeries) {
		if series := c.relabeled[ts]; series == nil || !series.collided {
			allTS = append(allTS, *ts)
		}
	}
	for _, ts := range c.unique {
		add(ts)
	}
	for _, cTS := range c.conflicts {
		for _, ts := range cTS {
			add(ts)
		}
	}

	return allTS
}

func isSameMetric(ts *prompb.TimeSeries, lbls []prompb.Label) bool {
	if len(ts.Labels) != len(lbls) {
		return false
	}
	for i, l := range ts.Labels {
		if l.Name != lbls[i].Name || l.Value != lbls[i].Value {
			return false
		}
	}
	return true
}

// addExemplars adds exemplars for the dataPoint. For each exemplar, if it can find a bucket bound corresponding to its value,
// the exemplar is added to the bucket bound's time series, provided that the time series' has samples.
func (*prometheusConverter) addExemplars(dataPoint pmetric.HistogramDataPoint, bucketBounds []bucketBoundsData) {
	if len(bucketBounds) == 0 {
		return
	}

	exemplars := getPromExemplars(dataPoint)
	if len(exemplars) == 0 {
		return
	}

	sort.Sort(byBucketBoundsData(bucketBounds))
	for _, exemplar := range exemplars {
		for _, bound := range bucketBounds {
			if exemplar.Value <= bound.bound {
				if bound.ts != nil && len(bound.ts.Samples) > 0 {
					bound.ts.Exemplars = append(bound.ts.Exemplars, exemplar)
				}
				break
			}
		}
	}
}

// addSample finds a TimeSeries that corresponds to lbls, and adds sample to it.
// If there is no corresponding TimeSeries already, it's created.
// The corresponding TimeSeries is returned.
// If either lbls is nil/empty or sample is nil, nothing is done.
func (c *prometheusConverter) addSample(sample *prompb.Sample, lbls []prompb.Label) *prompb.TimeSeries {
	if sample == nil || len(lbls) == 0 {
		// This shouldn't happen
		return nil
	}

	ts, _ := c.getOrCreateTimeSeries(lbls)
	if ts != nil {
		ts.Samples = append(ts.Samples, *sample)
	}
	return ts
}

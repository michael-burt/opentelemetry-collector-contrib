// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package prometheusrelabelprocessor

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pmetric"
)

func BenchmarkRelabel(b *testing.B) {
	for _, workload := range []struct {
		name  string
		mixed bool
	}{{"scalar", false}, {"mixed", true}} {
		input := benchmarkMetrics(256, workload.mixed)
		for _, policy := range []string{"empty", "no-match", "drop", "rename", "metric-rename"} {
			config := benchmarkRules(policy)
			rules, err := compileRules(config)
			require.NoError(b, err)
			program, err := compileProgram(config)
			require.NoError(b, err)
			assertSameRelabeling(b, input, newLegacyEvaluation(rules), newOTTLEvaluation(program))
			for _, engine := range []struct {
				name         string
			newEvaluator func() pointEvaluator
			}{
				{"prometheus", func() pointEvaluator { return newLegacyEvaluation(rules) }},
				{"ottl", func() pointEvaluator { return newOTTLEvaluation(program) }},
			} {
				b.Run(workload.name+"/"+policy+"/"+engine.name, func(b *testing.B) {
					ctx := b.Context()
					b.ReportAllocs()
					for b.Loop() {
						_, _, err := relabelMetrics(ctx, input, engine.newEvaluator(), false)
						if err != nil {
							b.Fatal(err)
						}
					}
					b.ReportMetric(float64(b.N*input.DataPointCount())/b.Elapsed().Seconds(), "input_pts/s")
				})
			}
		}
	}
}

func assertSameRelabeling(t testing.TB, input pmetric.Metrics, legacy, native pointEvaluator) {
	t.Helper()
	want, wantDrops, err := relabelMetrics(t.Context(), input, legacy, false)
	require.NoError(t, err)
	got, gotDrops, err := relabelMetrics(t.Context(), input, native, false)
	require.NoError(t, err)
	require.Equal(t, wantDrops, gotDrops)
	marshaler := &pmetric.JSONMarshaler{}
	wantJSON, err := marshaler.MarshalMetrics(want)
	require.NoError(t, err)
	gotJSON, err := marshaler.MarshalMetrics(got)
	require.NoError(t, err)
	require.JSONEq(t, string(wantJSON), string(gotJSON))
}

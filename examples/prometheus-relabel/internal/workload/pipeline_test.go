// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package workload

import (
	"runtime"
	"testing"

	"github.com/prometheus/common/model"

	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/translator/prometheusremotewrite"
)

func BenchmarkPipeline(b *testing.B) {
	for _, shape := range []struct {
		name  string
		mixed bool
	}{{"scalar", false}, {"mixed", true}} {
		for _, policy := range []string{"empty", "no-match", "drop", "rename"} {
			for _, mode := range []string{"baseline", "exporter"} {
				b.Run(shape.name+"/"+policy+"/"+mode, func(b *testing.B) {
					md := Metrics(256, shape.mixed)
					settings := prometheusremotewrite.Settings{
						DisableTargetInfo: true, TranslationStrategy: "UnderscoreEscapingWithSuffixes",
					}
					if mode == "exporter" {
						rules, err := Rules(policy).Compile(model.LegacyValidation)
						if err != nil {
							b.Fatal(err)
						}
						settings.WriteRelabelConfigs = rules
					}
					b.ReportAllocs()
					for b.Loop() {
						out, err := prometheusremotewrite.FromMetrics(md, settings)
						if err != nil {
							b.Fatal(err)
						}
						runtime.KeepAlive(out)
					}
				})
			}
		}
	}
}

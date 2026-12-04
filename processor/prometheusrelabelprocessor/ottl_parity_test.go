// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package prometheusrelabelprocessor

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOTTLRelabelParity(t *testing.T) {
	input := benchmarkMetrics(2, true)
	for _, tc := range []struct {
		name string
		rule map[string]any
	}{
		{"anchored", map[string]any{"source_labels": []string{"cluster_name"}, "regex": "es", "action": "drop"}},
		{"keep", map[string]any{"source_labels": []string{"drop_me"}, "regex": "false", "action": "keep"}},
		{"keep_equal", map[string]any{"source_labels": []string{"missing"}, "target_label": "absent", "action": "keepequal"}},
		{"drop_equal", map[string]any{"source_labels": []string{"missing"}, "target_label": "absent", "action": "dropequal"}},
		{"lowercase", map[string]any{"source_labels": []string{"drop_me"}, "target_label": "lower", "action": "lowercase"}},
		{"uppercase", map[string]any{"source_labels": []string{"cluster_name"}, "target_label": "upper", "action": "uppercase"}},
		{"hashmod", map[string]any{"source_labels": []string{"cluster_name", "missing", "shard"}, "separator": "/", "modulus": 13, "target_label": "hash", "action": "hashmod"}},
		{"labelkeep", map[string]any{"regex": "__name__|le|quantile|shard", "action": "labelkeep"}},
		{"dynamic_replace", map[string]any{"source_labels": []string{"instance_id"}, "regex": "(.*)-(.*)", "target_label": "${1}", "replacement": "id-${2}"}},
		{"drop_bucket", map[string]any{"source_labels": []string{"le"}, "regex": "[+]Inf", "action": "drop"}},
		{"drop_quantile", map[string]any{"source_labels": []string{"quantile"}, "regex": "0[.]95", "action": "drop"}},
		{"write_structural_label", map[string]any{"source_labels": []string{"__name__"}, "regex": ".*_count", "target_label": "le", "replacement": "new"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := []map[string]any{tc.rule}
			rules, err := compileRules(config)
			require.NoError(t, err)
			program, err := compileProgram(config)
			require.NoError(t, err)
			assertSameRelabeling(t, input, newLegacyEvaluation(rules), newOTTLEvaluation(program))
		})
	}
}

func TestOTTLRejectsLabelMap(t *testing.T) {
	cfg := Config{MetricRelabelConfigs: []map[string]any{{"action": "labelmap", "regex": "a_(.*)", "replacement": "b_$1"}}}
	require.ErrorContains(t, cfg.Validate(), `rule 1: OTTL does not support the "labelmap" action`)
}

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ottlrelabel

import (
	"testing"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
)

func TestCompileAndEvaluate(t *testing.T) {
	first := relabel.DefaultRelabelConfig
	first.SourceLabels = model.LabelNames{"worker_id"}
	first.TargetLabel = "__tmp_id"
	first.Regex = relabel.MustNewRegexp(`(\d+)`)
	second := relabel.DefaultRelabelConfig
	second.SourceLabels = model.LabelNames{"__tmp_id"}
	second.TargetLabel = "worker"
	second.Replacement = "id_${1}"
	program, err := Compile([]*relabel.Config{&first, &second})
	require.NoError(t, err)
	require.True(t, program.FamilyInvariant())

	batch := program.NewBatch()
	attrs := pcommon.NewMap()
	attrs.PutInt("worker.id", 42)
	require.Equal(t, Accepted, batch.Begin(attrs, ""))
	result, status, err := batch.Evaluate(t.Context(), "queue_depth", "")
	require.NoError(t, err)
	require.Equal(t, Accepted, status)
	require.Equal(t, Result{Name: "queue_depth", Edits: []Edit{{Key: "worker", Value: "id_42"}}}, result)
	require.Equal(t, map[string]any{"worker.id": int64(42)}, attrs.AsRaw())

	other := pcommon.NewMap()
	other.PutInt("worker.id", 7)
	require.Equal(t, Accepted, batch.Begin(other, ""))
	next, status, err := batch.Evaluate(t.Context(), "queue_depth", "")
	require.NoError(t, err)
	require.Equal(t, Accepted, status)
	require.Equal(t, []Edit{{Key: "worker", Value: "id_7"}}, next.Edits)
	require.Equal(t, "id_42", result.Edits[0].Value)
}

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package ottlrelabel compiles Prometheus metric relabel rules into OTTL statements.
package ottlrelabel

import (
	"context"
	"crypto/md5"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/relabel"
	"go.opentelemetry.io/collector/component"
	"go.uber.org/zap"

	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/ottl"
)

// Program is an immutable list of compiled rules. Use a separate Batch per caller.
type Program struct {
	statements []*ottl.Statement[*Batch]
	familyInvariant bool
}

// Compile lowers ordered relabel rules to OTTL. An empty list returns a nil program.
// Labelmap is unsupported. Rule configs must carry the Prometheus decoder's defaults.
func Compile(rules []*relabel.Config) (*Program, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	program := &Program{familyInvariant: true}
	statements := make([]string, 0, len(rules))
	compiled := make([]relabel.Config, len(rules))
	for i, rule := range rules {
		if rule == nil || rule.Regex.Regexp == nil {
			return nil, fmt.Errorf("rule %d: expected a decoded Prometheus relabel rule", i+1)
		}
		compiled[i] = *rule
		cfg := &compiled[i]
		cfg.SourceLabels = append(model.LabelNames(nil), cfg.SourceLabels...)
		if err := cfg.Validate(model.LegacyValidation); err != nil {
			return nil, fmt.Errorf("rule %d: %w", i+1, err)
		}
		switch cfg.Action {
		case relabel.Drop, relabel.Keep:
			statements = append(statements, fmt.Sprintf("reject() where RelabelMatch(%d) == %t", i, cfg.Action == relabel.Drop))
		case relabel.DropEqual, relabel.KeepEqual:
			statements = append(statements, fmt.Sprintf("reject() where RelabelEqual(%d) == %t", i, cfg.Action == relabel.DropEqual))
		case relabel.Replace, relabel.HashMod, relabel.Lowercase, relabel.Uppercase, relabel.LabelDrop, relabel.LabelKeep:
			statements = append(statements, fmt.Sprintf("edit_relabel(%d)", i))
		default:
			return nil, fmt.Errorf("rule %d: OTTL does not support the %q action", i+1, cfg.Action)
		}
		program.familyInvariant = program.familyInvariant && familyInvariant(cfg)
	}
	parser, err := ottl.NewParser(ottl.CreateFactoryMap(
		indexedFactory("RelabelMatch", compiled, func(b *Batch, cfg relabel.Config) any {
			return cfg.Regex.MatchString(b.source(cfg))
		}),
		indexedFactory("RelabelEqual", compiled, func(b *Batch, cfg relabel.Config) any {
			return b.get(cfg.TargetLabel) == b.source(cfg)
		}),
		indexedFactory("edit_relabel", compiled, func(b *Batch, cfg relabel.Config) any {
			b.edit(cfg)
			return nil
		}),
		ottl.NewFactory("reject", nil, func(ottl.FunctionContext, ottl.Arguments) (ottl.ExprFunc[*Batch], error) {
			return func(_ context.Context, b *Batch) (any, error) {
				b.rejected = true
				return nil, nil
			}, nil
		}),
	), nil, component.TelemetrySettings{Logger: zap.NewNop()})
	if err != nil {
		return nil, err
	}
	program.statements, err = parser.ParseStatements(statements)
	if err != nil {
		return nil, err
	}
	return program, nil
}

// FamilyInvariant reports whether the result is independent of the synthetic
// Prometheus name suffix and the bucket or quantile label.
func (p *Program) FamilyInvariant() bool { return p.familyInvariant }

func familyInvariant(cfg *relabel.Config) bool {
	if cfg.Action == relabel.Replace && strings.Contains(cfg.TargetLabel, "$") {
		return false
	}
	for _, label := range [...]string{model.MetricNameLabel, "le", "quantile"} {
		if cfg.TargetLabel == label ||
			(cfg.Action == relabel.LabelDrop && cfg.Regex.MatchString(label)) ||
			(cfg.Action == relabel.LabelKeep && !cfg.Regex.MatchString(label)) {
			return false
		}
		for _, source := range cfg.SourceLabels {
			if string(source) == label {
				return false
			}
		}
	}
	return true
}

type ruleArgument struct{ Index int64 }

func indexedFactory(name string, rules []relabel.Config, evaluate func(*Batch, relabel.Config) any) ottl.Factory[*Batch] {
	return ottl.NewFactory(name, &ruleArgument{}, func(_ ottl.FunctionContext, args ottl.Arguments) (ottl.ExprFunc[*Batch], error) {
		index := args.(*ruleArgument).Index
		if index < 0 || index >= int64(len(rules)) {
			return nil, fmt.Errorf("invalid relabel rule index %d", index)
		}
		cfg := rules[index]
		return func(_ context.Context, b *Batch) (any, error) { return evaluate(b, cfg), nil }, nil
	})
}

func (b *Batch) source(cfg relabel.Config) string {
	switch len(cfg.SourceLabels) {
	case 0:
		return ""
	case 1:
		return b.get(string(cfg.SourceLabels[0]))
	default:
		var scratch [16]string
		values := scratch[:0]
		for _, label := range cfg.SourceLabels {
			values = append(values, b.get(string(label)))
		}
		return strings.Join(values, cfg.Separator)
	}
}

func (b *Batch) edit(cfg relabel.Config) {
	value := b.source(cfg)
	switch cfg.Action {
	case relabel.Replace:
		if value == "" && cfg.Regex == relabel.DefaultRelabelConfig.Regex &&
			!strings.Contains(cfg.TargetLabel, "$") && !strings.Contains(cfg.Replacement, "$") {
			b.writes[cfg.TargetLabel] = cfg.Replacement
			return
		}
		indexes := cfg.Regex.FindStringSubmatchIndex(value)
		if indexes == nil {
			return
		}
		target := string(cfg.Regex.ExpandString(nil, cfg.TargetLabel, value, indexes))
		if cfg.NameValidationScheme.IsValidLabelName(target) {
			b.writes[target] = string(cfg.Regex.ExpandString(nil, cfg.Replacement, value, indexes))
		}
	case relabel.Lowercase:
		b.writes[cfg.TargetLabel] = strings.ToLower(value)
	case relabel.Uppercase:
		b.writes[cfg.TargetLabel] = strings.ToUpper(value)
	case relabel.HashMod:
		hash := md5.Sum([]byte(value)) // Prometheus uses the last eight bytes.
		b.writes[cfg.TargetLabel] = strconv.FormatUint(binary.BigEndian.Uint64(hash[8:])%cfg.Modulus, 10)
	case relabel.LabelDrop, relabel.LabelKeep:
		dropMatch := cfg.Action == relabel.LabelDrop
		for label := range b.writes {
			if cfg.Regex.MatchString(label) == dropMatch {
				b.writes[label] = ""
			}
		}
		for label := range b.attributes {
			if cfg.Regex.MatchString(label) == dropMatch {
				b.writes[label] = ""
			}
		}
		if cfg.Regex.MatchString(model.MetricNameLabel) == dropMatch {
			b.writes[model.MetricNameLabel] = ""
		}
		if b.reserved != "" && cfg.Regex.MatchString(b.reserved) == dropMatch {
			b.writes[b.reserved] = ""
		}
	}
}

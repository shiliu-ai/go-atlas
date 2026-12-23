package database

import (
	"context"
	"errors"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"gorm.io/gorm"
)

const (
	otelPluginName  = "atlas:otel"
	otelSpanKey     = "atlas:otel:span"
	otelOpKey       = "atlas:otel:op"
	otelPrevCtxKey  = "atlas:otel:prev_ctx"
	maxTracedSQLLen = 4096
)

// otelPlugin is a lightweight GORM plugin that emits OpenTelemetry client spans
// for database operations without requiring extra external instrumentation
// dependencies. It records parameterized SQL (tx.Statement.SQL.String()) rather
// than bound values so credentials and PII are never leaked into traces.
type otelPlugin struct {
	dbSystem             string
	poolName             string
	ignoreRecordNotFound bool
}

func newOtelPlugin(driver, poolName string, ignoreRecordNotFound bool) *otelPlugin {
	dbSystem := driver
	if dbSystem == "postgres" {
		dbSystem = "postgresql"
	}
	return &otelPlugin{
		dbSystem:             dbSystem,
		poolName:             poolName,
		ignoreRecordNotFound: ignoreRecordNotFound,
	}
}

func (p *otelPlugin) Name() string { return otelPluginName }

func (p *otelPlugin) Initialize(db *gorm.DB) error {
	cb := db.Callback()
	registrations := []struct {
		op     string
		before func(string, func(*gorm.DB)) error
		after  func(string, func(*gorm.DB)) error
	}{
		{"create", cb.Create().Before("gorm:create").Register, cb.Create().After("gorm:create").Register},
		{"query", cb.Query().Before("gorm:query").Register, cb.Query().After("gorm:query").Register},
		{"update", cb.Update().Before("gorm:update").Register, cb.Update().After("gorm:update").Register},
		{"delete", cb.Delete().Before("gorm:delete").Register, cb.Delete().After("gorm:delete").Register},
		{"row", cb.Row().Before("gorm:row").Register, cb.Row().After("gorm:row").Register},
		{"raw", cb.Raw().Before("gorm:raw").Register, cb.Raw().After("gorm:raw").Register},
	}
	for _, r := range registrations {
		if err := r.before(otelPluginName+":before_"+r.op, p.before(r.op)); err != nil {
			return err
		}
		if err := r.after(otelPluginName+":after_"+r.op, p.after); err != nil {
			return err
		}
	}
	return nil
}

func (p *otelPlugin) before(op string) func(*gorm.DB) {
	return func(tx *gorm.DB) {
		if tx == nil || tx.Statement == nil {
			return
		}
		origCtx := tx.Statement.Context
		parentCtx := origCtx
		if parentCtx == nil {
			parentCtx = context.Background()
		}

		tracer := otel.Tracer("github.com/shiliu-ai/go-atlas/pillar/database")
		spanCtx, span := tracer.Start(parentCtx, "gorm."+op,
			trace.WithSpanKind(trace.SpanKindClient),
		)

		attrs := []attribute.KeyValue{
			attribute.String("db.operation", op),
		}
		if p.dbSystem != "" {
			attrs = append(attrs, attribute.String("db.system", p.dbSystem))
		}
		if p.poolName != "" {
			attrs = append(attrs, attribute.String("db.pool.name", p.poolName))
		}
		span.SetAttributes(attrs...)

		tx.InstanceSet(otelSpanKey, span)
		tx.InstanceSet(otelOpKey, op)
		tx.InstanceSet(otelPrevCtxKey, origCtx)
		tx.Statement.Context = spanCtx
	}
}

func (p *otelPlugin) after(tx *gorm.DB) {
	if tx == nil || tx.Statement == nil {
		return
	}
	rawSpan, ok := tx.InstanceGet(otelSpanKey)
	if !ok || rawSpan == nil {
		return
	}
	op, _ := tx.InstanceGet(otelOpKey)
	prev, hasPrev := tx.InstanceGet(otelPrevCtxKey)

	// Clear per-operation state via GORM's public InstanceSet API so a reused
	// statement or duplicate after call cannot touch an already-ended span or
	// overwrite a newer context.
	tx.InstanceSet(otelSpanKey, nil)
	tx.InstanceSet(otelOpKey, nil)
	tx.InstanceSet(otelPrevCtxKey, nil)

	span, ok := rawSpan.(trace.Span)
	if !ok || span == nil {
		return
	}

	// Restore the caller's original context so reused sessions/transactions do
	// not leave a reference to an ended span on tx.Statement.Context.
	if hasPrev {
		if prevCtx, ok := prev.(context.Context); ok {
			tx.Statement.Context = prevCtx
		} else {
			tx.Statement.Context = nil
		}
	}

	opStr, _ := op.(string)

	var attrs []attribute.KeyValue
	if table := tx.Statement.Table; table != "" {
		attrs = append(attrs, attribute.String("db.sql.table", table))
		if opStr != "" {
			span.SetName("gorm." + opStr + " " + table)
		}
	}
	if sqlStr := tx.Statement.SQL.String(); sqlStr != "" {
		attrs = append(attrs, attribute.String("db.statement", truncateSQL(sqlStr, maxTracedSQLLen)))
	}
	attrs = append(attrs, attribute.Int64("db.rows_affected", tx.RowsAffected))
	span.SetAttributes(attrs...)

	if tx.Error != nil && (!p.ignoreRecordNotFound || !errors.Is(tx.Error, gorm.ErrRecordNotFound)) {
		span.RecordError(tx.Error)
		span.SetStatus(codes.Error, tx.Error.Error())
	}

	span.End()
}

// truncateSQL caps SQL recorded in span attributes to maxBytes while preserving
// valid UTF-8 boundaries, preventing huge bulk INSERT statements from bloating
// OTLP payloads.
func truncateSQL(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

var _ gorm.Plugin = (*otelPlugin)(nil)

package database

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type traceTestUser struct {
	ID    uint   `gorm:"primaryKey"`
	Email string `gorm:"column:email"`
}

func (traceTestUser) TableName() string { return "users" }

type noopConnPool struct{}

func (noopConnPool) PrepareContext(context.Context, string) (*sql.Stmt, error) { return nil, nil }
func (noopConnPool) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, nil
}
func (noopConnPool) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, nil
}
func (noopConnPool) QueryRowContext(context.Context, string, ...any) *sql.Row { return nil }

func openDryRunDB(t *testing.T, plugin *otelPlugin) *gorm.DB {
	t.Helper()
	// DryRun with a noop ConnPool avoids opening any network socket while still
	// executing the full GORM callback pipeline (SQL building + our OTel plugin).
	db, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 noopConnPool{},
		PreferSimpleProtocol: true,
	}), &gorm.Config{DryRun: true, DisableAutomaticPing: true})
	if err != nil {
		t.Fatalf("gorm.Open DryRun: %v", err)
	}
	if err := db.Use(plugin); err != nil {
		t.Fatalf("db.Use(otelPlugin): %v", err)
	}
	return db
}

func TestOtelPlugin_EmitsParameterizedClientSpans(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	}()

	db := openDryRunDB(t, newOtelPlugin("postgres", "primary", true))

	// Create a parent span to verify proper parent-child propagation and context restoration.
	parentCtx, parentSpan := otel.Tracer("test").Start(context.Background(), "http.request")
	defer parentSpan.End()

	secretEmail := "alice-secret@example.com"
	var u traceTestUser
	tx := db.WithContext(parentCtx).Where("email = ?", secretEmail).First(&u)
	if tx.Error != nil {
		t.Fatalf("DryRun First error: %v", tx.Error)
	}
	// Context must be restored back to parentCtx (not left pointing at the ended DB span).
	if gotSpan := trace.SpanFromContext(tx.Statement.Context); gotSpan.SpanContext().SpanID() != parentSpan.SpanContext().SpanID() {
		t.Errorf("tx.Statement.Context was not restored to parent span")
	}

	spans := exporter.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("spans count = %d, want 1", len(spans))
	}
	sp := spans[0]
	if sp.SpanKind != trace.SpanKindClient {
		t.Errorf("SpanKind = %v, want SpanKindClient", sp.SpanKind)
	}
	if sp.Parent.SpanID() != parentSpan.SpanContext().SpanID() {
		t.Errorf("span parent = %v, want %v", sp.Parent.SpanID(), parentSpan.SpanContext().SpanID())
	}
	if sp.Name != "gorm.query users" {
		t.Errorf("span Name = %q, want %q", sp.Name, "gorm.query users")
	}

	attrs := make(map[string]string)
	for _, a := range sp.Attributes {
		attrs[string(a.Key)] = a.Value.Emit()
	}
	if attrs["db.system"] != "postgresql" {
		t.Errorf("db.system = %q, want postgresql", attrs["db.system"])
	}
	if attrs["db.pool.name"] != "primary" {
		t.Errorf("db.pool.name = %q, want primary", attrs["db.pool.name"])
	}
	if attrs["db.operation"] != "query" {
		t.Errorf("db.operation = %q, want query", attrs["db.operation"])
	}
	if attrs["db.sql.table"] != "users" {
		t.Errorf("db.sql.table = %q, want users", attrs["db.sql.table"])
	}
	if attrs["db.statement"] == "" {
		t.Errorf("db.statement is empty")
	}
	if strings.Contains(attrs["db.statement"], secretEmail) {
		t.Errorf("db.statement leaked bound parameter %q: %q", secretEmail, attrs["db.statement"])
	}
}

func TestOtelPlugin_ErrorAndIgnoreRecordNotFound(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	}()

	t.Run("ignores ErrRecordNotFound when configured", func(t *testing.T) {
		exporter.Reset()
		p := newOtelPlugin("mysql", "default", true)
		tx := &gorm.DB{Config: &gorm.Config{}, Statement: &gorm.Statement{
			Context: context.Background(),
			Table:   "orders",
		}}
		p.before("query")(tx)
		tx.Error = gorm.ErrRecordNotFound
		p.after(tx)

		spans := exporter.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("spans = %d, want 1", len(spans))
		}
		if spans[0].Status.Code == codes.Error {
			t.Errorf("ErrRecordNotFound should not mark span as error when ignoreRecordNotFound=true")
		}
	})

	t.Run("records ErrRecordNotFound when ignoreRecordNotFound=false", func(t *testing.T) {
		exporter.Reset()
		p := newOtelPlugin("mysql", "default", false)
		tx := &gorm.DB{Config: &gorm.Config{}, Statement: &gorm.Statement{
			Context: context.Background(),
			Table:   "orders",
		}}
		p.before("query")(tx)
		tx.Error = gorm.ErrRecordNotFound
		p.after(tx)

		spans := exporter.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("spans = %d, want 1", len(spans))
		}
		if spans[0].Status.Code != codes.Error {
			t.Errorf("Status.Code = %v, want Error", spans[0].Status.Code)
		}
	})

	t.Run("records real database errors", func(t *testing.T) {
		exporter.Reset()
		p := newOtelPlugin("mysql", "default", true)
		tx := &gorm.DB{Config: &gorm.Config{}, Statement: &gorm.Statement{
			Context: context.Background(),
			Table:   "orders",
		}}
		p.before("update")(tx)
		tx.Error = errors.New("deadlock detected")
		p.after(tx)

		spans := exporter.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("spans = %d, want 1", len(spans))
		}
		if spans[0].Status.Code != codes.Error {
			t.Errorf("Status.Code = %v, want Error", spans[0].Status.Code)
		}
		if len(spans[0].Events) == 0 {
			t.Errorf("expected error event on span")
		}
	})
}

func TestOtelPlugin_SettingsCleanupAndSQLTruncation(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	}()

	p := newOtelPlugin("postgres", "default", true)
	tx := &gorm.DB{Config: &gorm.Config{}, Statement: &gorm.Statement{
		Context: context.Background(),
		Table:   "events",
	}}
	// Build a parameterized SQL string exceeding maxTracedSQLLen with multi-byte UTF-8.
	longSQL := "INSERT INTO events VALUES " + strings.Repeat("(?, '中'),", 1000)
	tx.Statement.SQL.WriteString(longSQL)

	p.before("create")(tx)
	p.after(tx)

	// Per-operation settings must be cleared after p.after so a second call is a no-op.
	if val, ok := tx.InstanceGet(otelSpanKey); ok && val != nil {
		t.Fatalf("otelSpanKey was not cleared in after(): got %v", val)
	}
	// Replace context and ensure a duplicate after() does not overwrite it.
	type ctxKey struct{}
	newerCtx := context.WithValue(context.Background(), ctxKey{}, "keep")
	tx.Statement.Context = newerCtx
	p.after(tx)
	if tx.Statement.Context != newerCtx {
		t.Fatal("duplicate after() overwrote Statement.Context")
	}

	spans := exporter.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("spans = %d, want 1", len(spans))
	}
	var gotSQL string
	for _, a := range spans[0].Attributes {
		if string(a.Key) == "db.statement" {
			gotSQL = a.Value.Emit()
		}
	}
	if !strings.HasSuffix(gotSQL, "...") || len(gotSQL) > maxTracedSQLLen+3 {
		t.Fatalf("expected truncated SQL (len<=%d), got len=%d", maxTracedSQLLen+3, len(gotSQL))
	}
	if !utf8.ValidString(gotSQL) {
		t.Fatal("truncated SQL is not valid UTF-8")
	}
}

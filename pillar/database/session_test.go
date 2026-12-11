package database

import (
	"context"
	"testing"

	"gorm.io/gorm"
)

func TestDBAndNamedDB(t *testing.T) {
	txDefault := &gorm.DB{}
	txAnalytics := &gorm.DB{}
	fallback := &gorm.DB{Config: &gorm.Config{}, Statement: &gorm.Statement{}}

	// Nil fallback without tx returns nil safely.
	if got := DB(context.Background(), nil); got != nil {
		t.Fatalf("DB(bg, nil) = %v, want nil", got)
	}

	// Without tx in ctx, DB returns fallback bound to ctx.
	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "v1")
	got := DB(ctx, fallback)
	if got == nil || got.Statement == nil || got.Statement.Context != ctx {
		t.Fatal("DB(ctx, fallback) did not bind ctx to fallback")
	}

	// With default tx in ctx, DB returns the tx directly.
	txCtx := WithTx(ctx, txDefault)
	if got := DB(txCtx, fallback); got != txDefault {
		t.Fatal("DB(txCtx, fallback) did not return active transaction")
	}

	// NamedDB isolates transactions by connection name.
	namedCtx := WithNamedTx(txCtx, "analytics", txAnalytics)
	if got := NamedDB(namedCtx, "analytics", fallback); got != txAnalytics {
		t.Fatal("NamedDB(analytics) did not return analytics transaction")
	}
	if got := NamedDB(namedCtx, "readonly", fallback); got == txDefault || got == txAnalytics {
		t.Fatal("NamedDB(readonly) leaked another connection's transaction")
	}
}

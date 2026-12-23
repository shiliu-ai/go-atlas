package database

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/shiliu-ai/go-atlas/aether/log"
)

func TestResolveLogLevel_ShowSQLOverridesLowerLevels(t *testing.T) {
	cases := []struct {
		level   string
		showSQL bool
		want    logger.LogLevel
	}{
		{"", false, logger.Silent},
		{"error", false, logger.Error},
		{"warn", false, logger.Warn},
		{"info", false, logger.Info},
		{"debug", false, logger.Info},
		{"", true, logger.Info},
		{"error", true, logger.Info},
		{"warn", true, logger.Info},
		{"info", true, logger.Info},
	}
	for _, tc := range cases {
		if got := resolveLogLevel(tc.level, tc.showSQL); got != tc.want {
			t.Errorf("resolveLogLevel(%q, %v) = %v, want %v", tc.level, tc.showSQL, got, tc.want)
		}
	}
}

func TestGormLogger_TraceEvaluatesFCLazilyAndTruncates(t *testing.T) {
	var buf bytes.Buffer
	l := log.NewDefault(log.LevelInfo, log.WithOutput(&buf))

	gl := newGormLogger(l, logger.Warn, 200*time.Millisecond, true)
	called := false
	gl.Trace(context.Background(), time.Now(), func() (string, int64) {
		called = true
		return "SELECT 1", 1
	}, nil)
	if called {
		t.Fatal("fc() must not be called for fast successful queries at Warn level")
	}

	// RecordNotFound when ignored must also skip fc().
	gl.Trace(context.Background(), time.Now(), func() (string, int64) {
		called = true
		return "SELECT 1", 0
	}, logger.ErrRecordNotFound)
	if called {
		t.Fatal("fc() must not be called for ignored ErrRecordNotFound")
	}

	// Real error logs and truncates huge SQL statements.
	hugeSQL := "INSERT INTO t VALUES " + strings.Repeat("('x'),", 2000)
	gl.Trace(context.Background(), time.Now(), func() (string, int64) {
		called = true
		return hugeSQL, 0
	}, errors.New("boom"))
	if !called {
		t.Fatal("expected fc() to be called on real error")
	}
	if len(buf.String()) >= len(hugeSQL) {
		t.Fatalf("expected huge SQL to be truncated in log output (got len=%d vs sql=%d)", len(buf.String()), len(hugeSQL))
	}
}

func TestNamedDB_RebindsTransactionContext(t *testing.T) {
	baseDB, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 noopConnPool{},
		PreferSimpleProtocol: true,
	}), &gorm.Config{DryRun: true, DisableAutomaticPing: true})
	if err != nil {
		t.Fatalf("open dry-run db: %v", err)
	}

	outerKey := struct{ k string }{"outer"}
	innerKey := struct{ k string }{"inner"}
	outerCtx := context.WithValue(context.Background(), outerKey, "v1")
	tx := baseDB.WithContext(outerCtx)

	innerCtx := context.WithValue(WithTx(outerCtx, tx), innerKey, "v2")
	got := DB(innerCtx, baseDB)
	if got.Statement.Context.Value(innerKey) != "v2" {
		t.Fatalf("DB() did not rebind active tx to inner context")
	}
}

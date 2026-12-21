package atlas

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shiliu-ai/go-atlas/aether/log"
)

func writeTempConfig(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestConfig_UnusedKeysWarnByDefaultAndIgnoreOtherTopLevelSections(t *testing.T) {
	dir := writeTempConfig(t, `
server:
  port: 8080
  portt: 9090
health:
  show_detail: true
business:
  max_items: 10
  extra_typo: true
`)

	var buf bytes.Buffer
	l := log.NewDefault(log.LevelWarn, log.WithOutput(&buf))

	a, err := NewE("warn-test",
		WithConfigPaths(dir),
		WithLogger(l),
	)
	if err != nil {
		t.Fatalf("default mode should warn instead of failing, got: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "server.portt") || !strings.Contains(out, "health.show_detail") {
		t.Fatalf("expected warning with unknown core keys, got: %s", out)
	}
	if strings.Contains(out, "business") {
		t.Fatalf("top-level business section must not be flagged during core config load: %s", out)
	}

	buf.Reset()
	var biz struct {
		MaxItems int `mapstructure:"max_items"`
	}
	if err := a.Unmarshal("business", &biz); err != nil {
		t.Fatalf("Unmarshal business: %v", err)
	}
	if biz.MaxItems != 10 {
		t.Fatalf("MaxItems = %d, want 10", biz.MaxItems)
	}
	if !strings.Contains(buf.String(), "business.extra_typo") {
		t.Fatalf("expected warning for business.extra_typo, got: %s", buf.String())
	}
}

func TestConfig_StrictModeFailsOnUnknownCoreKey(t *testing.T) {
	dir := writeTempConfig(t, `
server:
  port: 8080
  read_timout: 5s
`)

	_, err := NewE("strict-core",
		WithConfigPaths(dir),
		WithStrictConfig(),
	)
	if !errors.Is(err, ErrUnusedConfigKey) {
		t.Fatalf("expected ErrUnusedConfigKey, got: %v", err)
	}
	if !strings.Contains(err.Error(), "server.read_timout") {
		t.Fatalf("expected offending key in error, got: %v", err)
	}
}

func TestConfig_StrictModeFailsOnUnknownSectionAndMapEntryKey(t *testing.T) {
	dir := writeTempConfig(t, `
server:
  port: 8080
databases:
  default:
    driver: mysql
    max_open_conn: 50
`)

	a, err := NewE("strict-section",
		WithConfigPaths(dir),
		WithStrictConfig(),
	)
	if err != nil {
		t.Fatalf("valid core config with unrelated top-level section must succeed, got: %v", err)
	}

	type dbCfg struct {
		Driver       string `mapstructure:"driver"`
		MaxOpenConns int    `mapstructure:"max_open_conns"`
	}
	var dbs map[string]dbCfg
	err = a.Unmarshal("databases", &dbs)
	if !errors.Is(err, ErrUnusedConfigKey) {
		t.Fatalf("expected ErrUnusedConfigKey on map entry typo, got: %v", err)
	}
	if !strings.Contains(err.Error(), "databases[default].max_open_conn") {
		t.Fatalf("expected databases[default].max_open_conn in error, got: %v", err)
	}
}

func TestConfig_StrictModePassesCleanConfig(t *testing.T) {
	dir := writeTempConfig(t, `
server:
  port: 8080
log:
  level: info
health:
  show_details: false
business:
  region: ap-east-1
`)

	a, err := NewE("strict-clean",
		WithConfigPaths(dir),
		WithStrictConfig(),
	)
	if err != nil {
		t.Fatalf("clean config should pass strict mode, got: %v", err)
	}

	var biz struct {
		Region string `mapstructure:"region"`
	}
	if err := a.Unmarshal("business", &biz); err != nil {
		t.Fatalf("clean section should pass strict mode, got: %v", err)
	}
	if biz.Region != "ap-east-1" {
		t.Fatalf("Region = %q, want ap-east-1", biz.Region)
	}
}

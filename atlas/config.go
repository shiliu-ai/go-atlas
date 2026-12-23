package atlas

import (
	"context"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"

	"github.com/shiliu-ai/go-atlas/aether/log"
)

// ErrConfigNotFound is returned (wrapped) by Atlas.Unmarshal and Core.Unmarshal
// when neither the config file nor matching environment variables provide the
// requested section. Pillars with optional config sections should check
// errors.Is(err, atlas.ErrConfigNotFound) so genuine decode/type errors still
// fail fast at startup.
var ErrConfigNotFound = stderrors.New("config section not found")

// ErrUnusedConfigKey is returned (wrapped) when WithStrictConfig is enabled and
// a decoded config section contains keys that do not match any field on the
// target struct.
var ErrUnusedConfigKey = stderrors.New("unused config keys")

// coreConfig holds only what Atlas Core needs (server, log, i18n, middleware).
type coreConfig struct {
	Server     serverConfig     `mapstructure:"server"`
	Log        logConfig        `mapstructure:"log"`
	I18n       i18nConfig       `mapstructure:"i18n"`
	Middleware middlewareConfig `mapstructure:"middleware"`
	Health     healthConfig     `mapstructure:"health"`
}

// healthConfig holds health-endpoint configuration.
type healthConfig struct {
	// ShowDetails controls whether /healthz includes the per-pillar breakdown
	// (names, status, latency). Default false returns only the aggregate status,
	// so an unauthenticated caller cannot enumerate backends or their state.
	// Enable only on internal/authenticated endpoints.
	ShowDetails bool `mapstructure:"show_details"`
	// Timeout bounds each individual Pillar health check on /healthz so a single
	// hung dependency cannot stall the whole endpoint. Defaults to 3s.
	Timeout time.Duration `mapstructure:"timeout"`
}

// logConfig holds logging configuration.
type logConfig struct {
	Level  string `mapstructure:"level"`
	Format string `mapstructure:"format"`
}

// i18nConfig holds i18n configuration.
type i18nConfig struct {
	Default string `mapstructure:"default"`
}

// middlewareConfig holds middleware configuration.
type middlewareConfig struct {
	CORS      corsConfig   `mapstructure:"cors"`
	RateLimit rateLimitCfg `mapstructure:"rate_limit"`
}

// rateLimitCfg holds rate limiter YAML-friendly configuration.
type rateLimitCfg struct {
	Rate   int           `mapstructure:"rate"`
	Window time.Duration `mapstructure:"window"`
}

// decoderWithSquash enables mapstructure squash so that embedded structs
// (tagged with `mapstructure:",squash"`) are flattened during decode.
func decoderWithSquash(dc *mapstructure.DecoderConfig) {
	dc.Squash = true
}

// supportedConfigExts lists the config file extensions probed during file
// discovery before environment-variable interpolation.
var supportedConfigExts = []string{"yaml", "yml", "json", "toml"}

// findConfigFile locates the first matching config file in paths for configName.
func findConfigFile(configName string, paths []string) (path, ext string) {
	if filepath.Ext(configName) != "" {
		for _, dir := range paths {
			candidate := filepath.Join(dir, configName)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate, strings.TrimPrefix(filepath.Ext(candidate), ".")
			}
		}
		return "", ""
	}
	for _, dir := range paths {
		for _, e := range supportedConfigExts {
			candidate := filepath.Join(dir, configName+"."+e)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate, e
			}
		}
	}
	return "", ""
}

// expandEnvBraced expands ${VAR}, ${VAR:-default}, and ${VAR-default} references
// in config content while leaving bare $VAR tokens untouched (so passwords,
// bcrypt hashes, and regexes containing '$' are never corrupted). Use $${VAR}
// to emit a literal ${VAR}.
func expandEnvBraced(input string) string {
	var b strings.Builder
	b.Grow(len(input))

	for i := 0; i < len(input); {
		if input[i] == '$' && i+1 < len(input) {
			// Escaped dollar: $${...} -> literal ${...}
			if input[i+1] == '$' && i+2 < len(input) && input[i+2] == '{' {
				b.WriteString("${")
				i += 3
				continue
			}
			if input[i+1] == '{' {
				end := strings.IndexByte(input[i+2:], '}')
				if end >= 0 {
					expr := input[i+2 : i+2+end]
					b.WriteString(resolveEnvExpr(expr))
					i = i + 2 + end + 1
					continue
				}
			}
		}
		b.WriteByte(input[i])
		i++
	}
	return b.String()
}

func resolveEnvExpr(expr string) string {
	// Scan for the first operator ('-' or ':-') so default values containing
	// ':-' inside ${VAR-foo:-bar} are never misparsed as part of the var name.
	for i := 0; i < len(expr); i++ {
		if expr[i] == ':' && i+1 < len(expr) && expr[i+1] == '-' {
			if i == 0 {
				return ""
			}
			name := expr[:i]
			def := expr[i+2:]
			if val, ok := os.LookupEnv(name); ok && val != "" {
				return val
			}
			return def
		}
		if expr[i] == '-' {
			if i == 0 {
				return ""
			}
			name := expr[:i]
			def := expr[i+1:]
			if val, ok := os.LookupEnv(name); ok {
				return val
			}
			return def
		}
	}
	if val, ok := os.LookupEnv(expr); ok {
		return val
	}
	return ""
}

// envKeyName converts a dotted config key path and prefix into the canonical
// environment variable name (e.g. prefix="APP", path="server.port" -> "APP_SERVER_PORT").
func envKeyName(envPrefix, keyPath string) string {
	normalized := strings.ToUpper(strings.ReplaceAll(keyPath, ".", "_"))
	if envPrefix == "" {
		return normalized
	}
	return strings.ToUpper(envPrefix) + "_" + normalized
}

// collectStructKeys extracts dotted mapstructure key paths for all exported
// fields of a struct type (recursing into nested and squashed structs).
// Tracks visited struct types on the active recursion path so self-referential
// structs cannot cause infinite recursion.
func collectStructKeys(t reflect.Type, prefix string) []string {
	return collectStructKeysVisited(t, prefix, make(map[reflect.Type]bool))
}

func collectStructKeysVisited(t reflect.Type, prefix string, visiting map[reflect.Type]bool) []string {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct || visiting[t] {
		return nil
	}
	visiting[t] = true
	defer delete(visiting, t)

	var keys []string
	for i := range t.NumField() {
		f := t.Field(i)
		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		// Allow anonymous embedded structs even if the embedded type name is
		// unexported, since mapstructure can still decode their exported fields.
		if !f.IsExported() && (!f.Anonymous || ft.Kind() != reflect.Struct) {
			continue
		}

		tag := f.Tag.Get("mapstructure")
		if tag == "-" {
			continue
		}
		parts := strings.Split(tag, ",")
		name := parts[0]
		squash := false
		for _, opt := range parts[1:] {
			if opt == "squash" {
				squash = true
			}
		}
		if name == "" && !squash {
			if f.Anonymous {
				squash = true
			} else {
				name = strings.ToLower(f.Name)
			}
		}

		if squash && ft.Kind() == reflect.Struct && ft != reflect.TypeOf(time.Time{}) {
			keys = append(keys, collectStructKeysVisited(ft, prefix, visiting)...)
			continue
		}

		fullKey := name
		if prefix != "" {
			fullKey = prefix + "." + name
		}

		if ft.Kind() == reflect.Struct && ft != reflect.TypeOf(time.Time{}) {
			keys = append(keys, collectStructKeysVisited(ft, fullKey, visiting)...)
		} else {
			keys = append(keys, fullKey)
		}
	}
	return keys
}

// decoderWithMetadata returns a Viper DecoderConfigOption that enables
// mapstructure squash and captures decode metadata (including unused keys).
func decoderWithMetadata(md *mapstructure.Metadata) viper.DecoderConfigOption {
	return func(dc *mapstructure.DecoderConfig) {
		dc.Squash = true
		dc.Metadata = md
	}
}

func reportUnusedKeys(section string, unused []string, logger log.Logger, strict bool) error {
	if len(unused) == 0 {
		return nil
	}
	keys := make([]string, len(unused))
	for i, k := range unused {
		switch {
		case section == "":
			keys[i] = k
		case strings.HasPrefix(k, "["):
			keys[i] = section + k
		default:
			keys[i] = section + "." + k
		}
	}
	sort.Strings(keys)
	if strict {
		if section != "" {
			return fmt.Errorf("atlas: %w in %q: %s", ErrUnusedConfigKey, section, strings.Join(keys, ", "))
		}
		return fmt.Errorf("atlas: %w: %s", ErrUnusedConfigKey, strings.Join(keys, ", "))
	}
	if logger != nil {
		logger.Warn(context.Background(), "atlas: unknown config keys ignored",
			log.F("section", section),
			log.F("keys", keys),
		)
	}
	return nil
}

// collectUnusedCoreKeys inspects each of Atlas's five core config sections
// (server, log, i18n, middleware, health) individually so unknown keys inside
// those sections are caught without flagging Pillar or user-defined top-level
// sections.
func collectUnusedCoreKeys(v *viper.Viper) []string {
	sections := []struct {
		name   string
		target func() any
	}{
		{"server", func() any { return &serverConfig{} }},
		{"log", func() any { return &logConfig{} }},
		{"i18n", func() any { return &i18nConfig{} }},
		{"middleware", func() any { return &middlewareConfig{} }},
		{"health", func() any { return &healthConfig{} }},
	}
	var unused []string
	for _, sec := range sections {
		sub := v.Sub(sec.name)
		if sub == nil {
			continue
		}
		var md mapstructure.Metadata
		if err := sub.Unmarshal(sec.target(), decoderWithMetadata(&md)); err == nil {
			for _, k := range md.Unused {
				unused = append(unused, sec.name+"."+k)
			}
		}
	}
	sort.Strings(unused)
	return unused
}

// unmarshalSection decodes the config section at key into target, applying
// mapstructure squash and supporting environment variable overrides even when
// the section or individual fields are absent from the YAML file.
// Any keys present in the decoded section that do not match target fields are
// logged at WARN (or returned as ErrUnusedConfigKey when strict is true).
func unmarshalSection(v *viper.Viper, envPrefix, key string, target any, logger log.Logger, strict bool) error {
	if v == nil {
		return fmt.Errorf("atlas: %w: %q", ErrConfigNotFound, key)
	}

	fieldKeys := collectStructKeys(reflect.TypeOf(target), "")
	sub := v.Sub(key)

	if sub != nil {
		// Bind struct field keys on the sub-viper so env vars override or fill
		// fields omitted in the YAML file.
		for _, fk := range fieldKeys {
			_ = sub.BindEnv(fk, envKeyName(envPrefix, key+"."+fk))
		}
		var md mapstructure.Metadata
		if err := sub.Unmarshal(target, decoderWithMetadata(&md)); err != nil {
			return err
		}
		return reportUnusedKeys(key, md.Unused, logger, strict)
	}

	// YAML section is absent. For struct targets, check whether any field is
	// supplied via environment variables (e.g. APP_REDIS_ADDR in containerized
	// deployments without a config file).
	if len(fieldKeys) > 0 {
		envSub := viper.New()
		matched := false
		for _, fk := range fieldKeys {
			envName := envKeyName(envPrefix, key+"."+fk)
			if _, ok := os.LookupEnv(envName); ok {
				matched = true
			}
			_ = envSub.BindEnv(fk, envName)
		}
		if matched {
			return envSub.Unmarshal(target, decoderWithSquash)
		}
	}

	return fmt.Errorf("atlas: %w: %q", ErrConfigNotFound, key)
}

// loadConfig reads configuration from file (with ${VAR} interpolation) and
// environment variables using Viper. It returns the raw viper instance for
// Pillar config access, the decoded coreConfig, and any unused keys discovered
// inside the core config sections.
func loadConfig(configName string, paths []string, envPrefix string) (*viper.Viper, coreConfig, []string, error) {
	v := viper.New()
	v.SetConfigName(configName)

	for _, p := range paths {
		v.AddConfigPath(p)
	}

	v.SetEnvPrefix(envPrefix)
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()

	if cfgFile, ext := findConfigFile(configName, paths); cfgFile != "" {
		raw, err := os.ReadFile(cfgFile)
		if err != nil {
			return nil, coreConfig{}, nil, fmt.Errorf("atlas: read config %q: %w", cfgFile, err)
		}
		v.SetConfigFile(cfgFile)
		v.SetConfigType(ext)
		expanded := expandEnvBraced(string(raw))
		if err := v.ReadConfig(strings.NewReader(expanded)); err != nil {
			return nil, coreConfig{}, nil, fmt.Errorf("atlas: read config: %w", err)
		}
	} else if err := v.ReadInConfig(); err != nil {
		var notFound viper.ConfigFileNotFoundError
		if !stderrors.As(err, &notFound) {
			return nil, coreConfig{}, nil, fmt.Errorf("atlas: read config: %w", err)
		}
	}

	// Bind coreConfig struct keys so env vars (e.g. APP_SERVER_PORT) work even
	// when no config file exists.
	var cfg coreConfig
	for _, fk := range collectStructKeys(reflect.TypeOf(cfg), "") {
		_ = v.BindEnv(fk, envKeyName(envPrefix, fk))
	}

	if err := v.Unmarshal(&cfg, decoderWithSquash); err != nil {
		return nil, coreConfig{}, nil, fmt.Errorf("atlas: unmarshal core config: %w", err)
	}

	return v, cfg, collectUnusedCoreKeys(v), nil
}

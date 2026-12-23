package sms

import (
	"fmt"
	"time"
)

const DefaultName = "default"

// Config is the unified SMS configuration.
type Config struct {
	Driver  string        `mapstructure:"driver"` // "tencentcloud"
	Tencent TencentConfig `mapstructure:"tencent"`
}

// TencentConfig holds Tencent Cloud SMS configuration.
type TencentConfig struct {
	SecretID   string        `mapstructure:"secret_id"`
	SecretKey  string        `mapstructure:"secret_key"`
	AppID      string        `mapstructure:"app_id"`      // SmsSdkAppId
	Sign       string        `mapstructure:"sign"`        // Default SMS signature
	TemplateID string        `mapstructure:"template_id"` // Default SMS template ID
	Region     string        `mapstructure:"region"`      // Default: "ap-guangzhou"
	Timeout    time.Duration `mapstructure:"timeout"`     // HTTP request timeout, defaults to 15s
}

// newSMS creates an SMS instance based on the driver specified in Config.
func newSMS(cfg Config) (SMS, error) {
	switch cfg.Driver {
	case "tencentcloud":
		return NewTencent(cfg.Tencent)
	default:
		return nil, fmt.Errorf("sms: unsupported driver %q", cfg.Driver)
	}
}

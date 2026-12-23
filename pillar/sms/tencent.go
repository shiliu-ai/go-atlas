package sms

import (
	"context"
	"fmt"
	"time"

	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/profile"
	tcsms "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/sms/v20210111"
)

const defaultTencentTimeout = 15 * time.Second

// TencentSMS implements SMS using Tencent Cloud SMS service.
type TencentSMS struct {
	client *tcsms.Client
	cfg    TencentConfig
}

// NewTencent creates a new Tencent Cloud SMS client.
func NewTencent(cfg TencentConfig) (*TencentSMS, error) {
	if cfg.SecretID == "" || cfg.SecretKey == "" {
		return nil, fmt.Errorf("sms/tencent: secret_id and secret_key are required")
	}
	if cfg.AppID == "" {
		return nil, fmt.Errorf("sms/tencent: app_id is required")
	}
	if cfg.Region == "" {
		cfg.Region = "ap-guangzhou"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTencentTimeout
	}

	credential := common.NewCredential(cfg.SecretID, cfg.SecretKey)
	cpf := profile.NewClientProfile()
	reqTimeout := int((cfg.Timeout + time.Second - 1) / time.Second)
	if reqTimeout < 1 {
		reqTimeout = 1
	}
	cpf.HttpProfile.ReqTimeout = reqTimeout

	client, err := tcsms.NewClient(credential, cfg.Region, cpf)
	if err != nil {
		return nil, fmt.Errorf("sms: create tencent client: %w", err)
	}

	return &TencentSMS{client: client, cfg: cfg}, nil
}

func (t *TencentSMS) Send(ctx context.Context, req *SendRequest) error {
	if req == nil || req.Phone == "" {
		return ErrInvalidPhone
	}

	sign := req.Sign
	if sign == "" {
		sign = t.cfg.Sign
	}

	templateID := req.TemplateID
	if templateID == "" {
		templateID = t.cfg.TemplateID
	}

	request := tcsms.NewSendSmsRequest()
	request.SmsSdkAppId = common.StringPtr(t.cfg.AppID)
	request.SignName = common.StringPtr(sign)
	request.TemplateId = common.StringPtr(templateID)
	request.PhoneNumberSet = common.StringPtrs([]string{req.Phone})
	if len(req.Params) > 0 {
		request.TemplateParamSet = common.StringPtrs(req.Params)
	}

	response, err := t.client.SendSmsWithContext(ctx, request)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrProviderError, err)
	}

	// Check per-number send status.
	if response.Response != nil && len(response.Response.SendStatusSet) > 0 {
		status := response.Response.SendStatusSet[0]
		if status.Code != nil && *status.Code != "Ok" {
			msg := ""
			if status.Message != nil {
				msg = *status.Message
			}
			return fmt.Errorf("%w: [%s] %s", ErrSendFailed, *status.Code, msg)
		}
	}

	return nil
}

func (t *TencentSMS) Ping(_ context.Context) error {
	return nil
}

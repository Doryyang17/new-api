package service

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

const (
	BillingSourceWallet       = "wallet"
	BillingSourceSubscription = "subscription"
)

func validateTokenQuotaAvailable(c *gin.Context, relayInfo *relaycommon.RelayInfo, quota int) *types.NewAPIError {
	if quota <= 0 || relayInfo.IsPlayground || relayInfo.TokenUnlimited {
		return nil
	}
	if c == nil {
		return types.NewErrorWithStatusCode(fmt.Errorf("token quota context is unavailable"), types.ErrorCodePreConsumeTokenQuotaFailed, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
	}
	value, exists := c.Get("token_quota")
	tokenQuota, ok := value.(int)
	if !exists || !ok {
		return types.NewErrorWithStatusCode(fmt.Errorf("token quota context is unavailable"), types.ErrorCodePreConsumeTokenQuotaFailed, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
	}
	if tokenQuota < quota {
		return types.NewErrorWithStatusCode(
			fmt.Errorf("token quota is not enough, token remain quota: %s, need quota: %s", logger.FormatQuota(tokenQuota), logger.FormatQuota(quota)),
			types.ErrorCodePreConsumeTokenQuotaFailed,
			http.StatusForbidden,
			types.ErrOptionWithSkipRetry(),
			types.ErrOptionWithNoRecordErrorLog(),
		)
	}
	return nil
}

// ValidatePreConsumeBilling performs the native billing eligibility checks
// without reserving or deducting quota. Request-protection modules can run
// after this check and before PreConsumeBilling without charging rejected
// requests. PreConsumeBilling remains authoritative and rechecks atomically.
func ValidatePreConsumeBilling(c *gin.Context, preConsumedQuota int, relayInfo *relaycommon.RelayInfo) *types.NewAPIError {
	if relayInfo == nil {
		return types.NewError(fmt.Errorf("relayInfo is nil"), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	if relayInfo.QuotaClamp != nil {
		return types.NewErrorWithStatusCode(
			relayInfo.QuotaClamp,
			types.ErrorCodeModelPriceError,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	if preConsumedQuota < 0 {
		return types.NewErrorWithStatusCode(
			fmt.Errorf("pre-consume quota cannot be negative: %d", preConsumedQuota),
			types.ErrorCodeModelPriceError,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	validateWallet := func() *types.NewAPIError {
		userQuota, err := model.GetUserQuota(relayInfo.UserId, false)
		if err != nil {
			return types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
		}
		bonusAmount, err := model.GetActiveCheckinBonusAmount(relayInfo.UserId, time.Now())
		if err != nil {
			return types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
		}
		if userQuota <= 0 && bonusAmount <= 0 {
			return types.NewErrorWithStatusCode(
				fmt.Errorf("用户额度不足, 剩余额度: %s", logger.FormatQuota(userQuota)),
				types.ErrorCodeInsufficientUserQuota,
				http.StatusForbidden,
				types.ErrOptionWithSkipRetry(),
				types.ErrOptionWithNoRecordErrorLog(),
			)
		}
		if userQuota+bonusAmount-preConsumedQuota < 0 {
			return types.NewErrorWithStatusCode(
				fmt.Errorf("预扣费额度失败, 用户剩余额度: %s, 需要预扣费额度: %s", logger.FormatQuota(userQuota), logger.FormatQuota(preConsumedQuota)),
				types.ErrorCodeInsufficientUserQuota,
				http.StatusForbidden,
				types.ErrOptionWithSkipRetry(),
				types.ErrOptionWithNoRecordErrorLog(),
			)
		}
		relayInfo.UserQuota = userQuota

		effectiveQuota := preConsumedQuota
		trustQuota := operation_setting.GetQuotaSetting().TrustQuotaUSD * common.QuotaPerUnit
		tokenTrusted := relayInfo.TokenUnlimited
		if !tokenTrusted && c != nil {
			tokenTrusted = float64(c.GetInt("token_quota")) > trustQuota
		}
		if !relayInfo.ForcePreConsume && trustQuota > 0 && !math.IsNaN(trustQuota) && !math.IsInf(trustQuota, 0) && tokenTrusted && float64(userQuota) > trustQuota {
			effectiveQuota = 0
		}
		return validateTokenQuotaAvailable(c, relayInfo, effectiveQuota)
	}

	validateSubscription := func() *types.NewAPIError {
		subscriptionQuota := preConsumedQuota
		if subscriptionQuota <= 0 {
			subscriptionQuota = 1
		}
		if tokenErr := validateTokenQuotaAvailable(c, relayInfo, subscriptionQuota); tokenErr != nil {
			return tokenErr
		}
		bonusAmount, err := model.GetActiveCheckinBonusAmount(relayInfo.UserId, time.Now())
		if err != nil {
			return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
		}
		remainingQuota := subscriptionQuota - bonusAmount
		if remainingQuota <= 0 {
			return nil
		}
		available, err := model.CanPreConsumeUserSubscription(relayInfo.UserId, int64(remainingQuota))
		if err != nil {
			return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
		}
		if !available {
			return types.NewErrorWithStatusCode(
				fmt.Errorf("订阅额度不足或未配置订阅: subscription quota insufficient, need=%d", remainingQuota),
				types.ErrorCodeInsufficientUserQuota,
				http.StatusForbidden,
				types.ErrOptionWithSkipRetry(),
				types.ErrOptionWithNoRecordErrorLog(),
			)
		}
		return nil
	}

	pref := common.NormalizeBillingPreference(relayInfo.UserSetting.BillingPreference)
	switch pref {
	case "subscription_only":
		return validateSubscription()
	case "wallet_only":
		return validateWallet()
	case "wallet_first":
		walletErr := validateWallet()
		if walletErr == nil || walletErr.GetErrorCode() != types.ErrorCodeInsufficientUserQuota {
			return walletErr
		}
		return validateSubscription()
	case "subscription_first":
		fallthrough
	default:
		hasSubscription, err := model.HasActiveUserSubscription(relayInfo.UserId)
		if err != nil {
			return types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
		}
		if !hasSubscription {
			return validateWallet()
		}
		subscriptionErr := validateSubscription()
		if subscriptionErr == nil || subscriptionErr.GetErrorCode() != types.ErrorCodeInsufficientUserQuota {
			return subscriptionErr
		}
		allowOverflow, err := model.UserActiveSubscriptionsAllowWalletOverflow(relayInfo.UserId)
		if err != nil {
			return types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
		}
		if !allowOverflow {
			return subscriptionErr
		}
		return validateWallet()
	}
}

// ValidateImmediateWalletCharge checks the wallet, check-in bonus, and token
// quota used by immediate-charge paths such as Midjourney without mutating any
// balance.
func ValidateImmediateWalletCharge(c *gin.Context, quota int, relayInfo *relaycommon.RelayInfo) *types.NewAPIError {
	if relayInfo == nil {
		return types.NewError(fmt.Errorf("relayInfo is nil"), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	if relayInfo.QuotaClamp != nil {
		return types.NewErrorWithStatusCode(relayInfo.QuotaClamp, types.ErrorCodeModelPriceError, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	if quota < 0 {
		return types.NewErrorWithStatusCode(fmt.Errorf("quota cannot be negative: %d", quota), types.ErrorCodeModelPriceError, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	userQuota, err := model.GetUserQuota(relayInfo.UserId, false)
	if err != nil {
		return types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
	}
	bonusAmount, err := model.GetActiveCheckinBonusAmount(relayInfo.UserId, time.Now())
	if err != nil {
		return types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
	}
	if userQuota+bonusAmount-quota < 0 {
		return types.NewErrorWithStatusCode(
			fmt.Errorf("用户额度不足, 剩余额度: %s", logger.FormatQuota(userQuota)),
			types.ErrorCodeInsufficientUserQuota,
			http.StatusForbidden,
			types.ErrOptionWithSkipRetry(),
			types.ErrOptionWithNoRecordErrorLog(),
		)
	}
	relayInfo.UserQuota = userQuota
	return validateTokenQuotaAvailable(c, relayInfo, quota)
}

// PreConsumeBilling 根据用户计费偏好创建 BillingSession 并执行预扣费。
// 会话存储在 relayInfo.Billing 上，供后续 Settle / Refund 使用。
// 会话已存在时（任务重试换到另一个渠道）把预扣补到 preConsumedQuota，
// 和首次预扣一样必须由余额覆盖。
func PreConsumeBilling(c *gin.Context, preConsumedQuota int, relayInfo *relaycommon.RelayInfo) *types.NewAPIError {
	if relayInfo != nil && relayInfo.QuotaClamp != nil {
		return types.NewErrorWithStatusCode(
			relayInfo.QuotaClamp,
			types.ErrorCodeModelPriceError,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	if preConsumedQuota < 0 {
		return types.NewErrorWithStatusCode(
			fmt.Errorf("pre-consume quota cannot be negative: %d", preConsumedQuota),
			types.ErrorCodeModelPriceError,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	if relayInfo != nil && relayInfo.Billing != nil {
		if err := relayInfo.Billing.ReserveBeforeSubmit(preConsumedQuota); err != nil {
			var apiErr *types.NewAPIError
			if errors.As(err, &apiErr) {
				return apiErr
			}
			return types.NewErrorWithStatusCode(err, types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry())
		}
		return nil
	}
	session, apiErr := NewBillingSession(c, relayInfo, preConsumedQuota)
	if apiErr != nil {
		return apiErr
	}
	relayInfo.Billing = session
	return nil
}

// ---------------------------------------------------------------------------
// SettleBilling — 后结算辅助函数
// ---------------------------------------------------------------------------

func settlementToken(info *relaycommon.RelayInfo) *model.SettlementToken {
	// Legacy wallet-only calls can have neither a session nor a token.
	if info.IsPlayground || (info.Billing == nil && info.TokenId == 0 && info.TokenKey == "") {
		return nil
	}
	return &model.SettlementToken{ID: info.TokenId, Key: info.TokenKey}
}

// isEmptyGenerationFailure 只识别生成失败且没有实际产出的请求。
// 禁止仅凭输出 Token 为 0 免扣费。Embedding、重排、审核等接口本来就可能只计输入，
// Gemini 的生成和向量接口还共用同一个 RelayMode，必须按原始请求类型区分。
func isEmptyGenerationFailure(info *relaycommon.RelayInfo, usage *dto.Usage) bool {
	if info.Generation.HasOutput || info.Generation.DownstreamStopped || info.PerformanceBusinessRejection {
		return false
	}
	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		if info.RelayMode != relayconstant.RelayModeChatCompletions && info.RelayMode != relayconstant.RelayModeCompletions {
			return false
		}
	case types.RelayFormatClaude, types.RelayFormatOpenAIResponses:
		// Messages and Responses are generation protocols.
	case types.RelayFormatGemini:
		if _, ok := info.Request.(*dto.GeminiChatRequest); !ok || info.RelayMode != relayconstant.RelayModeGemini {
			return false
		}
	default:
		return false
	}
	failed := info.Generation.JSONUnfinished
	if info.StreamStatus != nil {
		failed = info.StreamStatus.FailedOrInterrupted()
	}
	return failed && !hasBillableOutput(info, usage)
}

// settleUsageQuota 在定价后、扣款和更新用量前统一判断「无输出失败不扣费」。
// 协议层只记录响应事实，不能为免扣费改写响应或触发重试。命中后仍须以 0 结算，
// 提前返回会留下预扣额度。消费日志必须使用本函数返回的实际扣费金额。
//
// 结算回滚时只扣了预扣额。提交结果未知时保留预扣额和预期扣费金额，供管理员核对。
func settleUsageQuota(ctx *gin.Context, info *relaycommon.RelayInfo, usage *dto.Usage, quota int, billable bool) (int, map[string]any) {
	info.EmptyFailure = isEmptyGenerationFailure(info, usage)
	if info.EmptyFailure && info.HasChannelMeta() && info.ChannelSetting.NoChargeEmptyFailure {
		quota, billable = 0, false
	}
	var admin map[string]any
	if err := SettleBilling(ctx, info, quota); err != nil {
		logger.LogError(ctx, common.LogText("error settling billing: %s", err.Error()))
		reserved := info.FinalPreConsumedQuota
		if info.Billing != nil {
			reserved = info.Billing.GetPreConsumedQuota()
		}
		unknown := errors.Is(err, model.ErrSettlementCommitUnknown)
		admin = map[string]any{
			"settlement_failure": map[string]any{
				"expected_quota": quota, "pre_consumed_quota": reserved, "commit_unknown": unknown,
			},
		}
		if !unknown {
			quota = reserved
		}
	}
	if billable || quota > 0 {
		model.UpdateUserUsedQuotaAndRequestCount(info.UserId, quota)
		model.UpdateChannelUsedQuota(info.ChannelId, quota)
	}
	return quota, admin
}

// SettleBilling 执行调用方确定的最终扣款。不要在这里重新判断免扣费，
// 否则扣款会和 settleUsageQuota 记录的用量、消费日志不一致。
// 如果 RelayInfo 上有 BillingSession 则通过 session 结算，
// 否则回退到旧的 PostConsumeQuota 路径（兼容按次计费等场景）。
func SettleBilling(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, actualQuota int) error {
	if relayInfo.RealtimeCommitUnknown {
		return model.ErrSettlementCommitUnknown
	}
	if actualQuota < 0 {
		return errors.New("actual quota cannot be negative")
	}
	if relayInfo.Billing != nil {
		preConsumed := relayInfo.Billing.GetPreConsumedQuota()
		delta := actualQuota - preConsumed

		if delta > 0 {
			logger.LogInfo(ctx, common.LogText("charging the difference after pre-consume: %s (actual %s, pre-consumed %s)",
				logger.FormatQuota(delta),
				logger.FormatQuota(actualQuota),
				logger.FormatQuota(preConsumed),
			))
		} else if delta < 0 {
			logger.LogInfo(ctx, common.LogText("refunding the difference after pre-consume: %s (actual %s, pre-consumed %s)",
				logger.FormatQuota(-delta),
				logger.FormatQuota(actualQuota),
				logger.FormatQuota(preConsumed),
			))
		} else {
			logger.LogInfo(ctx, common.LogText("pre-consumed quota matches the actual quota, no adjustment: %s (per-request billing)",
				logger.FormatQuota(actualQuota),
			))
		}

		if err := relayInfo.Billing.Settle(actualQuota); err != nil {
			return err
		}

		// 发送额度通知（订阅计费使用订阅剩余额度）
		if relayInfo.OriginalFundingConsumed > 0 {
			if relayInfo.BillingSource == BillingSourceSubscription {
				checkAndSendSubscriptionQuotaNotify(relayInfo)
			} else {
				checkAndSendQuotaNotify(relayInfo)
			}
		}
		return nil
	}

	// 回退：无 BillingSession 时使用旧路径
	quotaDelta := actualQuota - relayInfo.FinalPreConsumedQuota
	if quotaDelta != 0 {
		return PostConsumeQuota(relayInfo, quotaDelta, relayInfo.FinalPreConsumedQuota, true)
	}
	return nil
}

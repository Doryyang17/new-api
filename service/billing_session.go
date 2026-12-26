package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
)

// A handler that outlives the drain deadline can still submit a refund.
// Each non-empty period has its own completion signal, so a late submission
// can never race a WaitGroup being reused by a previous waiter.
var billingRefunds struct {
	mu     sync.Mutex
	active int
	idle   chan struct{}
}

// WaitBillingRefunds joins accepted refunds after their producers stop.
func WaitBillingRefunds(ctx context.Context) error {
	for {
		billingRefunds.mu.Lock()
		idle := billingRefunds.idle
		billingRefunds.mu.Unlock()
		if idle == nil {
			return nil
		}
		if err := common.WaitForShutdown(ctx, idle); err != nil {
			return err
		}
	}
}

// ---------------------------------------------------------------------------
// BillingSession — 统一计费会话
// ---------------------------------------------------------------------------

// BillingSession 封装单次请求的预扣费/结算/退款生命周期。
// 实现 relaycommon.BillingSettler 接口。
type BillingSession struct {
	relayInfo        *relaycommon.RelayInfo
	funding          FundingSource
	preConsumedQuota int    // 实际预扣额度（信任用户可能为 0）
	tokenConsumed    int    // 令牌额度实际扣减量
	trusted          bool   // 是否命中信任额度旁路
	settlementDelta  int    // 开始结算后固定差额，不能再追加预扣或退回预扣
	commitErr        error  // 提交结果不明时禁止重放非幂等增量
	settled          bool   // Settle 全部完成（资金 + 令牌）
	refunded         bool   // Refund 已调用
	lang             string // 请求声明的语言，为空表示未声明
	mu               sync.Mutex
}

// Settle 根据实际消耗额度进行结算。
// 事务回滚后可重试相同的差额。已交付的请求不能再按失败请求退款。
func (s *BillingSession) Settle(actualQuota int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settled || s.refunded {
		return nil
	}
	if s.relayInfo.RealtimeCommitUnknown {
		return model.ErrSettlementCommitUnknown
	}
	if s.commitErr != nil {
		return s.commitErr
	}
	if actualQuota < 0 {
		return errors.New("actual quota cannot be negative")
	}
	delta := actualQuota - s.GetPreConsumedQuota()
	if s.settlementDelta != 0 && delta != s.settlementDelta {
		return errors.New("cannot change quota during settlement retry")
	}
	s.settlementDelta = delta
	if err := s.funding.Settle(delta, settlementToken(s.relayInfo)); err != nil {
		if errors.Is(err, model.ErrSettlementCommitUnknown) {
			s.commitErr = err
		}
		return err
	}
	s.syncRelayInfo()
	s.settled = true
	return nil
}

// Refund 同步退还所有预扣费。只有资金来源和令牌额度都恢复成功后，
// 会话才会标记为已退款，从而保证后续违规费基于最新余额重新扣减。
func (s *BillingSession) Refund(c *gin.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settled || s.refunded || !s.needsRefundLocked() {
		return nil
	}

	logger.LogInfo(c, common.LogText("user %d request failed, refunding the pre-consumed quota (token_quota=%s, funding=%s)",
		s.relayInfo.UserId,
		logger.FormatQuota(s.tokenConsumed),
		s.funding.Source(),
	))

	billingRefunds.mu.Lock()
	if billingRefunds.active == 0 {
		billingRefunds.idle = make(chan struct{})
	}
	billingRefunds.active++
	billingRefunds.mu.Unlock()
	defer func() {
		billingRefunds.mu.Lock()
		billingRefunds.active--
		if billingRefunds.active == 0 {
			close(billingRefunds.idle)
			billingRefunds.idle = nil
		}
		billingRefunds.mu.Unlock()
	}()

	if err := s.funding.Refund(); err != nil {
		return fmt.Errorf("refund billing source: %w", err)
	}
	if bonusFunding, ok := s.funding.(*CheckinBonusFunding); ok && bonusFunding.tokenHandled {
		s.tokenConsumed = 0
	}
	if s.tokenConsumed > 0 && !s.relayInfo.IsPlayground {
		if err := model.IncreaseTokenQuota(s.relayInfo.TokenId, s.relayInfo.TokenKey, s.tokenConsumed); err != nil {
			// 资金来源退款已经幂等落库；保留 tokenConsumed 以便再次调用时只重试令牌退款。
			s.preConsumedQuota = 0
			s.syncRelayInfo()
			return fmt.Errorf("refund token quota: %w", err)
		}
	}
	s.tokenConsumed = 0
	s.preConsumedQuota = 0
	s.refunded = true
	s.syncRelayInfo()
	return nil
}

// NeedsRefund 返回是否存在需要退还的预扣状态。
func (s *BillingSession) NeedsRefund() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.needsRefundLocked()
}

func (s *BillingSession) needsRefundLocked() bool {
	if s.settled || s.refunded || s.settlementDelta != 0 || s.relayInfo.RealtimeCommitUnknown {
		return false
	}
	if s.tokenConsumed > 0 {
		return true
	}
	return s.funding.CurrentConsumed() > 0
}

// GetPreConsumedQuota 返回实际预扣的额度。
func (s *BillingSession) GetPreConsumedQuota() int {
	return s.preConsumedQuota + s.relayInfo.RealtimeChargedQuota
}

func (s *BillingSession) Reserve(targetQuota int) error {
	return s.reserve(targetQuota, false)
}

// ReserveBeforeSubmit 在发起上游请求前补扣，钱包余额必须覆盖差额。
func (s *BillingSession) ReserveBeforeSubmit(targetQuota int) error {
	return s.reserve(targetQuota, true)
}

func (s *BillingSession) reserve(targetQuota int, requireAvailableQuota bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.relayInfo != nil {
		_, imageRequest := s.relayInfo.Request.(*dto.ImageRequest)
		requireAvailableQuota = requireAvailableQuota || imageRequest || s.relayInfo.ImageRequestCount > 0
	}
	if s.settled || s.refunded || s.settlementDelta != 0 || s.trusted && !requireAvailableQuota || targetQuota <= s.preConsumedQuota {
		return nil
	}

	if requireAvailableQuota {
		funding := s.funding
		if bonus, ok := funding.(*CheckinBonusFunding); ok {
			funding = bonus.base
		}
		if wallet, ok := funding.(*WalletFunding); ok {
			wallet.requireSufficientReserve = true
		}
	}
	delta := targetQuota - s.preConsumedQuota
	if delta <= 0 {
		return nil
	}

	// 与首次预扣保持相同顺序：先扣令牌，再把令牌额度写入资金账本。
	// 这样进程若在资金预留后退出，孤儿账本只会退还已实际扣减的令牌。
	if err := s.reserveToken(delta); err != nil {
		return err
	}
	if err := s.reserveFunding(delta); err != nil {
		if !s.relayInfo.IsPlayground {
			if rollbackErr := model.IncreaseTokenQuota(s.relayInfo.TokenId, s.relayInfo.TokenKey, delta); rollbackErr != nil {
				common.SysLog(fmt.Sprintf("error rolling back token quota after funding reserve failed (userId=%d, tokenId=%d, amount=%d): %s",
					s.relayInfo.UserId, s.relayInfo.TokenId, delta, rollbackErr.Error()))
			}
		}
		return err
	}

	s.preConsumedQuota += delta
	s.tokenConsumed += delta
	if requireAvailableQuota {
		s.trusted = false
	}
	s.syncRelayInfo()
	return nil
}

// ---------------------------------------------------------------------------
// PreConsume — 统一预扣费入口（含信任额度旁路）
// ---------------------------------------------------------------------------

// preConsume 执行预扣费：信任检查 -> 令牌预扣 -> 资金来源预扣。
// 任一步骤失败时原子回滚已完成的步骤。
func (s *BillingSession) preConsume(c *gin.Context, quota int) *types.NewAPIError {
	effectiveQuota := quota

	// ---- 信任额度旁路 ----
	if s.shouldTrust(c) {
		s.trusted = true
		effectiveQuota = 0
		logger.LogInfo(c, common.LogText("user %d has enough quota, trusted without pre-consume (funding=%s)", s.relayInfo.UserId, s.funding.Source()))
	} else if effectiveQuota > 0 {
		logger.LogInfo(c, common.LogText("user %d needs pre-consume %s (funding=%s)", s.relayInfo.UserId, logger.FormatQuota(effectiveQuota), s.funding.Source()))
	}

	// ---- 1) 预扣令牌额度 ----
	if effectiveQuota > 0 {
		if err := PreConsumeTokenQuota(s.relayInfo, effectiveQuota); err != nil {
			return types.NewErrorWithStatusCode(err, types.ErrorCodePreConsumeTokenQuotaFailed, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		s.tokenConsumed = effectiveQuota
	}

	// ---- 2) 预扣资金来源 ----
	if err := s.funding.PreConsume(effectiveQuota); err != nil {
		// 预扣费失败，回滚令牌额度
		if s.tokenConsumed > 0 && !s.relayInfo.IsPlayground {
			if rollbackErr := model.IncreaseTokenQuota(s.relayInfo.TokenId, s.relayInfo.TokenKey, s.tokenConsumed); rollbackErr != nil {
				common.SysLog(common.LogText("error rolling back token quota (userId=%d, tokenId=%d, amount=%d, fundingErr=%s): %s",
					s.relayInfo.UserId, s.relayInfo.TokenId, s.tokenConsumed, err.Error(), rollbackErr.Error()))
			}
			s.tokenConsumed = 0
		}
		// TODO: model 层应定义哨兵错误（如 ErrNoActiveSubscription），用 errors.Is 替代字符串匹配
		if errors.Is(err, ErrInsufficientWalletQuota) {
			userQuota, quotaErr := model.GetUserQuota(s.relayInfo.UserId, false)
			if quotaErr != nil {
				userQuota = 0
			}
			return types.NewErrorWithStatusCode(
				errors.New(i18n.T(c, i18n.MsgQuotaUserInsufficient, map[string]any{"Remaining": logger.FormatQuota(userQuota)})),
				types.ErrorCodeInsufficientUserQuota, http.StatusForbidden,
				types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		errMsg := err.Error()
		if strings.Contains(errMsg, "no active subscription") || strings.Contains(errMsg, "subscription quota insufficient") {
			return types.NewErrorWithStatusCode(errors.New(i18n.T(c, i18n.MsgQuotaSubscriptionInsufficient, map[string]any{"Error": errMsg})), types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
	}

	s.preConsumedQuota = effectiveQuota

	// ---- 同步 RelayInfo 兼容字段 ----
	s.syncRelayInfo()

	return nil
}

func (s *BillingSession) reserveFunding(delta int) error {
	if err := s.funding.Reserve(delta); err != nil {
		if s.funding.Source() == BillingSourceSubscription || errors.Is(err, ErrInsufficientWalletQuota) || strings.Contains(err.Error(), "insufficient user quota") {
			return types.NewErrorWithStatusCode(
				errors.New(i18n.Translate(s.lang, i18n.MsgQuotaSubscriptionInsufficient, map[string]any{"Error": err.Error()})),
				types.ErrorCodeInsufficientUserQuota,
				http.StatusForbidden,
				types.ErrOptionWithSkipRetry(),
				types.ErrOptionWithNoRecordErrorLog(),
			)
		}
		return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
	}
	return nil
}

func (s *BillingSession) rollbackFundingReserve(delta int) {
	if err := s.funding.RollbackReserve(delta); err != nil {
		common.SysLog("error rolling back funding reserve: " + err.Error())
	}
}

func (s *BillingSession) reserveToken(delta int) error {
	if delta <= 0 || s.relayInfo.IsPlayground {
		return nil
	}
	if err := PreConsumeTokenQuota(s.relayInfo, delta); err != nil {
		return types.NewErrorWithStatusCode(err, types.ErrorCodePreConsumeTokenQuotaFailed, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
	}
	return nil
}

// shouldTrust 统一信任额度检查，适用于钱包和订阅。
func (s *BillingSession) shouldTrust(c *gin.Context) bool {
	// 异步任务（ForcePreConsume=true）必须预扣全额，不允许信任旁路
	if s.relayInfo.ForcePreConsume {
		return false
	}

	trustQuota := operation_setting.GetQuotaSetting().TrustQuotaUSD * common.QuotaPerUnit
	if trustQuota <= 0 || math.IsNaN(trustQuota) || math.IsInf(trustQuota, 0) {
		return false
	}

	// 检查令牌是否充足
	tokenTrusted := s.relayInfo.TokenUnlimited
	if !tokenTrusted {
		tokenQuota := c.GetInt("token_quota")
		tokenTrusted = float64(tokenQuota) > trustQuota
	}
	if !tokenTrusted {
		return false
	}

	switch s.funding.Source() {
	case BillingSourceWallet:
		return float64(s.relayInfo.UserQuota) > trustQuota
	case BillingSourceSubscription:
		// 订阅不能启用信任旁路。原因：
		// 1. PreConsumeUserSubscription 要求 amount>0 来创建预扣记录并锁定订阅
		// 2. 若信任旁路将 effectiveQuota 设为 0，会导致订阅预扣记录缺失
		return false
	default:
		return false
	}
}

// syncRelayInfo 将 BillingSession 的状态同步到 RelayInfo 的兼容字段上。
func (s *BillingSession) syncRelayInfo() {
	info := s.relayInfo
	info.FinalPreConsumedQuota = s.GetPreConsumedQuota()
	info.BillingSource = s.funding.Source()
	baseFunding := s.funding
	if bonusFunding, ok := s.funding.(*CheckinBonusFunding); ok {
		info.CheckinBonusRequestId = bonusFunding.requestId
		info.CheckinBonusPreConsumed = bonusFunding.bonusPreConsumed
		info.CheckinBonusConsumed = bonusFunding.bonusConsumed
		info.OriginalFundingConsumed = bonusFunding.baseConsumed
		baseFunding = bonusFunding.base
	} else {
		info.CheckinBonusRequestId = ""
		info.CheckinBonusPreConsumed = 0
		info.CheckinBonusConsumed = 0
		info.OriginalFundingConsumed = s.funding.CurrentConsumed()
	}

	// Realtime responses charged outside the initial reservation are already
	// paid. Include them in the audit split without charging them again.
	info.OriginalFundingConsumed += info.RealtimeChargedQuota
	if sub, ok := baseFunding.(*SubscriptionFunding); ok {
		info.SubscriptionId = sub.subscriptionId
		info.SubscriptionPreConsumed = sub.preConsumed + sub.reserved
		info.SubscriptionPostDelta = sub.postDelta + int64(info.RealtimeChargedQuota)
		info.SubscriptionAmountTotal = sub.AmountTotal
		info.SubscriptionAmountUsedAfterPreConsume = sub.AmountUsedAfter + sub.reserved
		info.SubscriptionPlanId = sub.PlanId
		info.SubscriptionPlanTitle = sub.PlanTitle
	} else {
		info.SubscriptionId = 0
		info.SubscriptionPreConsumed = 0
	}
}

// ---------------------------------------------------------------------------
// NewBillingSession 工厂 — 根据计费偏好创建会话并处理回退
// ---------------------------------------------------------------------------

// NewBillingSession 根据用户计费偏好创建 BillingSession，处理 subscription_first / wallet_first 的回退。
func NewBillingSession(c *gin.Context, relayInfo *relaycommon.RelayInfo, preConsumedQuota int) (*BillingSession, *types.NewAPIError) {
	if relayInfo == nil {
		return nil, types.NewError(fmt.Errorf("relayInfo is nil"), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}

	_, isImageRequest := relayInfo.Request.(*dto.ImageRequest)
	if relayInfo.RequestId == "" {
		relayInfo.RequestId = common.NewRequestId()
	}
	pref := common.NormalizeBillingPreference(relayInfo.UserSetting.BillingPreference)
	withCheckinBonus := func(base FundingSource) FundingSource {
		tokenId := relayInfo.TokenId
		if relayInfo.IsPlayground {
			tokenId = 0
		}
		return &CheckinBonusFunding{
			requestId: relayInfo.RequestId,
			userId:    relayInfo.UserId,
			tokenId:   tokenId,
			base:      base,
		}
	}

	// 钱包路径需要先检查用户额度
	tryWallet := func() (*BillingSession, *types.NewAPIError) {
		userQuota, err := model.GetUserQuota(relayInfo.UserId, false)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
		}
		bonusAmount, err := model.GetActiveCheckinBonusAmount(relayInfo.UserId, time.Now())
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
		}
		if userQuota <= 0 && bonusAmount <= 0 {
			return nil, types.NewErrorWithStatusCode(
				errors.New(i18n.T(c, i18n.MsgQuotaUserInsufficient, map[string]any{"Remaining": logger.FormatQuota(userQuota)})),
				types.ErrorCodeInsufficientUserQuota, http.StatusForbidden,
				types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		if userQuota+bonusAmount-preConsumedQuota < 0 {
			return nil, types.NewErrorWithStatusCode(
				errors.New(i18n.T(c, i18n.MsgQuotaPreConsumeInsufficient, map[string]any{"Remaining": logger.FormatQuota(userQuota), "Required": logger.FormatQuota(preConsumedQuota)})),
				types.ErrorCodeInsufficientUserQuota, http.StatusForbidden,
				types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		relayInfo.UserQuota = userQuota

		session := &BillingSession{
			relayInfo: relayInfo,
			funding:   withCheckinBonus(&WalletFunding{userId: relayInfo.UserId, requireSufficientReserve: relayInfo.ImageRequestCount > 0 || isImageRequest}),
			lang:      i18n.StatedLang(c),
		}
		if apiErr := session.preConsume(c, preConsumedQuota); apiErr != nil {
			return nil, apiErr
		}
		return session, nil
	}

	trySubscription := func() (*BillingSession, *types.NewAPIError) {
		subConsume := int64(preConsumedQuota)
		if subConsume <= 0 {
			subConsume = 1
		}
		session := &BillingSession{
			relayInfo: relayInfo,
			lang:      i18n.StatedLang(c),
			funding: withCheckinBonus(&SubscriptionFunding{
				requestId: relayInfo.RequestId,
				userId:    relayInfo.UserId,
				modelName: relayInfo.GetBillingModelName(),
			}),
		}
		// 免费/零预估路径仍保留原有最小 1 额度语义。
		if apiErr := session.preConsume(c, int(subConsume)); apiErr != nil {
			return nil, apiErr
		}
		return session, nil
	}

	switch pref {
	case "subscription_only":
		return trySubscription()
	case "wallet_only":
		return tryWallet()
	case "wallet_first":
		session, err := tryWallet()
		if err != nil {
			if err.GetErrorCode() == types.ErrorCodeInsufficientUserQuota {
				return trySubscription()
			}
			return nil, err
		}
		return session, nil
	case "subscription_first":
		fallthrough
	default:
		hasSub, subCheckErr := model.HasActiveUserSubscription(relayInfo.UserId)
		if subCheckErr != nil {
			return nil, types.NewError(subCheckErr, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
		}
		if !hasSub {
			return tryWallet()
		}
		session, apiErr := trySubscription()
		if apiErr != nil {
			if apiErr.GetErrorCode() == types.ErrorCodeInsufficientUserQuota {
				// 仅当用户的活跃订阅允许钱包回退时才回退到钱包，否则返回订阅额度不足错误
				allowOverflow, overflowErr := model.UserActiveSubscriptionsAllowWalletOverflow(relayInfo.UserId)
				if overflowErr != nil {
					return nil, types.NewError(overflowErr, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
				}
				if allowOverflow {
					return tryWallet()
				}
				return nil, apiErr
			}
			return nil, apiErr
		}
		return session, nil
	}
}

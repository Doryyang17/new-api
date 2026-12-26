package service

import (
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

// ---------------------------------------------------------------------------
// FundingSource — 资金来源接口（钱包 or 订阅）
// ---------------------------------------------------------------------------

// FundingSource 抽象了预扣费的资金来源。
type FundingSource interface {
	// Source 返回资金来源标识："wallet" 或 "subscription"
	Source() string
	// PreConsume 从该资金来源预扣 amount 额度
	PreConsume(amount int) error
	// Settle 在同一事务内调整资金来源和令牌（正数补扣，负数退还）
	Settle(delta int, token *model.SettlementToken) error
	// Refund 退还所有预扣费
	Refund() error
	// Reserve 为流式/异步请求追加预扣。
	Reserve(amount int) error
	// RollbackReserve 回滚最近一次追加预扣。
	RollbackReserve(amount int) error
	// CurrentConsumed 返回该来源当前承担的额度。
	CurrentConsumed() int
}

// ---------------------------------------------------------------------------
// WalletFunding — 钱包资金来源实现
// ---------------------------------------------------------------------------

// ErrInsufficientWalletQuota 钱包原子预扣失败（余额不足），未发生任何扣减。
// BillingSession 据此映射为 ErrorCodeInsufficientUserQuota，
// 使 wallet_first 等计费偏好可以回退到订阅。
var ErrInsufficientWalletQuota = errors.New("wallet quota insufficient")

type WalletFunding struct {
	requireSufficientReserve bool
	userId                   int
	consumed                 int // 实际预扣的用户额度
}

func (w *WalletFunding) Source() string { return BillingSourceWallet }

func (w *WalletFunding) PreConsume(amount int) error {
	if amount <= 0 {
		return nil
	}
	reserved, err := model.TryReserveUserQuota(w.userId, amount)
	if err != nil {
		return err
	}
	if !reserved {
		return ErrInsufficientWalletQuota
	}
	// 发送前补扣会再次预扣，累加后退款才能退回全部预扣。
	w.consumed += amount
	return nil
}

func (w *WalletFunding) Settle(delta int, token *model.SettlementToken) error {
	if err := model.SettleWalletQuota(w.userId, delta, token); err != nil {
		return err
	}
	w.consumed += delta
	return nil
}

func (w *WalletFunding) Refund() error {
	if w.consumed <= 0 {
		return nil
	}
	// IncreaseUserQuota 是 quota += N 的非幂等操作，不能重试，否则会多退额度。
	// 订阅的 RefundSubscriptionPreConsume 有 requestId 幂等保护所以可以重试。
	if err := model.IncreaseUserQuota(w.userId, w.consumed, false); err != nil {
		return err
	}
	w.consumed = 0
	return nil
}

func (w *WalletFunding) Reserve(amount int) error {
	if w.requireSufficientReserve {
		return w.PreConsume(amount)
	}
	if amount <= 0 {
		return nil
	}
	// 与结算补扣保持一致：追加预扣必须完整入账，余额不足时允许形成欠费，
	// 以保证日志额度和钱包变动可对账。DecreaseUserQuota 仅在数据库错误时失败。
	if err := model.DecreaseUserQuota(w.userId, amount, false); err != nil {
		return err
	}
	w.consumed += amount
	return nil
}

func (w *WalletFunding) RollbackReserve(amount int) error {
	if amount <= 0 {
		return nil
	}
	if amount > w.consumed {
		return fmt.Errorf("wallet reserve rollback exceeds consumed amount")
	}
	if err := model.IncreaseUserQuota(w.userId, amount, false); err != nil {
		return err
	}
	w.consumed -= amount
	return nil
}

func (w *WalletFunding) CurrentConsumed() int { return w.consumed }

// ---------------------------------------------------------------------------
// SubscriptionFunding — 订阅资金来源实现
// ---------------------------------------------------------------------------

type SubscriptionFunding struct {
	requestId      string
	userId         int
	modelName      string
	subscriptionId int
	preConsumed    int64
	reserved       int64
	postDelta      int64
	reserveInitial int64
	// 以下字段在 PreConsume 成功后填充，供 RelayInfo 同步使用
	AmountTotal     int64
	AmountUsedAfter int64
	PlanId          int
	PlanTitle       string
}

func (s *SubscriptionFunding) Source() string { return BillingSourceSubscription }

func (s *SubscriptionFunding) PreConsume(amount int) error {
	if amount <= 0 {
		return nil
	}
	res, err := model.PreConsumeUserSubscription(s.requestId, s.userId, s.modelName, 0, int64(amount))
	if err != nil {
		return err
	}
	return s.applyPreConsumeResult(res)
}

func (s *SubscriptionFunding) applyPreConsumeResult(res *model.SubscriptionPreConsumeResult) error {
	if res == nil {
		return errors.New("subscription pre-consume result is nil")
	}
	s.subscriptionId = res.UserSubscriptionId
	s.preConsumed = res.PreConsumed
	s.AmountTotal = res.AmountTotal
	s.AmountUsedAfter = res.AmountUsedAfter
	// 获取订阅计划信息
	if planInfo, err := model.GetSubscriptionPlanInfoByUserSubscriptionId(res.UserSubscriptionId); err == nil && planInfo != nil {
		s.PlanId = planInfo.PlanId
		s.PlanTitle = planInfo.PlanTitle
	}
	return nil
}

func (s *SubscriptionFunding) Settle(delta int, token *model.SettlementToken) error {
	if delta == 0 {
		return nil
	}
	applied, err := model.SettleSubscriptionQuota(s.subscriptionId, int64(delta), token)
	if err != nil {
		return err
	}
	s.postDelta += applied
	return nil
}

func (s *SubscriptionFunding) Refund() error {
	if s.preConsumed <= 0 && s.reserved <= 0 {
		return nil
	}
	if s.preConsumed > 0 {
		if err := refundWithRetry(func() error {
			return model.RefundSubscriptionPreConsume(s.requestId)
		}); err != nil {
			return err
		}
	}
	if s.reserved > 0 {
		if err := model.PostConsumeUserSubscriptionDelta(s.subscriptionId, -s.reserved); err != nil {
			return err
		}
	}
	s.preConsumed = 0
	s.reserved = 0
	s.reserveInitial = 0
	return nil
}

func (s *SubscriptionFunding) Reserve(amount int) error {
	if amount <= 0 {
		return nil
	}
	if s.subscriptionId == 0 {
		if err := s.PreConsume(amount); err != nil {
			return err
		}
		s.reserveInitial += int64(amount)
		return nil
	}
	if err := model.PostConsumeUserSubscriptionDelta(s.subscriptionId, int64(amount)); err != nil {
		return err
	}
	s.reserved += int64(amount)
	return nil
}

func (s *SubscriptionFunding) RollbackReserve(amount int) error {
	if amount <= 0 {
		return nil
	}
	amount64 := int64(amount)
	if s.reserveInitial >= amount64 && s.preConsumed == s.reserveInitial && s.reserved == 0 {
		if err := model.RefundSubscriptionPreConsume(s.requestId); err != nil {
			return err
		}
		s.subscriptionId = 0
		s.preConsumed = 0
		s.reserveInitial = 0
		return nil
	}
	if amount64 > s.reserved {
		return fmt.Errorf("subscription reserve rollback exceeds reserved amount")
	}
	if err := model.PostConsumeUserSubscriptionDelta(s.subscriptionId, -amount64); err != nil {
		return err
	}
	s.reserved -= amount64
	return nil
}

func (s *SubscriptionFunding) CurrentConsumed() int {
	return int(s.preConsumed + s.reserved + s.postDelta)
}

// CheckinBonusFunding composes the independent check-in bonus in front of an
// existing wallet/subscription source without changing that source's rules.
type CheckinBonusFunding struct {
	requestId string
	userId    int
	tokenId   int
	base      FundingSource

	bonusPreConsumed int
	bonusConsumed    int
	baseConsumed     int

	lastReserveBonus               int
	lastReserveBase                int
	combinedTracked                bool
	baseOnlyLocked                 bool
	lastReserveInitialSubscription bool
	tokenHandled                   bool
}

func (f *CheckinBonusFunding) Source() string { return f.base.Source() }

func (f *CheckinBonusFunding) PreConsume(amount int) error {
	if wallet, ok := f.base.(*WalletFunding); ok {
		bonus, baseAmount, tracked, err := model.ReserveCheckinBonusWallet(
			f.userId,
			f.requestId,
			amount,
			time.Now(),
			common.NodeName,
			common.StartTime,
			checkinBonusProcessId,
			f.tokenId,
			true,
		)
		if err != nil {
			return err
		}
		if !tracked {
			if err := wallet.PreConsume(baseAmount); err != nil {
				return err
			}
			f.baseOnlyLocked = amount > 0
		} else {
			wallet.consumed += baseAmount
			f.combinedTracked = true
		}
		f.bonusPreConsumed = bonus
		f.bonusConsumed = bonus
		f.baseConsumed = baseAmount
		return nil
	}
	if subscription, ok := f.base.(*SubscriptionFunding); ok {
		bonus, baseAmount, tracked, result, err := model.ReserveCheckinBonusSubscription(
			f.userId,
			f.requestId,
			subscription.modelName,
			amount,
			time.Now(),
			common.NodeName,
			common.StartTime,
			checkinBonusProcessId,
			f.tokenId,
		)
		if err != nil {
			return err
		}
		if !tracked {
			if err := subscription.PreConsume(baseAmount); err != nil {
				return err
			}
			f.baseOnlyLocked = amount > 0
		} else {
			f.combinedTracked = true
			if result != nil {
				if err := subscription.applyPreConsumeResult(result); err != nil {
					return err
				}
			}
		}
		f.bonusPreConsumed = bonus
		f.bonusConsumed = bonus
		f.baseConsumed = baseAmount
		return nil
	}

	bonus, err := model.ReserveCheckinBonus(f.userId, f.requestId, amount, time.Now())
	if err != nil {
		return err
	}
	baseAmount := amount - bonus
	if err := f.base.PreConsume(baseAmount); err != nil {
		if rollbackErr := model.ReleaseCheckinBonusReservation(f.requestId, bonus, time.Now()); rollbackErr != nil {
			return fmt.Errorf("%w; check-in bonus rollback failed: %v", err, rollbackErr)
		}
		return err
	}
	if bonus == 0 && amount > 0 {
		f.baseOnlyLocked = true
	}
	f.bonusPreConsumed = bonus
	f.bonusConsumed = bonus
	f.baseConsumed = baseAmount
	return nil
}

func (f *CheckinBonusFunding) Reserve(amount int) error {
	if amount <= 0 {
		return nil
	}
	// A request whose first positive pre-consume found no bonus has already
	// charged its original source outside the combined ledger. Switching that
	// request to a newly-created bonus later would leave the earlier reservation
	// absent from the ledger and make final settlement charge it again.
	if f.baseOnlyLocked {
		if err := f.base.Reserve(amount); err != nil {
			return err
		}
		f.baseConsumed += amount
		f.lastReserveBonus = 0
		f.lastReserveBase = amount
		f.lastReserveInitialSubscription = false
		return nil
	}
	if wallet, ok := f.base.(*WalletFunding); ok {
		bonus, baseAmount, tracked, err := model.ReserveCheckinBonusWallet(
			f.userId,
			f.requestId,
			amount,
			time.Now(),
			common.NodeName,
			common.StartTime,
			checkinBonusProcessId,
			f.tokenId,
			true,
		)
		if err != nil {
			return err
		}
		if !tracked {
			if f.combinedTracked {
				return errors.New("tracked check-in bonus wallet reservation disappeared")
			}
			if err := wallet.Reserve(baseAmount); err != nil {
				return err
			}
			f.baseOnlyLocked = true
		} else {
			wallet.consumed += baseAmount
			f.combinedTracked = true
		}
		f.bonusPreConsumed += bonus
		f.bonusConsumed += bonus
		f.baseConsumed += baseAmount
		f.lastReserveBonus = bonus
		f.lastReserveBase = baseAmount
		return nil
	}
	if subscription, ok := f.base.(*SubscriptionFunding); ok {
		wasInitialized := subscription.subscriptionId > 0
		bonus, baseAmount, tracked, result, err := model.ReserveCheckinBonusSubscription(
			f.userId,
			f.requestId,
			subscription.modelName,
			amount,
			time.Now(),
			common.NodeName,
			common.StartTime,
			checkinBonusProcessId,
			f.tokenId,
		)
		if err != nil {
			return err
		}
		if !tracked {
			if f.combinedTracked {
				return errors.New("tracked check-in bonus subscription reservation disappeared")
			}
			if err := subscription.Reserve(baseAmount); err != nil {
				return err
			}
			f.baseOnlyLocked = true
		} else {
			f.combinedTracked = true
			if result != nil && !wasInitialized {
				if err := subscription.applyPreConsumeResult(result); err != nil {
					return err
				}
				f.lastReserveInitialSubscription = true
			} else if baseAmount > 0 {
				subscription.reserved += int64(baseAmount)
			}
		}
		f.bonusPreConsumed += bonus
		f.bonusConsumed += bonus
		f.baseConsumed += baseAmount
		f.lastReserveBonus = bonus
		f.lastReserveBase = baseAmount
		return nil
	}

	bonus, err := model.ReserveCheckinBonus(f.userId, f.requestId, amount, time.Now())
	if err != nil {
		return err
	}
	baseAmount := amount - bonus
	if err := f.base.Reserve(baseAmount); err != nil {
		if rollbackErr := model.ReleaseCheckinBonusReservation(f.requestId, bonus, time.Now()); rollbackErr != nil {
			return fmt.Errorf("%w; check-in bonus rollback failed: %v", err, rollbackErr)
		}
		return err
	}
	f.bonusPreConsumed += bonus
	f.bonusConsumed += bonus
	f.baseConsumed += baseAmount
	f.lastReserveBonus = bonus
	f.lastReserveBase = baseAmount
	return nil
}

func (f *CheckinBonusFunding) RollbackReserve(amount int) error {
	if amount <= 0 {
		return nil
	}
	if f.lastReserveBonus+f.lastReserveBase != amount {
		return fmt.Errorf("check-in bonus reserve rollback does not match latest reserve")
	}
	if f.combinedTracked {
		if err := model.ReleaseCheckinBonusFundingReservation(
			f.requestId,
			f.lastReserveBonus,
			f.lastReserveBase,
			time.Now(),
		); err != nil {
			return err
		}
		switch base := f.base.(type) {
		case *WalletFunding:
			base.consumed -= f.lastReserveBase
		case *SubscriptionFunding:
			if f.lastReserveInitialSubscription {
				base.preConsumed = 0
				base.AmountUsedAfter -= int64(f.lastReserveBase)
				if base.AmountUsedAfter < 0 {
					base.AmountUsedAfter = 0
				}
			} else {
				base.reserved -= int64(f.lastReserveBase)
			}
		}
		f.bonusPreConsumed -= f.lastReserveBonus
		f.bonusConsumed -= f.lastReserveBonus
		f.baseConsumed -= f.lastReserveBase
		f.lastReserveBonus = 0
		f.lastReserveBase = 0
		f.lastReserveInitialSubscription = false
		return nil
	}
	var baseErr error
	if f.lastReserveBase > 0 {
		baseErr = f.base.RollbackReserve(f.lastReserveBase)
	}
	bonusErr := model.ReleaseCheckinBonusReservation(f.requestId, f.lastReserveBonus, time.Now())
	if baseErr != nil || bonusErr != nil {
		return fmt.Errorf("funding reserve rollback failed: base=%v bonus=%v", baseErr, bonusErr)
	}
	f.bonusPreConsumed -= f.lastReserveBonus
	f.bonusConsumed -= f.lastReserveBonus
	f.baseConsumed -= f.lastReserveBase
	f.lastReserveBonus = 0
	f.lastReserveBase = 0
	return nil
}

func (f *CheckinBonusFunding) Settle(delta int, token *model.SettlementToken) error {
	if f.combinedTracked {
		// Even an exact reservation must transition the bonus ledger to settled.
		result, err := model.SettleReservedCheckinBonus(f.requestId, delta, token, time.Now())
		if err != nil {
			return err
		}
		f.bonusConsumed = result.BonusConsumed
		f.baseConsumed = result.OriginalConsumed
		switch base := f.base.(type) {
		case *WalletFunding:
			base.consumed = f.baseConsumed
		case *SubscriptionFunding:
			if result.Subscription != nil {
				if err := base.applyPreConsumeResult(result.Subscription); err != nil {
					return err
				}
			}
			base.postDelta = int64(f.baseConsumed) - base.preConsumed - base.reserved
		}
		return nil
	}
	if delta == 0 {
		return nil
	}
	if !f.baseOnlyLocked && delta > 0 {
		if wallet, ok := f.base.(*WalletFunding); ok {
			bonus, baseDelta, tracked, err := model.SettleCheckinBonusWalletCharge(f.userId, f.requestId, delta, time.Now(), common.NodeName, common.StartTime, checkinBonusProcessId, token)
			if err != nil {
				return err
			}
			if tracked {
				f.combinedTracked = true
				f.bonusConsumed = bonus
				f.baseConsumed = baseDelta
				wallet.consumed = baseDelta
				return nil
			}
		}
	}
	if err := f.base.Settle(delta, token); err != nil {
		return err
	}
	f.baseConsumed = f.base.CurrentConsumed()
	return nil
}

func (f *CheckinBonusFunding) Refund() error {
	if f.combinedTracked {
		_, _, _, tokenHandled, handled, err := model.RefundCheckinBonusFundingUsage(f.requestId, time.Now())
		if err != nil {
			return err
		}
		if !handled {
			return errors.New("tracked check-in bonus funding refund is missing")
		}
		switch base := f.base.(type) {
		case *WalletFunding:
			base.consumed = 0
		case *SubscriptionFunding:
			base.preConsumed = 0
			base.reserved = 0
			base.postDelta = 0
			base.reserveInitial = 0
		}
		f.baseConsumed = 0
		f.bonusConsumed = 0
		f.bonusPreConsumed = 0
		f.tokenHandled = tokenHandled
		return nil
	}
	baseErr := f.base.Refund()
	_, bonusErr := model.RefundCheckinBonusUsage(f.requestId, time.Now())
	if baseErr != nil || bonusErr != nil {
		return fmt.Errorf("funding refund failed: base=%v bonus=%v", baseErr, bonusErr)
	}
	f.baseConsumed = 0
	f.bonusConsumed = 0
	return nil
}

func (f *CheckinBonusFunding) CurrentConsumed() int {
	return f.bonusConsumed + f.baseConsumed
}

// refundWithRetry 尝试多次执行退款操作以提高成功率，只能用于基于事务的退款函数！！！！！！
// try to refund with retries, only for refund functions based on transactions!!!
func refundWithRetry(fn func() error) error {
	if fn == nil {
		return nil
	}
	const maxAttempts = 3
	var lastErr error
	for i := range maxAttempts {
		if err := fn(); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if i < maxAttempts-1 {
			time.Sleep(time.Duration(200*(i+1)) * time.Millisecond)
		}
	}
	return lastErr
}

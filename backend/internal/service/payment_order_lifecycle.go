package service

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/paymentauditlog"
	"github.com/Wei-Shaw/sub2api/ent/paymentorder"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/servertiming"
)

// --- Cancel & Expire ---

// Cancel rate limit configuration constants.
const (
	rateLimitUnitDay               = "day"
	rateLimitUnitMinute            = "minute"
	rateLimitUnitHour              = "hour"
	rateLimitModeFixed             = "fixed"
	checkPaidResultAlreadyPaid     = "already_paid"
	checkPaidResultPaidUnfulfilled = "paid_unfulfilled"
	checkPaidResultCancelled       = "cancelled"
	// checkPaidResultQueryFailed means the upstream status is unknown: the
	// order may already be paid, so expiry must not close it yet.
	checkPaidResultQueryFailed = "query_failed"

	pendingPaymentReconcileLimit  = 20
	checkoutPaymentRecoveryWindow = 24 * time.Hour
	checkoutPaymentReconcileLimit = 20

	// paymentExpiryQueryRetryWindow bounds how long the expiry job keeps a
	// timed-out order pending while the upstream status query keeps failing.
	// After it the order expires anyway; a late success webhook still
	// recovers it.
	paymentExpiryQueryRetryWindow = time.Hour
)

type checkPaidOptions struct {
	cancelIfUnpaid bool
	requireClosed  bool
}

func (s *PaymentService) checkCancelRateLimit(ctx context.Context, userID int64, cfg *PaymentConfig) error {
	if !cfg.CancelRateLimitEnabled || cfg.CancelRateLimitMax <= 0 {
		return nil
	}
	windowStart := cancelRateLimitWindowStart(cfg)
	operator := fmt.Sprintf("user:%d", userID)
	count, err := s.entClient.PaymentAuditLog.Query().
		Where(
			paymentauditlog.ActionEQ("ORDER_CANCELLED"),
			paymentauditlog.OperatorEQ(operator),
			paymentauditlog.CreatedAtGTE(windowStart),
		).Count(ctx)
	if err != nil {
		slog.Error("check cancel rate limit failed", "userID", userID, "error", err)
		return nil // fail open
	}
	if count >= cfg.CancelRateLimitMax {
		return infraerrors.TooManyRequests("CANCEL_RATE_LIMITED", "cancel rate limited").
			WithMetadata(map[string]string{
				"max":    strconv.Itoa(cfg.CancelRateLimitMax),
				"window": strconv.Itoa(cfg.CancelRateLimitWindow),
				"unit":   cfg.CancelRateLimitUnit,
			})
	}
	return nil
}

func cancelRateLimitWindowStart(cfg *PaymentConfig) time.Time {
	now := time.Now()
	w := cfg.CancelRateLimitWindow
	if w <= 0 {
		w = 1
	}
	unit := cfg.CancelRateLimitUnit
	if unit == "" {
		unit = rateLimitUnitDay
	}
	if cfg.CancelRateLimitMode == rateLimitModeFixed {
		switch unit {
		case rateLimitUnitMinute:
			t := now.Truncate(time.Minute)
			return t.Add(-time.Duration(w-1) * time.Minute)
		case rateLimitUnitDay:
			y, m, d := now.Date()
			t := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
			return t.AddDate(0, 0, -(w - 1))
		default: // hour
			t := now.Truncate(time.Hour)
			return t.Add(-time.Duration(w-1) * time.Hour)
		}
	}
	// rolling window
	switch unit {
	case rateLimitUnitMinute:
		return now.Add(-time.Duration(w) * time.Minute)
	case rateLimitUnitDay:
		return now.AddDate(0, 0, -w)
	default: // hour
		return now.Add(-time.Duration(w) * time.Hour)
	}
}

func (s *PaymentService) CancelOrder(ctx context.Context, orderID, userID int64) (string, error) {
	o, err := s.entClient.PaymentOrder.Get(ctx, orderID)
	if err != nil {
		return "", infraerrors.NotFound("NOT_FOUND", "order not found")
	}
	if o.UserID != userID {
		return "", infraerrors.Forbidden("FORBIDDEN", "no permission for this order")
	}
	if o.Status != OrderStatusPending {
		return "", infraerrors.BadRequest("INVALID_STATUS", "order cannot be cancelled in current status")
	}
	return s.cancelCore(ctx, o, OrderStatusCancelled, fmt.Sprintf("user:%d", userID), "user cancelled order")
}

func (s *PaymentService) AdminCancelOrder(ctx context.Context, orderID int64) (string, error) {
	o, err := s.entClient.PaymentOrder.Get(ctx, orderID)
	if err != nil {
		return "", infraerrors.NotFound("NOT_FOUND", "order not found")
	}
	if o.Status != OrderStatusPending {
		return "", infraerrors.BadRequest("INVALID_STATUS", "order cannot be cancelled in current status")
	}
	return s.cancelCore(ctx, o, OrderStatusCancelled, "admin", "admin cancelled order")
}

func (s *PaymentService) cancelCore(ctx context.Context, o *dbent.PaymentOrder, fs, op, ad string) (string, error) {
	if o.CheckoutStartedAt != nil && time.Since(*o.CheckoutStartedAt) < checkoutProviderTimeout+5*time.Second {
		// Do not cancel/expire while the one create call may still be in flight.
		return "", infraerrors.Conflict("CHECKOUT_PAYMENT_STARTING", "payment is starting; try again shortly")
	}
	if o.PaymentTradeNo != "" || o.PaymentType != "" {
		result := s.checkPaid(ctx, o)
		switch result {
		case checkPaidResultAlreadyPaid, checkPaidResultPaidUnfulfilled:
			return checkPaidResultAlreadyPaid, nil
		case checkPaidResultQueryFailed:
			if fs == OrderStatusExpired && time.Since(o.ExpiresAt) < paymentExpiryQueryRetryWindow {
				return checkPaidResultQueryFailed, nil
			}
		}
		if o.CheckoutStartedAt != nil && fs == OrderStatusCancelled && result != checkPaidResultCancelled {
			return "", infraerrors.Conflict("CHECKOUT_CANCEL_UNCONFIRMED", "the payment provider has not confirmed cancellation")
		}
	}
	c, err := s.entClient.PaymentOrder.Update().Where(paymentorder.IDEQ(o.ID), paymentorder.StatusEQ(OrderStatusPending)).SetStatus(fs).Save(ctx)
	if err != nil {
		return "", fmt.Errorf("update order status: %w", err)
	}
	if c > 0 {
		auditAction := "ORDER_CANCELLED"
		if fs == OrderStatusExpired {
			auditAction = "ORDER_EXPIRED"
		}
		s.writeAuditLog(ctx, o.ID, auditAction, op, map[string]any{"detail": ad})
	}
	return checkPaidResultCancelled, nil
}

func (s *PaymentService) checkPaid(ctx context.Context, o *dbent.PaymentOrder) string {
	return s.checkPaidWithOptions(ctx, o, checkPaidOptions{cancelIfUnpaid: true})
}

func (s *PaymentService) reconcilePaid(ctx context.Context, o *dbent.PaymentOrder) string {
	return s.checkPaidWithOptions(ctx, o, checkPaidOptions{})
}

func (s *PaymentService) checkPaidWithOptions(ctx context.Context, o *dbent.PaymentOrder, opts checkPaidOptions) string {
	prov, err := s.getOrderProvider(ctx, o)
	if err != nil {
		return ""
	}
	queryRef := paymentOrderQueryReference(o, prov)
	if queryRef == "" {
		return ""
	}
	finishProviderCall := servertiming.ObserveDependency(ctx, "payment")
	resp, err := prov.QueryOrder(ctx, queryRef)
	finishProviderCall()
	if err != nil {
		slog.Warn("query upstream failed", "orderID", o.ID, "error", err)
		return checkPaidResultQueryFailed
	}
	if resp == nil {
		return ""
	}
	if resp.Status == payment.ProviderStatusPaid {
		if !isValidProviderAmount(resp.Amount) {
			s.writeAuditLog(ctx, o.ID, "PAYMENT_INVALID_AMOUNT", prov.ProviderKey(), map[string]any{
				"expected": o.PayAmount,
				"paid":     resp.Amount,
				"tradeNo":  resp.TradeNo,
				"queryRef": queryRef,
			})
			slog.Warn("query upstream returned invalid paid amount", "orderID", o.ID, "queryRef", queryRef, "paid", resp.Amount)
			retriedResp, retryOK := requeryPaidOrderOnce(ctx, prov, queryRef)
			if !retryOK {
				return ""
			}
			resp = retriedResp
		}
		notificationTradeNo := o.PaymentTradeNo
		if upstreamTradeNo := strings.TrimSpace(resp.TradeNo); paymentOrderShouldPersistUpstreamTradeNo(queryRef, upstreamTradeNo, notificationTradeNo) {
			// For checkout, the payment transition stores the trade number. A
			// reconciliation query must not overwrite a callback that already won.
			if o.CheckoutStartedAt == nil {
				if _, updateErr := s.entClient.PaymentOrder.Update().
					Where(paymentorder.IDEQ(o.ID)).SetPaymentTradeNo(upstreamTradeNo).Save(ctx); updateErr != nil {
					slog.Error("persist upstream trade no during checkPaid failed", "orderID", o.ID, "tradeNo", upstreamTradeNo, "error", updateErr)
				} else {
					o.PaymentTradeNo = upstreamTradeNo
				}
			}
			notificationTradeNo = upstreamTradeNo
		}
		if err := s.HandlePaymentNotification(ctx, &payment.PaymentNotification{TradeNo: notificationTradeNo, OrderID: o.OutTradeNo, Amount: resp.Amount, Status: payment.ProviderStatusSuccess, Metadata: resp.Metadata}, prov.ProviderKey()); err != nil {
			slog.Error("fulfillment failed during checkPaid", "orderID", o.ID, "error", err)
			if o.CheckoutStartedAt != nil {
				// An amount/identity mismatch does not establish a paid order.
				// If failure came after toPaid, the persisted paid marker still wins.
				current, loadErr := s.entClient.PaymentOrder.Get(ctx, o.ID)
				if loadErr != nil || current.PaidAt == nil {
					return ""
				}
			}
			// Upstream confirmed payment so callers must not cancel or expire the order,
			// while reconciliation must not count an unfulfilled order as recovered.
			return checkPaidResultPaidUnfulfilled
		}
		return checkPaidResultAlreadyPaid
	}
	if !opts.cancelIfUnpaid {
		return ""
	}
	if opts.requireClosed {
		if resp.Closed {
			return checkPaidResultCancelled
		}
		if resp.Status != payment.ProviderStatusPending {
			return ""
		}
		switch prov.ProviderKey() {
		case payment.TypeAlipay:
			if closer, ok := prov.(interface {
				CloseCheckoutPayment(context.Context, string) error
			}); ok && closer.CloseCheckoutPayment(ctx, queryRef) == nil {
				return checkPaidResultCancelled
			}
		case payment.TypeWxpay:
			if closer, ok := prov.(payment.CancelableProvider); ok && closer.CancelPayment(ctx, queryRef) == nil {
				return checkPaidResultCancelled
			}
		}
		return ""
	}
	if o.CheckoutStartedAt != nil && resp.Status == payment.ProviderStatusFailed {
		return checkPaidResultCancelled
	}
	if cp, ok := prov.(payment.CancelableProvider); ok {
		finishProviderCall := servertiming.ObserveDependency(ctx, "payment")
		err := cp.CancelPayment(ctx, queryRef)
		finishProviderCall()
		if o.CheckoutStartedAt != nil && err == nil {
			return checkPaidResultCancelled
		}
	}
	return ""
}

func requeryPaidOrderOnce(ctx context.Context, prov payment.Provider, queryRef string) (*payment.QueryOrderResponse, bool) {
	if prov == nil || strings.TrimSpace(queryRef) == "" {
		return nil, false
	}
	finishProviderCall := servertiming.ObserveDependency(ctx, "payment")
	resp, err := prov.QueryOrder(ctx, queryRef)
	finishProviderCall()
	if err != nil {
		slog.Warn("query upstream retry failed", "queryRef", queryRef, "error", err)
		return nil, false
	}
	if resp == nil || resp.Status != payment.ProviderStatusPaid || !isValidProviderAmount(resp.Amount) {
		return nil, false
	}
	return resp, true
}

func paymentOrderQueryReference(order *dbent.PaymentOrder, prov payment.Provider) string {
	if order == nil {
		return ""
	}

	providerKey := ""
	if prov != nil {
		providerKey = strings.TrimSpace(prov.ProviderKey())
	}
	if providerKey == "" {
		if snapshot := psOrderProviderSnapshot(order); snapshot != nil {
			providerKey = strings.TrimSpace(snapshot.ProviderKey)
		}
	}
	if providerKey == "" {
		providerKey = strings.TrimSpace(psStringValue(order.ProviderKey))
	}
	if providerKey == "" {
		providerKey = strings.TrimSpace(order.PaymentType)
	}

	switch payment.GetBasePaymentType(providerKey) {
	case payment.TypeAlipay, payment.TypeEasyPay, payment.TypeWxpay:
		return strings.TrimSpace(order.OutTradeNo)
	default:
		if tradeNo := strings.TrimSpace(order.PaymentTradeNo); tradeNo != "" {
			return tradeNo
		}
		if order.CheckoutStartedAt != nil {
			// These providers require their own intent ID. Without it only a
			// verified callback can resolve a charge; don't query a bogus ID.
			return ""
		}
		return strings.TrimSpace(order.OutTradeNo)
	}
}

func paymentOrderShouldPersistUpstreamTradeNo(queryRef, upstreamTradeNo, currentTradeNo string) bool {
	upstreamTradeNo = strings.TrimSpace(upstreamTradeNo)
	if upstreamTradeNo == "" {
		return false
	}
	if strings.EqualFold(upstreamTradeNo, strings.TrimSpace(currentTradeNo)) {
		return false
	}
	if strings.EqualFold(upstreamTradeNo, strings.TrimSpace(queryRef)) {
		return false
	}
	return true
}

// VerifyOrderByOutTradeNo actively queries the upstream provider to check
// if a payment was made, and processes it if so. This handles the case where
// the provider's notify callback was missed (e.g. EasyPay popup mode).
func (s *PaymentService) VerifyOrderByOutTradeNo(ctx context.Context, outTradeNo string, userID int64) (*dbent.PaymentOrder, error) {
	outTradeNo, err := normalizeOrderLookupOutTradeNo(outTradeNo)
	if err != nil {
		return nil, err
	}
	o, err := s.entClient.PaymentOrder.Query().
		Where(paymentorder.OutTradeNo(outTradeNo)).
		Only(ctx)
	if err != nil {
		return nil, infraerrors.NotFound("NOT_FOUND", "order not found")
	}
	if o.UserID != userID {
		return nil, infraerrors.Forbidden("FORBIDDEN", "no permission for this order")
	}
	// Only verify orders that are still pending or recently expired
	if o.Status == OrderStatusPending || o.Status == OrderStatusExpired {
		result := s.reconcilePaid(ctx, o)
		if result == checkPaidResultAlreadyPaid || result == checkPaidResultPaidUnfulfilled {
			// Reload order to get updated status
			o, err = s.entClient.PaymentOrder.Get(ctx, o.ID)
			if err != nil {
				return nil, fmt.Errorf("reload order: %w", err)
			}
		}
	}
	return o, nil
}

// ReconcilePendingPaymentOrders actively checks recent pending Alipay and WeChat
// orders so missed provider notifications do not wait until order expiry to fulfill.
func (s *PaymentService) ReconcilePendingPaymentOrders(ctx context.Context) (int, error) {
	now := time.Now()
	orders, err := s.entClient.PaymentOrder.Query().
		Where(
			paymentorder.StatusEQ(OrderStatusPending),
			paymentorder.ExpiresAtGT(now),
			paymentorder.CheckoutStartedAtIsNil(),
			paymentorder.Or(
				paymentorder.PaymentTypeEQ(payment.TypeWxpay),
				paymentorder.PaymentTypeHasPrefix(payment.TypeWxpay+"_"),
				paymentorder.ProviderKeyEQ(payment.TypeWxpay),
				paymentorder.ProviderKeyHasPrefix(payment.TypeWxpay+"_"),
				paymentorder.PaymentTypeEQ(payment.TypeAlipay),
				paymentorder.PaymentTypeHasPrefix(payment.TypeAlipay+"_"),
				paymentorder.ProviderKeyEQ(payment.TypeAlipay),
				paymentorder.ProviderKeyHasPrefix(payment.TypeAlipay+"_"),
			),
		).
		Order(dbent.Asc(paymentorder.FieldCreatedAt)).
		Limit(pendingPaymentReconcileLimit).
		All(ctx)
	if err != nil {
		return 0, fmt.Errorf("query pending payment orders: %w", err)
	}

	recovered := 0
	for _, order := range orders {
		if s.reconcilePaid(ctx, order) == checkPaidResultAlreadyPaid {
			recovered++
		}
	}
	return recovered, nil
}

func (s *PaymentService) reconcileRecentCheckoutOrders(ctx context.Context) (int, error) {
	// Separate the bounded checkout queue from legacy pending work. Rotate
	// unsuccessful queries to the back so older unpaid attempts cannot starve it.
	now := time.Now()
	recoverable := paymentorder.Or(
		paymentorder.StatusIn(OrderStatusPending, OrderStatusExpired, OrderStatusCancelled),
		paymentorder.And(paymentorder.PaidAtNotNil(), paymentorder.StatusIn(OrderStatusPaid, OrderStatusFailed, OrderStatusRecharging)),
	)
	orders, err := s.entClient.PaymentOrder.Query().Where(
		paymentorder.CheckoutStartedAtGTE(now.Add(-checkoutPaymentRecoveryWindow)),
		paymentorder.CheckoutStartedAtLTE(now.Add(-checkoutProviderTimeout)), recoverable,
	).Order(paymentorder.ByCheckoutReconciledAt(entsql.OrderNullsFirst()), paymentorder.ByID()).
		Limit(checkoutPaymentReconcileLimit).All(ctx)
	if err != nil {
		return 0, fmt.Errorf("query recoverable checkout orders: %w", err)
	}
	recovered := 0
	for _, order := range orders {
		// Do not change updated_at: fulfillment uses it as the lease version.
		rotation := paymentorder.CheckoutReconciledAtIsNil()
		if order.CheckoutReconciledAt != nil {
			rotation = paymentorder.CheckoutReconciledAtEQ(*order.CheckoutReconciledAt)
		}
		count, err := s.entClient.PaymentOrder.Update().Where(paymentorder.IDEQ(order.ID),
			recoverable, rotation, paymentorder.StatusEQ(order.Status), func(selector *entsql.Selector) {
				if selector.Dialect() == dialect.Postgres {
					// SQLite fixtures do not consistently round-trip timestamp text.
					paymentorder.UpdatedAtEQ(order.UpdatedAt)(selector)
				}
			}).SetCheckoutReconciledAt(time.Now().UTC()).
			SetUpdatedAt(order.UpdatedAt).Save(ctx)
		if err != nil {
			return recovered, err
		}
		if count == 0 {
			continue
		}
		checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if order.PaidAt != nil {
			// Recover a crash after recording payment but before fulfillment. The
			// fulfillment lease/idempotency logic also protects concurrent retries.
			if err := s.executeFulfillment(checkCtx, order.ID); err != nil {
				slog.Warn("checkout fulfillment retry failed", "orderID", order.ID, "error", err)
			}
		} else if s.reconcilePaid(checkCtx, order) == checkPaidResultAlreadyPaid {
			// Never close a trade in the checkout sweep; the expiry path owns closing.
			recovered++
		}
		cancel()
	}
	return recovered, nil
}

// VerifyOrderPublic returns the currently persisted public order state without
// triggering any upstream reconciliation. Signed resume-token recovery is the
// only public recovery path allowed to query upstream state.
func (s *PaymentService) VerifyOrderPublic(ctx context.Context, outTradeNo string) (*dbent.PaymentOrder, error) {
	outTradeNo, err := normalizeOrderLookupOutTradeNo(outTradeNo)
	if err != nil {
		return nil, err
	}
	o, err := s.entClient.PaymentOrder.Query().
		Where(paymentorder.OutTradeNo(outTradeNo), paymentorder.CheckoutKeyHashIsNil()).
		Only(ctx)
	if err != nil {
		return nil, infraerrors.NotFound("NOT_FOUND", "order not found")
	}
	return o, nil
}

func normalizeOrderLookupOutTradeNo(raw string) (string, error) {
	outTradeNo := strings.TrimSpace(raw)
	if outTradeNo == "" {
		return "", infraerrors.BadRequest("INVALID_OUT_TRADE_NO", "out_trade_no is required")
	}
	if len(outTradeNo) > 64 {
		return "", infraerrors.BadRequest("INVALID_OUT_TRADE_NO", "out_trade_no is invalid")
	}
	for _, ch := range outTradeNo {
		switch {
		case ch >= 'a' && ch <= 'z':
		case ch >= 'A' && ch <= 'Z':
		case ch >= '0' && ch <= '9':
		case ch == '_' || ch == '-':
		default:
			return "", infraerrors.BadRequest("INVALID_OUT_TRADE_NO", "out_trade_no is invalid")
		}
	}
	return outTradeNo, nil
}

// Expiry hides launch instructions and releases the local pending slot. It is
// not proof of upstream cancellation; checkout callback/resume can still fulfill
// a verified payment with the original price and provider identity.
func (s *PaymentService) ExpireTimedOutOrders(ctx context.Context) (int, error) {
	now := time.Now()
	// No gateway exists until reservation. Expire abandoned checkouts with a
	// conditional write so this cannot undo a concurrent promotion.
	n, err := s.entClient.PaymentOrder.Update().Where(paymentorder.StatusEQ(OrderStatusAwaitingConfirmation),
		paymentorder.CheckoutStartedAtIsNil(), paymentorder.ExpiresAtLTE(now)).SetStatus(OrderStatusExpired).Save(ctx)
	if err != nil {
		return 0, fmt.Errorf("expire unconfirmed checkouts: %w", err)
	}
	orders, err := s.entClient.PaymentOrder.Query().Where(paymentorder.StatusEQ(OrderStatusPending), paymentorder.ExpiresAtLTE(now)).All(ctx)
	if err != nil {
		return n, fmt.Errorf("query expired: %w", err)
	}
	for _, o := range orders {
		// Check upstream payment status before expiring — the user may have
		// paid just before timeout and the webhook hasn't arrived yet.
		outcome, _ := s.cancelCore(ctx, o, OrderStatusExpired, "system", "order expired")
		if outcome == checkPaidResultAlreadyPaid {
			slog.Info("order was paid during expiry", "orderID", o.ID)
			continue
		}
		if outcome == checkPaidResultQueryFailed {
			slog.Warn("upstream query failed, keeping order pending for the next expiry run", "orderID", o.ID)
			continue
		}
		if outcome != "" {
			n++
		}
	}
	return n, nil
}

// getOrderProvider creates a provider using the order's original instance config.
// Falls back to registry lookup if instance ID is missing (legacy orders).
func (s *PaymentService) getOrderProvider(ctx context.Context, o *dbent.PaymentOrder) (payment.Provider, error) {
	if o.CheckoutKeyHash != nil && o.CheckoutStartedAt == nil {
		return nil, fmt.Errorf("checkout order %d has not been started", o.ID)
	}
	inst, err := s.getOrderProviderInstance(ctx, o)
	if err != nil {
		return nil, fmt.Errorf("load order provider instance: %w", err)
	}
	if inst != nil {
		return s.createProviderFromInstance(ctx, inst)
	}
	if !paymentOrderAllowsRegistryFallback(o) {
		return nil, fmt.Errorf("order %d provider instance is unresolved", o.ID)
	}
	providerKey := paymentOrderFallbackProviderKey(s.registry, o)
	if providerKey == "" {
		return nil, fmt.Errorf("order %d provider fallback key is missing", o.ID)
	}
	if !s.webhookRegistryFallbackAllowed(ctx, providerKey) {
		return nil, fmt.Errorf("order %d provider fallback is ambiguous for %s", o.ID, providerKey)
	}
	s.EnsureProviders(ctx)
	return s.registry.GetProvider(o.PaymentType)
}

func paymentOrderAllowsRegistryFallback(order *dbent.PaymentOrder) bool {
	if order == nil {
		return false
	}
	if psOrderProviderSnapshot(order) != nil {
		return false
	}
	if strings.TrimSpace(psStringValue(order.ProviderInstanceID)) != "" {
		return false
	}
	if strings.TrimSpace(psStringValue(order.ProviderKey)) != "" {
		return false
	}
	return true
}

func paymentOrderFallbackProviderKey(registry *payment.Registry, order *dbent.PaymentOrder) string {
	if order == nil {
		return ""
	}
	if registry != nil {
		if key := strings.TrimSpace(registry.GetProviderKey(payment.PaymentType(order.PaymentType))); key != "" {
			return key
		}
	}
	return strings.TrimSpace(payment.GetBasePaymentType(strings.TrimSpace(order.PaymentType)))
}

func (s *PaymentService) createProviderFromInstance(ctx context.Context, inst *dbent.PaymentProviderInstance) (payment.Provider, error) {
	if inst == nil {
		return nil, fmt.Errorf("payment provider instance is missing")
	}

	cfg, err := s.loadBalancer.GetInstanceConfig(ctx, int64(inst.ID))
	if err != nil {
		return nil, fmt.Errorf("load provider instance config: %w", err)
	}
	if inst.PaymentMode != "" {
		cfg["paymentMode"] = inst.PaymentMode
	}

	instID := strconv.FormatInt(int64(inst.ID), 10)
	prov, err := createPaymentProviderFromInstance(inst.ProviderKey, instID, cfg)
	if err != nil {
		return nil, fmt.Errorf("create provider from instance: %w", err)
	}
	return prov, nil
}

func psStringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

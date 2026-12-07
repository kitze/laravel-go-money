package money_test

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"github.com/kitze/laravel-go-money"
)

func TestISO4217DecimalsNormalizationAndParsing(t *testing.T) {
	t.Parallel()

	decCases := []struct {
		currency string
		places   int
	}{
		{"usd", 2},
		{"EUR", 2},
		{"jpy", 0},
		{"KRW", 0},
		{"VND", 0},
		{"kwd", 3},
		{"BHD", 3},
		{"CLF", 4},
	}
	for _, tc := range decCases {
		got, err := money.DecimalPlaces(tc.currency)
		if err != nil || got != tc.places {
			t.Fatalf("DecimalPlaces(%q) = (%d, %v), want (%d, nil)", tc.currency, got, err, tc.places)
		}
	}

	if !money.IsZeroDecimal("JPY") || money.IsZeroDecimal("USD") || money.IsZeroDecimal("BAD!") {
		t.Fatal("IsZeroDecimal returned unexpected value")
	}

	for _, bad := range []string{"", "US", "USDC", "123", "US$"} {
		if _, err := money.NormalizeCurrency(bad); !errors.Is(err, money.ErrInvalidCurrency) {
			t.Fatalf("NormalizeCurrency(%q) err = %v, want ErrInvalidCurrency", bad, err)
		}
	}

	parseCases := []struct {
		amount   string
		currency string
		want     int64
	}{
		{"19.99", "usd", 1999},
		{"19.995", "USD", 2000}, // half away from zero
		{"-19.995", "USD", -2000},
		{"19.994", "USD", 1999},
		{"1000", "JPY", 1000},
		{"1000.5", "JPY", 1001},
		{"12.345", "kwd", 12345},
		{"12.3455", "KWD", 12346},
		{"0.01", "EUR", 1},
		{"-42.50", "GBP", -4250},
		{"0", "USD", 0},
		{"-0.00", "USD", 0},
		{"1.2345", "CLF", 12345},
	}
	for _, tc := range parseCases {
		got, err := money.MajorToMinor(tc.amount, tc.currency)
		if err != nil || got != tc.want {
			t.Fatalf("MajorToMinor(%q, %q) = (%d, %v), want (%d, nil)", tc.amount, tc.currency, got, err, tc.want)
		}
	}

	// Precision float edge cases (classic IEEE-754 float drift traps: 19.99, 0.1+0.2, 2.30)
	if got, err := money.MajorFloatToMinor(19.99, "USD"); err != nil || got != 1999 {
		t.Fatalf("MajorFloatToMinor(19.99) = (%d, %v), want 1999", got, err)
	}
	if got, err := money.MajorFloatToMinor(2.30, "USD"); err != nil || got != 230 {
		t.Fatalf("MajorFloatToMinor(2.30) = (%d, %v), want 230", got, err)
	}
	if _, err := money.MajorFloatToMinor(math.NaN(), "USD"); !errors.Is(err, money.ErrInvalidAmount) {
		t.Fatalf("expected ErrInvalidAmount for NaN, got %v", err)
	}
	if _, err := money.MajorFloatToMinor(math.Inf(1), "USD"); !errors.Is(err, money.ErrInvalidAmount) {
		t.Fatalf("expected ErrInvalidAmount for Inf, got %v", err)
	}
	if _, err := money.MajorToMinor("999999999999999999999", "USD"); !errors.Is(err, money.ErrPrecisionOverflow) {
		t.Fatalf("expected ErrPrecisionOverflow, got %v", err)
	}
}

func TestAmountArithmeticAllocationAndFormatting(t *testing.T) {
	t.Parallel()

	a := money.MustAmount(1000, "USD")
	b := money.MustAmount(250, "usd")
	sum, err := a.Add(b)
	if err != nil || sum.Minor != 1250 || sum.Currency != "USD" {
		t.Fatalf("Add = (%+v, %v)", sum, err)
	}
	diff, err := a.Sub(b)
	if err != nil || diff.Minor != 750 {
		t.Fatalf("Sub = (%+v, %v)", diff, err)
	}
	if _, err := a.Add(money.MustAmount(100, "EUR")); !errors.Is(err, money.ErrCurrencyMismatch) {
		t.Fatalf("expected ErrCurrencyMismatch, got %v", err)
	}

	// Basis points: 2.90% of $19.99 -> 57.971 cents -> 58 cents (half away from zero)
	fee, err := money.MustAmount(1999, "USD").MultiplyBasisPoints(290)
	if err != nil || fee.Minor != 58 {
		t.Fatalf("MultiplyBasisPoints(290) = (%+v, %v), want 58", fee, err)
	}
	if _, err := a.MultiplyRatio(1, 0); !errors.Is(err, money.ErrDivisionByZero) {
		t.Fatalf("expected ErrDivisionByZero, got %v", err)
	}

	// Penny-perfect Split ($1.00 / 3 -> 34, 33, 33; sum = 100)
	parts, err := money.MustAmount(100, "USD").Split(3)
	if err != nil || len(parts) != 3 || parts[0].Minor != 34 || parts[1].Minor != 33 || parts[2].Minor != 33 {
		t.Fatalf("Split(3) = (%+v, %v)", parts, err)
	}

	// Largest-remainder Allocate (e.g. $0.05 split 30/70 -> 1.5 vs 3.5; both have .5 rem -> 2, 3)
	alloc, err := money.MustAmount(5, "USD").Allocate(30, 70)
	if err != nil || len(alloc) != 2 || alloc[0].Minor != 2 || alloc[1].Minor != 3 {
		t.Fatalf("Allocate(30, 70) = (%+v, %v)", alloc, err)
	}
	// Negative allocation preserves sign and exact sum
	negAlloc, err := money.MustAmount(-100, "USD").Split(3)
	if err != nil || negAlloc[0].Minor+negAlloc[1].Minor+negAlloc[2].Minor != -100 {
		t.Fatalf("negative Split sum mismatch: %+v err=%v", negAlloc, err)
	}

	// Exact decimal strings & formatting across 0, 2, 3 decimal currencies
	fmtCases := []struct {
		minor    int64
		currency string
		dec      string
		pretty   string
		code     string
	}{
		{123456, "USD", "1234.56", "$1,234.56", "USD 1234.56"},
		{-4250, "EUR", "-42.50", "-€42.50", "-EUR 42.50"},
		{-5, "USD", "-0.05", "-$0.05", "-USD 0.05"},
		{1000000, "JPY", "1000000", "¥1,000,000", "JPY 1000000"},
		{12345, "KWD", "12.345", "KWD 12.345", "KWD 12.345"},
		{0, "GBP", "0.00", "£0.00", "GBP 0.00"},
	}
	for _, tc := range fmtCases {
		m := money.MustAmount(tc.minor, tc.currency)
		if got := m.DecimalString(); got != tc.dec {
			t.Fatalf("DecimalString(%d %s) = %q, want %q", tc.minor, tc.currency, got, tc.dec)
		}
		if got := m.Format(); got != tc.pretty {
			t.Fatalf("Format(%d %s) = %q, want %q", tc.minor, tc.currency, got, tc.pretty)
		}
		if got := m.FormatCode(); got != tc.code {
			t.Fatalf("FormatCode(%d %s) = %q, want %q", tc.minor, tc.currency, got, tc.code)
		}
	}
}

func TestFXStalenessHoldPolicyFrankfurterAndCrossCurrency(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	txDate := time.Date(2026, 6, 15, 14, 30, 0, 0, time.UTC)

	// Mock Frankfurter v2 endpoint returning fiat + non-ISO crypto + out-of-range + bad quotes
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("base") != "USD" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"date":"2026-06-12","base":"USD","quote":"EUR","rate":0.8},
			{"date":"2026-06-12","base":"USD","quote":"JPY","rate":150.0},
			{"date":"2026-06-12","base":"USD","quote":"KWD","rate":0.3},
			{"date":"2026-06-12","base":"USD","quote":"USDC","rate":1.0},
			{"date":"2026-06-12","base":"USD","quote":"USD","rate":1.0},
			{"date":"2026-06-12","base":"USD","quote":"GBP","rate":-0.5},
			{"date":"2026-05-01","base":"USD","quote":"CAD","rate":1.35},
			{"date":"2026-06-08","base":"USD","quote":"GBP","rate":0.5},
			{"date":"2026-06-07","base":"USD","quote":"CHF","rate":0.9}
		]`))
	}))
	defer srv.Close()

	fx := money.NewFXClient(money.FXConfig{
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return txDate },
	})

	obs, ins, err := fx.RefreshRates(ctx, "2026-06-01", "2026-06-15")
	if err != nil {
		t.Fatalf("RefreshRates: %v", err)
	}
	// Expected kept: EUR, JPY, KWD, GBP (June 8), CHF (June 7) -> 5 observations (USDC, USD, negative GBP, May CAD skipped)
	if obs != 5 || ins != 5 {
		t.Fatalf("RefreshRates = (obs=%d, ins=%d), want (5, 5)", obs, ins)
	}
	// Second refresh must NOT overwrite / re-insert
	obs2, ins2, err := fx.RefreshRates(ctx, "2026-06-01", "2026-06-15")
	if err != nil || obs2 != 5 || ins2 != 0 {
		t.Fatalf("idempotent RefreshRates = (obs=%d, ins=%d, err=%v), want (5, 0, nil)", obs2, ins2, err)
	}

	// 1. Fresh rate (3 days old: June 12 -> June 15): 10.00 EUR * (1/0.8 = 1.25) = $12.50 (1250 cents)
	resEUR, err := fx.ConvertToUSD(ctx, 1000, "EUR", txDate)
	if err != nil || !resEUR.IsKnown() || *resEUR.ValueInUSD != 1250 {
		t.Fatalf("EUR convert = (%+v, %v), want KNOWN 1250", resEUR, err)
	}

	// 2. Zero-decimal currency: 1500 JPY * (1/150) = $10.00 (1000 cents)
	resJPY, err := fx.ConvertToUSD(ctx, 1500, "JPY", txDate)
	if err != nil || !resJPY.IsKnown() || *resJPY.ValueInUSD != 1000 {
		t.Fatalf("JPY convert = (%+v, %v), want KNOWN 1000", resJPY, err)
	}

	// 3. Three-decimal currency: 3.000 KWD (3000 fils) * (1/0.3) = $10.00 (1000 cents)
	resKWD, err := fx.ConvertToUSD(ctx, 3000, "KWD", txDate)
	if err != nil || !resKWD.IsKnown() || *resKWD.ValueInUSD != 1000 {
		t.Fatalf("KWD convert = (%+v, %v), want KNOWN 1000", resKWD, err)
	}

	// 4. Exact 7-day boundary (June 8 -> June 15 = 7 days) -> KNOWN
	resGBP, err := fx.ConvertToUSD(ctx, 1000, "GBP", txDate)
	if err != nil || !resGBP.IsKnown() || *resGBP.ValueInUSD != 2000 {
		t.Fatalf("7-day boundary GBP = (%+v, %v), want KNOWN 2000", resGBP, err)
	}

	// 5. 8 days old (June 7 -> June 15 = 8 days > 7) -> HOLD / STALE_RATE, ValueInUSD MUST be nil!
	resCHF, err := fx.ConvertToUSD(ctx, 1000, "CHF", txDate)
	if err != nil || !resCHF.IsHeld() || resCHF.Reason != money.ReasonStaleRate || resCHF.ValueInUSD != nil {
		t.Fatalf("8-day stale CHF = (%+v, %v), want HOLD/STALE_RATE with nil value", resCHF, err)
	}

	// 6. Missing rate (AUD) -> HOLD / MISSING_RATE, ValueInUSD MUST be nil (never $0!)
	resAUD, err := fx.ConvertToUSD(ctx, 5000, "AUD", txDate)
	if err != nil || !resAUD.IsHeld() || resAUD.Reason != money.ReasonMissingRate || resAUD.ValueInUSD != nil {
		t.Fatalf("missing AUD = (%+v, %v), want HOLD/MISSING_RATE with nil value", resAUD, err)
	}

	// 7. USD passthrough even with zero txDate -> KNOWN
	resUSD, err := fx.ConvertToUSD(ctx, 4900, "usd", time.Time{})
	if err != nil || !resUSD.IsKnown() || *resUSD.ValueInUSD != 4900 {
		t.Fatalf("USD passthrough = (%+v, %v), want KNOWN 4900", resUSD, err)
	}

	// 8. Missing txDate for non-USD -> HOLD / MISSING_TRANSACTION_DATE
	resNoDate, err := fx.ConvertToUSD(ctx, 1000, "EUR", time.Time{})
	if err != nil || !resNoDate.IsHeld() || resNoDate.Reason != money.ReasonMissingTransactionDate {
		t.Fatalf("missing date = (%+v, %v)", resNoDate, err)
	}

	// 9. Cross-currency conversion via USD pivot: 10.00 EUR -> JPY
	// 10 EUR = 12.50 USD; 12.50 USD * 150 = 1875 JPY
	cross, err := fx.Convert(ctx, money.MustAmount(1000, "EUR"), "JPY", txDate)
	if err != nil || !cross.IsKnown() || cross.Amount.Minor != 1875 || cross.Amount.Currency != "JPY" {
		t.Fatalf("EUR->JPY cross convert = (%+v, %v), want KNOWN 1875 JPY", cross, err)
	}

	// 10. Cross-currency with one stale leg (EUR -> CHF) MUST HOLD!
	crossStale, err := fx.Convert(ctx, money.MustAmount(1000, "EUR"), "CHF", txDate)
	if err != nil || !crossStale.IsHeld() || crossStale.Reason != money.ReasonStaleRate || crossStale.Amount != nil {
		t.Fatalf("EUR->CHF stale cross = (%+v, %v), want HOLD/STALE_RATE", crossStale, err)
	}
}

func TestMemoryRateStoreConcurrency(t *testing.T) {
	t.Parallel()

	store := money.NewMemoryRateStore()
	baseDay := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(2)
		day := baseDay.AddDate(0, 0, i%5)
		go func(d time.Time) {
			defer wg.Done()
			_, _ = store.SaveRates(context.Background(), []money.RateEntry{
				{Currency: "EUR", Date: d, RateToUSD: 1.12},
				{Currency: "GBP", Date: d, RateToUSD: 1.28},
			})
		}(day)
		go func(d time.Time) {
			defer wg.Done()
			_, _ = store.FindRateOnOrBefore(context.Background(), "EUR", d)
		}(day)
	}
	wg.Wait()

	if store.Len() != 10 {
		t.Fatalf("expected 10 deduplicated entries (5 days x 2 currencies), got %d", store.Len())
	}
}

func TestRevenueStatesAndNetAmount(t *testing.T) {
	t.Parallel()

	// Stripe partial refund
	s1 := money.StripeRevenueState("succeeded", 5000, 1500, false, false, nil)
	if s1.RevenueState != money.StatePartiallyRefunded || s1.RefundedAmount != 1500 {
		t.Fatalf("stripe partial refund = %+v", s1)
	}
	if got := money.NetRevenueAmount(5000, s1.RevenueState, s1.RefundedAmount); got != 3500 {
		t.Fatalf("NetRevenueAmount = %d, want 3500", got)
	}

	// Stripe open dispute -> 0 counted revenue
	open := "needs_response"
	s2 := money.StripeRevenueState("succeeded", 5000, 0, false, true, &open)
	if s2.RevenueState != money.StateDisputed || money.NetRevenueAmount(5000, s2.RevenueState, 0) != 0 {
		t.Fatalf("stripe open dispute = %+v", s2)
	}

	// Stripe won dispute -> reverts to paid
	won := "won"
	s3 := money.StripeRevenueState("succeeded", 5000, 0, false, true, &won)
	if s3.RevenueState != money.StatePaid || money.NetRevenueAmount(5000, s3.RevenueState, 0) != 5000 {
		t.Fatalf("stripe won dispute = %+v", s3)
	}

	// Lemon Squeezy partial refund & chargeback
	ls := money.LemonSqueezyRevenueState("partial_refund", 4000, false, 1000)
	if ls.RevenueState != money.StatePartiallyRefunded || money.NetRevenueAmount(4000, ls.RevenueState, ls.RefundedAmount) != 3000 {
		t.Fatalf("LS partial refund = %+v", ls)
	}
	lsCB := money.LemonSqueezyRevenueState("chargeback", 4000, false, 0)
	if lsCB.RevenueState != money.StateDisputed || money.NetRevenueAmount(4000, lsCB.RevenueState, 0) != 0 {
		t.Fatalf("LS chargeback = %+v", lsCB)
	}

	// Polar refunded & paid
	pol := money.PolarRevenueState("refunded", 2500, 2500)
	if pol.RevenueState != money.StateRefunded || money.NetRevenueAmount(2500, pol.RevenueState, pol.RefundedAmount) != 0 {
		t.Fatalf("Polar refunded = %+v", pol)
	}
	polPaid := money.PolarRevenueState("paid", 2500, 0)
	if polPaid.RevenueState != money.StatePaid || money.NetRevenueAmount(2500, polPaid.RevenueState, 0) != 2500 {
		t.Fatalf("Polar paid = %+v", polPaid)
	}

	// Paddle partial + full refunds + pending
	padPending := money.PaddleRevenueState(false, 9900, nil)
	if padPending.RevenueState != money.StatePending || money.NetRevenueAmount(9900, padPending.RevenueState, 0) != 0 {
		t.Fatalf("Paddle pending = %+v", padPending)
	}
	padPart := money.PaddleRevenueState(true, 9900, []money.PaddleRefund{{Full: false, Amount: 2000}})
	if padPart.RevenueState != money.StatePartiallyRefunded || money.NetRevenueAmount(9900, padPart.RevenueState, padPart.RefundedAmount) != 7900 {
		t.Fatalf("Paddle partial = %+v", padPart)
	}
	padFull := money.PaddleRevenueState(true, 9900, []money.PaddleRefund{{Full: true}})
	if padFull.RevenueState != money.StateRefunded || money.NetRevenueAmount(9900, padFull.RevenueState, padFull.RefundedAmount) != 0 {
		t.Fatalf("Paddle full = %+v", padFull)
	}
}

func TestLaravelPackageRegistration(t *testing.T) {
	t.Parallel()

	store := money.NewMemoryRateStore(money.RateEntry{
		Currency:  "EUR",
		Date:      time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC),
		RateToUSD: 1.20,
	})

	env := config.NewEnv(map[string]string{
		"APP_ENV":              "testing",
		"APP_KEY":              "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"SESSION_DRIVER":       "memory",
		"CACHE_STORE":          "memory",
		"FX_MAX_RATE_AGE_DAYS": "7",
	})
	pkg := money.New(func(cfg *money.Config) {
		cfg.RateStore = store
	})

	app, err := laravel.New(laravel.Options{
		Env:      env,
		Config:   config.FromEnv(env),
		Packages: []laravel.Package{pkg},
		Routes: laravel.Routes{
			API: func(route *routing.Router, _ *config.Config) {
				route.Get("/convert", func(r *web.Request) *web.Response {
					fx := money.FXClientFrom(r.Context())
					if fx == nil || money.From(r.Context()) == nil {
						return web.JSON(map[string]string{"error": "missing service"}).WithStatus(http.StatusInternalServerError)
					}
					res, err := fx.ConvertToUSD(r.Context(), 1000, "EUR", time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC))
					if err != nil || !res.IsKnown() {
						return web.JSON(map[string]string{"error": "held"}).WithStatus(http.StatusUnprocessableEntity)
					}
					return web.JSON(map[string]any{"usdCents": *res.ValueInUSD})
				})
			},
		},
	})
	if err != nil {
		t.Fatalf("laravel.New: %v", err)
	}
	defer app.Close()

	req := httptest.NewRequest(http.MethodGet, "http://localhost/api/convert", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

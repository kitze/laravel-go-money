package money_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"

	"github.com/kitze/laravel-go-money"
)

func TestExactRationalFXInversionRounding(t *testing.T) {
	t.Parallel()

	raw := []byte(`[{"date":"2026-06-15","base":"USD","quote":"JPY","rate":150}]`)
	rates, err := money.ParseFrankfurterRates(raw, "2026-06-01", "2026-06-15")
	if err != nil || len(rates) != 1 {
		t.Fatalf("ParseFrankfurterRates = (%+v, %v)", rates, err)
	}
	if rates[0].ExactRateToUSD != "1/150" {
		t.Fatalf("expected ExactRateToUSD=1/150, got %q", rates[0].ExactRateToUSD)
	}

	store := money.NewMemoryRateStore(rates...)
	fx := money.NewFXClient(money.FXConfig{Store: store})
	txDate := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	// 1 USD cent * 150 JPY/USD = 1.5 JPY -> rounds half away from zero to 2 JPY
	pos, err := fx.Convert(context.Background(), money.MustAmount(1, "USD"), "JPY", txDate)
	if err != nil || !pos.IsKnown() || pos.Amount.Minor != 2 {
		t.Fatalf("+1 USD cent -> JPY = (%+v, %v), want KNOWN 2 JPY", pos, err)
	}
	// -1 USD cent * 150 JPY/USD = -1.5 JPY -> rounds half away from zero to -2 JPY
	neg, err := fx.Convert(context.Background(), money.MustAmount(-1, "USD"), "JPY", txDate)
	if err != nil || !neg.IsKnown() || neg.Amount.Minor != -2 {
		t.Fatalf("-1 USD cent -> JPY = (%+v, %v), want KNOWN -2 JPY", neg, err)
	}
}

func TestISO4217CurrencyValidationAndFrankfurterFiltering(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"ZZZ", "BTC", "ETH", "XAU", "XAG", "XXX", "XTS"} {
		if _, err := money.NormalizeCurrency(bad); !errors.Is(err, money.ErrInvalidCurrency) {
			t.Errorf("NormalizeCurrency(%q) = %v, want ErrInvalidCurrency", bad, err)
		}
		if _, err := money.DecimalPlaces(bad); !errors.Is(err, money.ErrInvalidCurrency) {
			t.Errorf("DecimalPlaces(%q) = %v, want ErrInvalidCurrency", bad, err)
		}
	}
	for _, tc := range []struct {
		code string
		exp  int
	}{
		{"USD", 2}, {"EUR", 2}, {"JPY", 0}, {"KRW", 0}, {"KWD", 3}, {"OMR", 3}, {"CLF", 4}, {"UYW", 4},
	} {
		if got, err := money.DecimalPlaces(tc.code); err != nil || got != tc.exp {
			t.Errorf("DecimalPlaces(%q) = (%d, %v), want (%d, nil)", tc.code, got, err, tc.exp)
		}
	}

	raw := []byte(`[
		{"date":"2026-06-15","base":"USD","quote":"EUR","rate":0.9},
		{"date":"2026-06-15","base":"USD","quote":"BTC","rate":0.00001},
		{"date":"2026-06-15","base":"USD","quote":"XAU","rate":0.0004},
		{"date":"2026-06-15","base":"USD","quote":"ZZZ","rate":1.23}
	]`)
	rows, err := money.ParseFrankfurterRates(raw, "2026-06-01", "2026-06-15")
	if err != nil || len(rows) != 1 || rows[0].Currency != "EUR" {
		t.Fatalf("ParseFrankfurterRates should keep only EUR, got (%+v, %v)", rows, err)
	}
}

func TestAmountUnmarshalJSONValidation(t *testing.T) {
	t.Parallel()

	var okAmt money.Amount
	if err := json.Unmarshal([]byte(`{"minor":4250,"currency":"eur"}`), &okAmt); err != nil {
		t.Fatalf("valid UnmarshalJSON failed: %v", err)
	}
	if okAmt.Minor != 4250 || okAmt.Currency != "EUR" {
		t.Fatalf("unexpected decoded amount: %+v", okAmt)
	}

	var maxAmt money.Amount
	maxJSON, _ := json.Marshal(map[string]any{"minor": money.MaxSafeInt, "currency": "USD"})
	if err := json.Unmarshal(maxJSON, &maxAmt); err != nil || maxAmt.Minor != money.MaxSafeInt {
		t.Fatalf("MaxSafeInt decode failed: %+v err=%v", maxAmt, err)
	}

	orig := money.MustAmount(100, "USD")
	for _, raw := range []string{
		`{"minor":100,"currency":"ZZZ"}`,
		`{"minor":9007199254740992,"currency":"USD"}`,
		`{"minor":-9007199254740992,"currency":"USD"}`,
	} {
		dst := orig
		if err := json.Unmarshal([]byte(raw), &dst); err == nil {
			t.Errorf("expected error decoding %s, got %+v", raw, dst)
		}
		if dst != orig {
			t.Errorf("failed UnmarshalJSON mutated receiver: got %+v want %+v", dst, orig)
		}
	}

	badManual := money.Amount{Minor: money.MaxSafeInt + 1, Currency: "USD"}
	if err := badManual.Validate(); !errors.Is(err, money.ErrPrecisionOverflow) {
		t.Fatalf("Validate overflow = %v, want ErrPrecisionOverflow", err)
	}
	if _, err := badManual.Add(money.MustAmount(0, "USD")); !errors.Is(err, money.ErrPrecisionOverflow) {
		t.Fatalf("Add on overflow Amount = %v, want ErrPrecisionOverflow", err)
	}
}

func TestZeroValueMemoryRateStoreAndOutOfUnixNanoRangeDates(t *testing.T) {
	t.Parallel()

	var store money.MemoryRateStore
	d1 := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
	dEarly := time.Date(1600, 1, 1, 0, 0, 0, 0, time.UTC)
	dFar := time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = store.SaveRates(context.Background(), []money.RateEntry{
				{Currency: "EUR", Date: d1, RateToUSD: 1.1},
				{Currency: "EUR", Date: time.Time{}, RateToUSD: 1.5}, // zero date rejected
				{Currency: "EUR", Date: dEarly, RateToUSD: 0.9},
				{Currency: "EUR", Date: dFar, RateToUSD: 1.3},
			})
		}()
	}
	wg.Wait()

	if store.Len() != 3 {
		t.Fatalf("expected 3 deduplicated non-zero-date entries, got %d", store.Len())
	}

	// Year-9999 cutoff must find latest entry (2300-01-01) rather than wrapping UnixNano!
	rec, err := store.FindRateOnOrBefore(context.Background(), "EUR", time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC))
	if err != nil || rec == nil || !rec.Date.Equal(dFar) {
		t.Fatalf("year-9999 lookup = (%+v, %v), want %v", rec, err, dFar)
	}
	// Year-1650 cutoff must find 1600-01-01
	recEarly, err := store.FindRateOnOrBefore(context.Background(), "EUR", time.Date(1650, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil || recEarly == nil || !recEarly.Date.Equal(dEarly) {
		t.Fatalf("year-1650 lookup = (%+v, %v), want %v", recEarly, err, dEarly)
	}
}

type mismatchedCurrencyLookup struct {
	entry *money.RateEntry
}

func (m mismatchedCurrencyLookup) FindRateOnOrBefore(_ context.Context, _ string, _ time.Time) (*money.RateEntry, error) {
	return m.entry, nil
}

func (m mismatchedCurrencyLookup) SaveRates(_ context.Context, _ []money.RateEntry) (int, error) {
	return 0, nil
}

func TestMismatchedCurrencyRateRecordHeld(t *testing.T) {
	t.Parallel()

	day := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	badLookup := mismatchedCurrencyLookup{
		entry: &money.RateEntry{Currency: "JPY", Date: day, RateToUSD: 0.0067},
	}

	usdRes, err := money.ConvertToUSD(context.Background(), badLookup, 1000, "EUR", day, 7)
	if err != nil || !usdRes.IsHeld() || usdRes.Reason != money.ReasonInvalidStoredValue || usdRes.ValueInUSD != nil {
		t.Fatalf("ConvertToUSD with mismatched currency = (%+v, %v), want HOLD/INVALID_STORED_VALUE", usdRes, err)
	}

	fx := money.NewFXClient(money.FXConfig{Store: badLookup})
	crossRes, err := fx.Convert(context.Background(), money.MustAmount(1000, "EUR"), "GBP", day)
	if err != nil || !crossRes.IsHeld() || crossRes.Reason != money.ReasonInvalidStoredValue || crossRes.Amount != nil {
		t.Fatalf("Convert with mismatched currency = (%+v, %v), want HOLD/INVALID_STORED_VALUE", crossRes, err)
	}
}

func TestLargeSplitAndAllocatePerformanceAndProperties(t *testing.T) {
	t.Parallel()

	// 99,999 minor units across 100,000 recipients must complete fast (O(n)) and conserve total.
	parts, err := money.MustAmount(99999, "USD").Split(100000)
	if err != nil || len(parts) != 100000 {
		t.Fatalf("Split(100000) failed: len=%d err=%v", len(parts), err)
	}
	var sum int64
	for _, p := range parts {
		sum += p.Minor
	}
	if sum != 99999 || parts[0].Minor != 1 || parts[99999].Minor != 0 {
		t.Fatalf("Split(100000) mismatch: sum=%d first=%d last=%d", sum, parts[0].Minor, parts[99999].Minor)
	}

	// Weighted allocation with zero weights, ties, and negative symmetry.
	weights := make([]int64, 5000)
	for i := range weights {
		if i%10 == 0 {
			weights[i] = 0
		} else {
			weights[i] = int64((i % 7) + 1)
		}
	}
	posAlloc, err := money.MustAmount(123456, "USD").Allocate(weights...)
	if err != nil {
		t.Fatalf("Allocate(5000) failed: %v", err)
	}
	negAlloc, err := money.MustAmount(-123456, "USD").Allocate(weights...)
	if err != nil {
		t.Fatalf("negative Allocate(5000) failed: %v", err)
	}
	var pSum, nSum int64
	for i := range weights {
		if weights[i] == 0 && (posAlloc[i].Minor != 0 || negAlloc[i].Minor != 0) {
			t.Fatalf("zero-weight bucket %d got non-zero allocation", i)
		}
		if posAlloc[i].Minor != -negAlloc[i].Minor {
			t.Fatalf("negative symmetry violated at %d: %d vs %d", i, posAlloc[i].Minor, negAlloc[i].Minor)
		}
		pSum += posAlloc[i].Minor
		nSum += negAlloc[i].Minor
	}
	if pSum != 123456 || nSum != -123456 {
		t.Fatalf("allocation conservation failed: pSum=%d nSum=%d", pSum, nSum)
	}
}

func TestProviderRevenueStateFixes(t *testing.T) {
	t.Parallel()

	// 1. Lemon Squeezy unknown/empty statuses are NOT counted.
	for _, st := range []string{"", "unknown", "new_provider_state"} {
		snap := money.LemonSqueezyRevenueState(st, 5000, false, 0)
		if snap.RevenueState.IsCounted() || money.NetRevenueAmount(5000, snap.RevenueState, snap.RefundedAmount) != 0 {
			t.Errorf("LemonSqueezy(%q) should not be counted, got %+v", st, snap)
		}
	}
	if snap := money.LemonSqueezyRevenueState("paid", 5000, false, 0); snap.RevenueState != money.StatePaid {
		t.Fatalf("LemonSqueezy(paid) = %+v, want paid", snap)
	}

	// 2. Partial refund adapters do NOT fabricate 1 minor unit when refund amount <= 0.
	for _, badRef := range []int64{0, -1} {
		ls := money.LemonSqueezyRevenueState("partial_refund", 5000, false, badRef)
		if ls.RefundedAmount != 0 || ls.RevenueState.IsCounted() {
			t.Errorf("LemonSqueezy partial_refund(%d) fabricated or counted: %+v", badRef, ls)
		}
		pol := money.PolarRevenueState("partially_refunded", 5000, badRef)
		if pol.RefundedAmount != 0 || pol.RevenueState.IsCounted() {
			t.Errorf("Polar partially_refunded(%d) fabricated or counted: %+v", badRef, pol)
		}
	}

	// 3. StripeChargeRevenueState distinguishes uncaptured authorization & partial capture.
	uncaptured := money.StripeChargeRevenueState("succeeded", false, 0, 0, false, false, nil)
	if uncaptured.RevenueState != money.StatePending || uncaptured.RevenueState.IsCounted() {
		t.Fatalf("uncaptured Stripe charge = %+v, want pending", uncaptured)
	}
	partialCap := money.StripeChargeRevenueState("succeeded", true, 3000, 500, false, false, nil)
	if partialCap.RevenueState != money.StatePartiallyRefunded || partialCap.RefundedAmount != 500 || money.NetRevenueAmount(3000, partialCap.RevenueState, partialCap.RefundedAmount) != 2500 {
		t.Fatalf("partial capture + refund = %+v", partialCap)
	}

	// 4. Paddle refund accumulation saturates without int64 overflow.
	padOverflow := money.PaddleRevenueState(true, 10000, []money.PaddleRefund{
		{Amount: math.MaxInt64 - 10},
		{Amount: math.MaxInt64 - 10},
	})
	if padOverflow.RevenueState != money.StateRefunded || padOverflow.RefundedAmount != 10000 {
		t.Fatalf("Paddle overflow refunds = %+v, want refunded 10000", padOverflow)
	}

	// 5. Negative transaction amounts never yield negative RefundedAmount.
	snaps := []money.RevenueSnapshot{
		money.StripeRevenueState("succeeded", -500, 0, true, false, nil),
		money.LemonSqueezyRevenueState("refunded", -500, true, 0),
		money.LemonSqueezyRevenueState("paid", -500, true, 0),
		money.PolarRevenueState("refunded", -500, 0),
		money.PaddleRevenueState(true, -500, []money.PaddleRefund{{Full: true}}),
	}
	for i, s := range snaps {
		if s.RefundedAmount < 0 {
			t.Errorf("case %d produced negative RefundedAmount: %+v", i, s)
		}
	}
}

func TestFetchRatesCalendarDateValidationAndPackageConfigDefaults(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`[{"date":"2024-02-29","base":"USD","quote":"EUR","rate":0.92}]`))
	}))
	defer srv.Close()

	fx := money.NewFXClient(money.FXConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
	for _, rng := range [][2]string{
		{"2026-02-29", "2026-03-01"},
		{"2026-04-31", "2026-05-01"},
		{"2026-13-01", "2026-13-02"},
		{"2026-06-10", "2026-06-05"},
	} {
		if _, err := fx.FetchRates(context.Background(), rng[0], rng[1]); err == nil {
			t.Errorf("FetchRates(%q, %q) expected error", rng[0], rng[1])
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("invalid calendar date ranges reached HTTP server %d times", hits.Load())
	}

	// Valid leap day same-day range succeeds.
	rows, err := fx.FetchRates(context.Background(), "2024-02-29", "2024-02-29")
	if err != nil || len(rows) != 1 {
		t.Fatalf("valid leap day fetch = (%+v, %v)", rows, err)
	}

	// Package.Config exposes resolved defaults matching FXClient.
	env := config.NewEnv(map[string]string{
		"APP_ENV":        "testing",
		"APP_KEY":        "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"SESSION_DRIVER": "memory",
		"CACHE_STORE":    "memory",
	})
	pkg := money.New()
	app, err := laravel.New(laravel.Options{
		Env:      env,
		Config:   config.FromEnv(env),
		Packages: []laravel.Package{pkg},
	})
	if err != nil {
		t.Fatalf("laravel.New: %v", err)
	}
	defer app.Close()

	cfg := pkg.Config()
	if cfg.RateStore != pkg.FXClient().Store() || cfg.RateStore == nil {
		t.Fatalf("Package.Config().RateStore != FXClient().Store()")
	}
	if cfg.HTTPClient == nil || cfg.Now == nil {
		t.Fatalf("expected non-nil resolved HTTPClient and Now in Package.Config(): %+v", cfg)
	}
}

package money

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultFrankfurterURL is the Frankfurter v2 reference exchange-rate endpoint.
	DefaultFrankfurterURL = "https://api.frankfurter.dev/v2/rates"
	// MaxExchangeRateAgeDays is the maximum age (in UTC calendar days) a stored
	// exchange rate may have relative to a transaction date before conversion is
	// held instead of guessing or fabricating $0.
	MaxExchangeRateAgeDays = 7
)

// ConversionStatus communicates whether an FX conversion succeeded or was held.
type ConversionStatus string

const (
	// StatusKnown indicates the amount was converted using a valid, non-stale rate.
	StatusKnown ConversionStatus = "KNOWN"
	// StatusHold indicates conversion was withheld (e.g. missing or >7-day stale FX rate).
	// ValueInUSD / Minor is ALWAYS nil when held — never fabricated as $0.
	StatusHold ConversionStatus = "HOLD"
)

// HoldReason explains why an FX conversion was placed on HOLD.
type HoldReason string

const (
	ReasonMissingCurrency        HoldReason = "MISSING_CURRENCY"
	ReasonMissingRate            HoldReason = "MISSING_RATE"
	ReasonStaleRate              HoldReason = "STALE_RATE"
	ReasonInvalidAmount          HoldReason = "INVALID_AMOUNT"
	ReasonInvalidRate            HoldReason = "INVALID_RATE"
	ReasonMissingTransactionDate HoldReason = "MISSING_TRANSACTION_DATE"
	ReasonInvalidStoredValue     HoldReason = "INVALID_STORED_VALUE"
)

// USDConversionResult captures the outcome of converting a minor-unit amount to USD cents.
type USDConversionResult struct {
	Status     ConversionStatus `json:"status"`
	ValueInUSD *int64           `json:"valueInUsd,omitempty"`
	Reason     HoldReason       `json:"reason,omitempty"`
	RateDate   *time.Time       `json:"rateDate,omitempty"`
}

// IsKnown reports whether the conversion succeeded with a concrete USD value.
func (r USDConversionResult) IsKnown() bool {
	return r.Status == StatusKnown && r.ValueInUSD != nil
}

// IsHeld reports whether the conversion was withheld under the staleness/missing-rate policy.
func (r USDConversionResult) IsHeld() bool {
	return r.Status == StatusHold
}

// ConversionResult captures the outcome of converting between arbitrary ISO 4217 currencies.
type ConversionResult struct {
	Status   ConversionStatus `json:"status"`
	Amount   *Amount          `json:"amount,omitempty"`
	Reason   HoldReason       `json:"reason,omitempty"`
	RateDate *time.Time       `json:"rateDate,omitempty"`
}

// IsKnown reports whether conversion succeeded.
func (r ConversionResult) IsKnown() bool {
	return r.Status == StatusKnown && r.Amount != nil
}

// IsHeld reports whether conversion was withheld under the HOLD policy.
func (r ConversionResult) IsHeld() bool {
	return r.Status == StatusHold
}

// RateEntry stores a single daily FX observation expressed as 1 unit of Currency = RateToUSD USD.
// ExactRateToUSD optionally preserves the exact rational or decimal string (e.g. "1/150")
// to avoid binary floating-point inversion drift during monetary rounding.
type RateEntry struct {
	Currency       string    `json:"currency"`
	Date           time.Time `json:"date"`
	RateToUSD      float64   `json:"rateToUsd"`
	ExactRateToUSD string    `json:"exactRateToUsd,omitempty"`
}

func rateEntryRational(r *RateEntry) (*big.Rat, bool) {
	if r == nil {
		return nil, false
	}
	if s := strings.TrimSpace(r.ExactRateToUSD); s != "" {
		rat, ok := new(big.Rat).SetString(s)
		if !ok || rat.Sign() <= 0 {
			return nil, false
		}
		return rat, true
	}
	if math.IsNaN(r.RateToUSD) || math.IsInf(r.RateToUSD, 0) || r.RateToUSD <= 0 {
		return nil, false
	}
	rat, ok := new(big.Rat).SetString(strconv.FormatFloat(r.RateToUSD, 'g', -1, 64))
	if !ok || rat.Sign() <= 0 {
		return nil, false
	}
	return rat, true
}

// RateLookup abstracts exchange-rate queries so batch converters, SQL stores,
// and unit tests can share the exact same conversion logic without N+1 queries.
type RateLookup interface {
	FindRateOnOrBefore(ctx context.Context, currency string, utcDay time.Time) (*RateEntry, error)
}

// RateStore extends RateLookup with idempotent persistence (insert without overwriting).
type RateStore interface {
	RateLookup
	SaveRates(ctx context.Context, rates []RateEntry) (inserted int, err error)
}

// MemoryRateStore is a thread-safe in-memory RateStore using binary search per
// currency, suitable for batch report lookups, caching, and tests.
type MemoryRateStore struct {
	mu         sync.RWMutex
	byCurrency map[string][]RateEntry
	seenDates  map[string]map[time.Time]struct{}
}

// NewMemoryRateStore initializes an empty or pre-seeded in-memory RateStore.
func NewMemoryRateStore(initial ...RateEntry) *MemoryRateStore {
	s := &MemoryRateStore{
		byCurrency: make(map[string][]RateEntry),
		seenDates:  make(map[string]map[time.Time]struct{}),
	}
	if len(initial) > 0 {
		_, _ = s.SaveRates(context.Background(), initial)
	}
	return s
}

// SaveRates inserts new (currency, UTC date) observations without overwriting existing entries.
func (s *MemoryRateStore) SaveRates(_ context.Context, rates []RateEntry) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.byCurrency == nil {
		s.byCurrency = make(map[string][]RateEntry)
	}
	if s.seenDates == nil {
		s.seenDates = make(map[string]map[time.Time]struct{})
	}

	inserted := 0
	dirty := make(map[string]bool)
	for _, r := range rates {
		code, err := NormalizeCurrency(r.Currency)
		if err != nil {
			continue
		}
		if r.Date.IsZero() {
			continue
		}
		rat, ok := rateEntryRational(&r)
		if !ok {
			continue
		}
		rateFloat := r.RateToUSD
		if math.IsNaN(rateFloat) || math.IsInf(rateFloat, 0) || rateFloat <= 0 {
			rateFloat, _ = rat.Float64()
		}
		day := utcMidnight(r.Date)
		dateSet := s.seenDates[code]
		if dateSet == nil {
			dateSet = make(map[time.Time]struct{}, len(s.byCurrency[code])+1)
			for _, existing := range s.byCurrency[code] {
				dateSet[existing.Date] = struct{}{}
			}
			s.seenDates[code] = dateSet
		}
		if _, exists := dateSet[day]; exists {
			continue
		}
		dateSet[day] = struct{}{}
		s.byCurrency[code] = append(s.byCurrency[code], RateEntry{
			Currency:       code,
			Date:           day,
			RateToUSD:      rateFloat,
			ExactRateToUSD: strings.TrimSpace(r.ExactRateToUSD),
		})
		dirty[code] = true
		inserted++
	}
	for code := range dirty {
		entries := s.byCurrency[code]
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].Date.Before(entries[j].Date)
		})
		s.byCurrency[code] = entries
	}
	return inserted, nil
}

// FindRateOnOrBefore returns the most recent rate entry for currency on or before utcDay.
func (s *MemoryRateStore) FindRateOnOrBefore(_ context.Context, currency string, utcDay time.Time) (*RateEntry, error) {
	code, err := NormalizeCurrency(currency)
	if err != nil {
		return nil, nil
	}
	cutoff := utcMidnight(utcDay)

	s.mu.RLock()
	entries := s.byCurrency[code]
	if len(entries) == 0 {
		s.mu.RUnlock()
		return nil, nil
	}
	idx := sort.Search(len(entries), func(i int) bool {
		return entries[i].Date.After(cutoff)
	})
	if idx == 0 {
		s.mu.RUnlock()
		return nil, nil
	}
	e := entries[idx-1]
	s.mu.RUnlock()
	return &e, nil
}

// Len returns the total number of stored observations across all currencies.
func (s *MemoryRateStore) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, list := range s.byCurrency {
		n += len(list)
	}
	return n
}

func utcMidnight(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

func utcDayNumber(t time.Time) int64 {
	return utcMidnight(t).Unix() / 86400
}

func convertMinorWithRat(amountMinor int64, srcCurrency, dstCurrency string, rateRat *big.Rat) (int64, error) {
	srcDec, err := DecimalPlaces(srcCurrency)
	if err != nil {
		return 0, err
	}
	dstDec, err := DecimalPlaces(dstCurrency)
	if err != nil {
		return 0, err
	}
	if rateRat == nil || rateRat.Sign() <= 0 {
		return 0, ErrInvalidAmount
	}

	// dstMinor = srcMinor * rate * 10^dstDec / 10^srcDec
	val := new(big.Rat).SetInt64(amountMinor)
	val.Mul(val, rateRat)
	val.Mul(val, new(big.Rat).SetFrac(big.NewInt(pow10Int64(dstDec)), big.NewInt(pow10Int64(srcDec))))

	rounded := roundHalfAwayFromZero(val)
	return bigIntToSafeInt64(rounded)
}

func validateRateRecord(rec *RateEntry, expectedCurrency string, utcDay time.Time, maxAgeDays int) (*big.Rat, *time.Time, HoldReason) {
	if rec == nil {
		return nil, nil, ReasonMissingRate
	}
	actual, err := NormalizeCurrency(rec.Currency)
	if err != nil || actual != expectedCurrency || rec.Date.IsZero() {
		return nil, nil, ReasonInvalidStoredValue
	}
	rd := utcMidnight(rec.Date)
	ageDays := utcDayNumber(utcDay) - utcDayNumber(rd)
	if ageDays < 0 || ageDays > int64(maxAgeDays) {
		return nil, &rd, ReasonStaleRate
	}
	rat, ok := rateEntryRational(rec)
	if !ok {
		return nil, &rd, ReasonInvalidRate
	}
	return rat, &rd, ""
}

// ConvertMinorWithRate converts minor units from srcCurrency to dstCurrency
// using exact big.Rat arithmetic (half away from zero) with rate expressed as
// 1 major unit of srcCurrency = rate major units of dstCurrency.
func ConvertMinorWithRate(amountMinor int64, srcCurrency, dstCurrency string, rate float64) (int64, error) {
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 {
		return 0, ErrInvalidAmount
	}
	// Format rate cleanly via exact decimal shortest representation to avoid
	// binary float noise like 1.1 -> 1.1000000000000000888...
	rateRat, ok := new(big.Rat).SetString(strconv.FormatFloat(rate, 'g', -1, 64))
	if !ok || rateRat.Sign() <= 0 {
		return 0, ErrInvalidAmount
	}
	return convertMinorWithRat(amountMinor, srcCurrency, dstCurrency, rateRat)
}

// ConvertToUSD converts amountMinor in currency to USD cents using lookup and
// enforcing maxAgeDays staleness HOLD policy (defaults to MaxExchangeRateAgeDays = 7).
// It NEVER fabricates $0 for non-zero amounts when rates are missing or stale.
func ConvertToUSD(ctx context.Context, lookup RateLookup, amountMinor int64, currency string, txDate time.Time, maxAgeDays int) (USDConversionResult, error) {
	if maxAgeDays <= 0 {
		maxAgeDays = MaxExchangeRateAgeDays
	}
	upper, err := NormalizeCurrency(currency)
	if err != nil {
		return USDConversionResult{Status: StatusHold, Reason: ReasonMissingCurrency}, nil
	}
	if err := checkSafeInt(amountMinor); err != nil {
		return USDConversionResult{Status: StatusHold, Reason: ReasonInvalidAmount}, nil
	}
	if upper == "USD" {
		v := amountMinor
		return USDConversionResult{Status: StatusKnown, ValueInUSD: &v}, nil
	}
	if txDate.IsZero() {
		return USDConversionResult{Status: StatusHold, Reason: ReasonMissingTransactionDate}, nil
	}
	if amountMinor == 0 {
		var z int64
		return USDConversionResult{Status: StatusKnown, ValueInUSD: &z}, nil
	}
	if lookup == nil {
		return USDConversionResult{Status: StatusHold, Reason: ReasonMissingRate}, nil
	}

	utcDay := utcMidnight(txDate)
	rateRec, err := lookup.FindRateOnOrBefore(ctx, upper, utcDay)
	if err != nil {
		return USDConversionResult{}, err
	}
	rateRat, rd, reason := validateRateRecord(rateRec, upper, utcDay, maxAgeDays)
	if reason != "" {
		return USDConversionResult{Status: StatusHold, Reason: reason, RateDate: rd}, nil
	}

	usdCents, err := convertMinorWithRat(amountMinor, upper, "USD", rateRat)
	if err != nil {
		return USDConversionResult{Status: StatusHold, Reason: ReasonInvalidAmount, RateDate: rd}, nil
	}
	return USDConversionResult{Status: StatusKnown, ValueInUSD: &usdCents, RateDate: rd}, nil
}

type frankfurterRate struct {
	Date  string      `json:"date"`
	Base  string      `json:"base"`
	Quote string      `json:"quote"`
	Rate  json.Number `json:"rate"`
}

// ParseFrankfurterRates parses a Frankfurter v2 /rates JSON array, filtering
// non-ISO quote symbols (such as 4+ letter crypto codes), non-USD bases,
// out-of-range dates, and non-positive/non-finite quotes, and inverting
// 1 USD = X Quote into exact rational RateToUSD = 1 / X.
func ParseFrankfurterRates(raw []byte, from, to string) ([]RateEntry, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var list []frankfurterRate
	if err := dec.Decode(&list); err != nil {
		return nil, err
	}
	out := make([]RateEntry, 0, len(list))
	for _, r := range list {
		base := strings.ToUpper(strings.TrimSpace(r.Base))
		quote, err := NormalizeCurrency(r.Quote)
		if base != "USD" || err != nil || quote == "USD" {
			continue
		}
		if from != "" && r.Date < from {
			continue
		}
		if to != "" && r.Date > to {
			continue
		}
		qRat, ok := new(big.Rat).SetString(strings.TrimSpace(r.Rate.String()))
		if !ok || qRat.Sign() <= 0 {
			continue
		}
		d, err := time.Parse("2006-01-02", r.Date)
		if err != nil {
			continue
		}
		inv := new(big.Rat).Inv(qRat)
		invFloat, _ := inv.Float64()
		if math.IsNaN(invFloat) || math.IsInf(invFloat, 0) || invFloat <= 0 {
			continue
		}
		out = append(out, RateEntry{
			Date:           d.UTC(),
			Currency:       quote,
			RateToUSD:      invFloat,
			ExactRateToUSD: inv.RatString(),
		})
	}
	return out, nil
}

// FXConfig configures an FXClient.
type FXConfig struct {
	// BaseURL overrides DefaultFrankfurterURL.
	BaseURL string
	// MaxAgeDays overrides MaxExchangeRateAgeDays (default 7).
	MaxAgeDays int
	// HTTPClient overrides the default 30-second HTTP client.
	HTTPClient *http.Client
	// Store persists and looks up daily FX rates (defaults to an in-memory store).
	Store RateStore
	// Now overrides time.Now for deterministic testing.
	Now func() time.Time
}

// FXClient fetches Frankfurter v2 FX rates, persists them into a RateStore, and
// performs staleness-guarded conversions.
type FXClient struct {
	baseURL    string
	maxAgeDays int
	httpClient *http.Client
	store      RateStore
	now        func() time.Time
}

// NewFXClient constructs an FXClient with sane defaults.
func NewFXClient(cfg FXConfig) *FXClient {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = DefaultFrankfurterURL
	}
	maxAge := cfg.MaxAgeDays
	if maxAge <= 0 {
		maxAge = MaxExchangeRateAgeDays
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	store := cfg.Store
	if store == nil {
		store = NewMemoryRateStore()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &FXClient{
		baseURL:    base,
		maxAgeDays: maxAge,
		httpClient: hc,
		store:      store,
		now:        nowFn,
	}
}

// Store returns the underlying RateStore.
func (c *FXClient) Store() RateStore { return c.store }

// MaxAgeDays returns the active staleness HOLD threshold in UTC days.
func (c *FXClient) MaxAgeDays() int { return c.maxAgeDays }

// FetchRates downloads and parses Frankfurter v2 USD-base rates for [from, to] (YYYY-MM-DD).
func (c *FXClient) FetchRates(ctx context.Context, from, to string) ([]RateEntry, error) {
	start, startErr := time.Parse("2006-01-02", from)
	end, endErr := time.Parse("2006-01-02", to)
	if len(from) != 10 || len(to) != 10 || startErr != nil || endErr != nil || start.After(end) {
		return nil, errors.New("money: invalid FX rate date range (expected valid YYYY-MM-DD with from <= to)")
	}
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return nil, fmt.Errorf("money: invalid FX base URL: %w", err)
	}
	q := u.Query()
	q.Set("base", "USD")
	q.Set("from", from)
	q.Set("to", to)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("money: exchange-rate service returned HTTP %d", resp.StatusCode)
	}
	var payload json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("money: decode exchange-rate response: %w", err)
	}
	rows, err := ParseFrankfurterRates(payload, from, to)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errors.New("money: exchange-rate service returned no ISO observations")
	}
	return rows, nil
}

// RefreshRates fetches rates for [from, to] and persists new observations into the store.
func (c *FXClient) RefreshRates(ctx context.Context, from, to string) (observations int, inserted int, err error) {
	rows, err := c.FetchRates(ctx, from, to)
	if err != nil {
		return 0, 0, err
	}
	if c.store == nil {
		return len(rows), 0, nil
	}
	ins, err := c.store.SaveRates(ctx, rows)
	return len(rows), ins, err
}

// RefreshRecentRates refreshes the most recent lookbackDays (defaults to MaxAgeDays = 7).
func (c *FXClient) RefreshRecentRates(ctx context.Context, lookbackDays int) (observations int, inserted int, err error) {
	if lookbackDays <= 0 {
		lookbackDays = c.maxAgeDays
	}
	today := c.now().UTC()
	from := today.AddDate(0, 0, -lookbackDays)
	return c.RefreshRates(ctx, from.Format("2006-01-02"), today.Format("2006-01-02"))
}

// ConvertToUSD converts amountMinor in currency to USD cents using the client's
// RateStore and staleness HOLD policy.
func (c *FXClient) ConvertToUSD(ctx context.Context, amountMinor int64, currency string, txDate time.Time) (USDConversionResult, error) {
	return ConvertToUSD(ctx, c.store, amountMinor, currency, txDate, c.maxAgeDays)
}

// Convert converts an Amount into targetCurrency via USD pivot, enforcing the
// staleness HOLD policy on every required FX leg.
func (c *FXClient) Convert(ctx context.Context, amt Amount, targetCurrency string, txDate time.Time) (ConversionResult, error) {
	src, err := NormalizeCurrency(amt.Currency)
	if err != nil {
		return ConversionResult{Status: StatusHold, Reason: ReasonMissingCurrency}, nil
	}
	dst, err := NormalizeCurrency(targetCurrency)
	if err != nil {
		return ConversionResult{Status: StatusHold, Reason: ReasonMissingCurrency}, nil
	}
	if err := checkSafeInt(amt.Minor); err != nil {
		return ConversionResult{Status: StatusHold, Reason: ReasonInvalidAmount}, nil
	}
	if src == dst {
		out := Amount{Minor: amt.Minor, Currency: dst}
		return ConversionResult{Status: StatusKnown, Amount: &out}, nil
	}
	if txDate.IsZero() {
		return ConversionResult{Status: StatusHold, Reason: ReasonMissingTransactionDate}, nil
	}
	if amt.Minor == 0 {
		out := Amount{Minor: 0, Currency: dst}
		return ConversionResult{Status: StatusKnown, Amount: &out}, nil
	}
	if dst == "USD" {
		res, err := c.ConvertToUSD(ctx, amt.Minor, src, txDate)
		if err != nil {
			return ConversionResult{}, err
		}
		if !res.IsKnown() {
			return ConversionResult{Status: StatusHold, Reason: res.Reason, RateDate: res.RateDate}, nil
		}
		out := Amount{Minor: *res.ValueInUSD, Currency: "USD"}
		return ConversionResult{Status: StatusKnown, Amount: &out, RateDate: res.RateDate}, nil
	}

	utcDay := utcMidnight(txDate)
	resolveRate := func(code string) (*big.Rat, *time.Time, HoldReason, error) {
		if code == "USD" {
			return big.NewRat(1, 1), nil, "", nil
		}
		if c.store == nil {
			return nil, nil, ReasonMissingRate, nil
		}
		rec, err := c.store.FindRateOnOrBefore(ctx, code, utcDay)
		if err != nil {
			return nil, nil, "", err
		}
		rat, rd, reason := validateRateRecord(rec, code, utcDay, c.maxAgeDays)
		if reason != "" {
			return nil, rd, reason, nil
		}
		return rat, rd, "", nil
	}

	srcRat, srcDate, srcReason, err := resolveRate(src)
	if err != nil {
		return ConversionResult{}, err
	}
	if srcReason != "" {
		return ConversionResult{Status: StatusHold, Reason: srcReason, RateDate: srcDate}, nil
	}
	dstRat, dstDate, dstReason, err := resolveRate(dst)
	if err != nil {
		return ConversionResult{}, err
	}
	if dstReason != "" {
		return ConversionResult{Status: StatusHold, Reason: dstReason, RateDate: dstDate}, nil
	}

	// Exact rational cross rate: (srcToUSD / dstToUSD)
	crossRat := new(big.Rat).Quo(srcRat, dstRat)
	minor, err := convertMinorWithRat(amt.Minor, src, dst, crossRat)
	if err != nil {
		return ConversionResult{Status: StatusHold, Reason: ReasonInvalidAmount}, nil
	}
	outDate := dstDate
	if srcDate != nil && (outDate == nil || srcDate.Before(*outDate)) {
		outDate = srcDate
	}
	out := Amount{Minor: minor, Currency: dst}
	return ConversionResult{Status: StatusKnown, Amount: &out, RateDate: outDate}, nil
}

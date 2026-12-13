// Package money provides ISO 4217 decimal-safe integer money arithmetic and
// formatting, a Frankfurter v2 FX client with explicit 7-day staleness HOLD
// policy, normalized multi-provider payment RevenueState helpers, and Laravel
// for Go package integration.
package money

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// MaxSafeInt matches IEEE-754 double / JS Number.MAX_SAFE_INTEGER (2^53 - 1)
// so minor-unit values remain lossless across JSON APIs and frontends.
const MaxSafeInt = int64(1)<<53 - 1

var (
	// ErrInvalidCurrency indicates a currency code is not a 3-letter ISO 4217 code.
	ErrInvalidCurrency = errors.New("money: invalid currency code")
	// ErrInvalidAmount indicates an amount cannot be parsed or is non-finite.
	ErrInvalidAmount = errors.New("money: invalid monetary amount")
	// ErrPrecisionOverflow indicates an integer minor-unit result exceeds safe bounds.
	ErrPrecisionOverflow = errors.New("money: monetary amount exceeds safe precision")
	// ErrCurrencyMismatch indicates an operation attempted to combine differing currencies.
	ErrCurrencyMismatch = errors.New("money: currency mismatch")
	// ErrInvalidAllocation indicates invalid split count or allocation weights.
	ErrInvalidAllocation = errors.New("money: invalid allocation")
	// ErrDivisionByZero indicates a zero denominator in ratio multiplication.
	ErrDivisionByZero = errors.New("money: division by zero")
)

var (
	decimalAmtRE = regexp.MustCompile(`^(-?)(\d+)(?:\.(\d+))?$`)

	// iso4217Decimals maps active ISO 4217 monetary currency codes to their
	// minor-unit decimal exponents (0, 2, 3, or 4). Non-monetary codes (e.g.
	// precious metals XAU/XAG, test XTS, none XXX) and nonexistent/crypto codes
	// are intentionally excluded.
	iso4217Decimals = map[string]int{
		"AED": 2, "AFN": 2, "ALL": 2, "AMD": 2, "ANG": 2, "AOA": 2, "ARS": 2, "AUD": 2,
		"AWG": 2, "AZN": 2, "BAM": 2, "BBD": 2, "BDT": 2, "BGN": 2, "BHD": 3, "BIF": 0,
		"BMD": 2, "BND": 2, "BOB": 2, "BOV": 2, "BRL": 2, "BSD": 2, "BTN": 2, "BWP": 2,
		"BYN": 2, "BZD": 2, "CAD": 2, "CDF": 2, "CHE": 2, "CHF": 2, "CHW": 2, "CLF": 4,
		"CLP": 0, "CNY": 2, "COP": 2, "COU": 2, "CRC": 2, "CUP": 2, "CVE": 2, "CZK": 2,
		"DJF": 0, "DKK": 2, "DOP": 2, "DZD": 2, "EGP": 2, "ERN": 2, "ETB": 2, "EUR": 2,
		"FJD": 2, "FKP": 2, "GBP": 2, "GEL": 2, "GHS": 2, "GIP": 2, "GMD": 2, "GNF": 0,
		"GTQ": 2, "GYD": 2, "HKD": 2, "HNL": 2, "HTG": 2, "HUF": 2, "IDR": 2, "ILS": 2,
		"INR": 2, "IQD": 3, "IRR": 2, "ISK": 0, "JMD": 2, "JOD": 3, "JPY": 0, "KES": 2,
		"KGS": 2, "KHR": 2, "KMF": 0, "KPW": 2, "KRW": 0, "KWD": 3, "KYD": 2, "KZT": 2,
		"LAK": 2, "LBP": 2, "LKR": 2, "LRD": 2, "LSL": 2, "LYD": 3, "MAD": 2, "MDL": 2,
		"MGA": 2, "MKD": 2, "MMK": 2, "MNT": 2, "MOP": 2, "MRU": 2, "MUR": 2, "MVR": 2,
		"MWK": 2, "MXN": 2, "MXV": 2, "MYR": 2, "MZN": 2, "NAD": 2, "NGN": 2, "NIO": 2,
		"NOK": 2, "NPR": 2, "NZD": 2, "OMR": 3, "PAB": 2, "PEN": 2, "PGK": 2, "PHP": 2,
		"PKR": 2, "PLN": 2, "PYG": 0, "QAR": 2, "RON": 2, "RSD": 2, "RUB": 2, "RWF": 0,
		"SAR": 2, "SBD": 2, "SCR": 2, "SDG": 2, "SEK": 2, "SGD": 2, "SHP": 2, "SLE": 2,
		"SOS": 2, "SRD": 2, "SSP": 2, "STN": 2, "SVC": 2, "SYP": 2, "SZL": 2, "THB": 2,
		"TJS": 2, "TMT": 2, "TND": 3, "TOP": 2, "TRY": 2, "TTD": 2, "TWD": 2, "TZS": 2,
		"UAH": 2, "UGX": 0, "USD": 2, "USN": 2, "UYI": 0, "UYU": 2, "UYW": 4, "UZS": 2,
		"VED": 2, "VES": 2, "VND": 0, "VUV": 0, "WST": 2, "XAF": 0, "XCD": 2, "XCG": 2,
		"XOF": 0, "XPF": 0, "YER": 2, "ZAR": 2, "ZMW": 2, "ZWG": 2,
	}

	currencySymbols = map[string]string{
		"USD": "$",
		"EUR": "€",
		"GBP": "£",
		"JPY": "¥",
		"CNY": "¥",
		"KRW": "₩",
		"INR": "₹",
		"TRY": "₺",
		"RUB": "₽",
		"BRL": "R$",
		"CAD": "CA$",
		"AUD": "A$",
		"NZD": "NZ$",
		"HKD": "HK$",
		"SGD": "S$",
		"CHF": "CHF ",
		"SEK": "kr ",
		"NOK": "kr ",
		"DKK": "kr ",
		"PLN": "zł ",
		"MXN": "MX$",
		"ZAR": "R ",
		"ILS": "₪",
		"PHP": "₱",
		"THB": "฿",
		"VND": "₫",
		"UAH": "₴",
		"NGN": "₦",
	}
)

// NormalizeCurrency validates and normalizes a 3-letter ISO 4217 currency code.
func NormalizeCurrency(currency string) (string, error) {
	code := strings.ToUpper(strings.TrimSpace(currency))
	if _, ok := iso4217Decimals[code]; !ok {
		return "", fmt.Errorf("%w: %q", ErrInvalidCurrency, currency)
	}
	return code, nil
}

// DecimalPlaces returns the exact ISO 4217 minor-unit exponent for currency
// (0 for JPY/KRW/etc., 3 for KWD/BHD/etc., 4 for CLF/UYW, 2 otherwise).
func DecimalPlaces(currency string) (int, error) {
	code, err := NormalizeCurrency(currency)
	if err != nil {
		return 0, err
	}
	return iso4217Decimals[code], nil
}

// GetDecimalPlaces is an alias for DecimalPlaces.
func GetDecimalPlaces(currency string) (int, error) {
	return DecimalPlaces(currency)
}

// IsZeroDecimal reports whether currency has 0 minor-unit decimal places.
func IsZeroDecimal(currency string) bool {
	places, err := DecimalPlaces(currency)
	return err == nil && places == 0
}

func pow10Int64(places int) int64 {
	var p int64 = 1
	for i := 0; i < places; i++ {
		p *= 10
	}
	return p
}

func checkSafeInt(v int64) error {
	if v > MaxSafeInt || v < -MaxSafeInt {
		return ErrPrecisionOverflow
	}
	return nil
}

func bigIntToSafeInt64(v *big.Int) (int64, error) {
	if !v.IsInt64() {
		return 0, ErrPrecisionOverflow
	}
	n := v.Int64()
	if err := checkSafeInt(n); err != nil {
		return 0, err
	}
	return n, nil
}

// roundHalfAwayFromZero rounds a rational num/den to the nearest integer,
// rounding exact halves (.5) away from zero.
func roundHalfAwayFromZero(r *big.Rat) *big.Int {
	num := new(big.Int).Set(r.Num())
	den := new(big.Int).Set(r.Denom())
	neg := num.Sign() < 0
	if neg {
		num.Neg(num)
	}
	q, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	// Compare 2*rem >= den
	twiceRem := new(big.Int).Lsh(rem, 1)
	if twiceRem.Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	if neg {
		q.Neg(q)
	}
	return q
}

// MinorToMajor converts minor units to a float64 major-unit representation.
func MinorToMajor(amount int64, currency string) (float64, error) {
	places, err := DecimalPlaces(currency)
	if err != nil {
		return 0, err
	}
	return float64(amount) / math.Pow10(places), nil
}

// MinorToDecimalString formats minor units into an exact canonical decimal string
// using pure integer arithmetic (zero float drift), e.g. 1999 USD -> "19.99",
// 1000 JPY -> "1000", -5 KWD -> "-0.005".
func MinorToDecimalString(amount int64, currency string) (string, error) {
	places, err := DecimalPlaces(currency)
	if err != nil {
		return "", err
	}
	neg := amount < 0
	abs := new(big.Int).SetInt64(amount)
	if neg {
		abs.Neg(abs)
	}
	prefix := ""
	if neg {
		prefix = "-"
	}
	if places == 0 {
		return prefix + abs.String(), nil
	}
	scale := big.NewInt(pow10Int64(places))
	whole, frac := new(big.Int).QuoRem(abs, scale, new(big.Int))
	fracStr := frac.String()
	if len(fracStr) < places {
		fracStr = strings.Repeat("0", places-len(fracStr)) + fracStr
	}
	return prefix + whole.String() + "." + fracStr, nil
}

// MajorToMinor parses a decimal amount string into integer minor units using
// exact big.Int arithmetic with half-away-from-zero rounding (no float drift).
func MajorToMinor(amount string, currency string) (int64, error) {
	places, err := DecimalPlaces(currency)
	if err != nil {
		return 0, err
	}
	text := strings.TrimSpace(amount)
	match := decimalAmtRE.FindStringSubmatch(text)
	if match == nil {
		return 0, fmt.Errorf("%w: %q", ErrInvalidAmount, amount)
	}
	neg := match[1] == "-"
	intPart := match[2]
	fracPart := match[3]

	for len(fracPart) < places+1 {
		fracPart += "0"
	}

	whole, ok := new(big.Int).SetString(intPart, 10)
	if !ok {
		return 0, fmt.Errorf("%w: %q", ErrInvalidAmount, amount)
	}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(places)), nil)
	units := new(big.Int).Mul(whole, scale)

	if places > 0 {
		fracUnits, ok := new(big.Int).SetString(fracPart[:places], 10)
		if !ok {
			return 0, fmt.Errorf("%w: %q", ErrInvalidAmount, amount)
		}
		units.Add(units, fracUnits)
	}
	if fracPart[places] >= '5' {
		units.Add(units, big.NewInt(1))
	}
	if neg {
		units.Neg(units)
	}
	return bigIntToSafeInt64(units)
}

// MajorFloatToMinor converts a finite float64 major amount into integer minor units
// via exact shortest-representation decimal formatting.
func MajorFloatToMinor(amount float64, currency string) (int64, error) {
	if math.IsNaN(amount) || math.IsInf(amount, 0) {
		return 0, ErrInvalidAmount
	}
	text := strconv.FormatFloat(amount, 'f', -1, 64)
	if text == "-0" {
		text = "0"
	}
	return MajorToMinor(text, currency)
}

// FormatMinor formats minor units with currency symbol (or ISO code prefix) and
// thousands grouping, e.g. 1999 USD -> "$19.99", 1000 JPY -> "¥1,000", 12345 KWD -> "KWD 12.345".
func FormatMinor(amount int64, currency string) (string, error) {
	m, err := NewAmount(amount, currency)
	if err != nil {
		return "", err
	}
	return m.Format(), nil
}

// Amount represents an immutable integer minor-unit monetary value paired with
// its normalized ISO 4217 currency code.
type Amount struct {
	Minor    int64  `json:"minor"`
	Currency string `json:"currency"`
}

// Validate verifies that a holds a valid ISO 4217 currency and a safe-integer minor value.
func (a Amount) Validate() error {
	if _, err := NormalizeCurrency(a.Currency); err != nil {
		return err
	}
	return checkSafeInt(a.Minor)
}

// UnmarshalJSON enforces currency normalization and MaxSafeInt bounds when decoding JSON.
func (a *Amount) UnmarshalJSON(data []byte) error {
	var wire struct {
		Minor    int64  `json:"minor"`
		Currency string `json:"currency"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	validated, err := NewAmount(wire.Minor, wire.Currency)
	if err != nil {
		return err
	}
	*a = validated
	return nil
}

// NewAmount constructs a validated Amount in minor units.
func NewAmount(minor int64, currency string) (Amount, error) {
	code, err := NormalizeCurrency(currency)
	if err != nil {
		return Amount{}, err
	}
	if err := checkSafeInt(minor); err != nil {
		return Amount{}, err
	}
	return Amount{Minor: minor, Currency: code}, nil
}

// ParseAmount parses a major-unit decimal string into an Amount.
func ParseAmount(major string, currency string) (Amount, error) {
	code, err := NormalizeCurrency(currency)
	if err != nil {
		return Amount{}, err
	}
	minor, err := MajorToMinor(major, code)
	if err != nil {
		return Amount{}, err
	}
	return Amount{Minor: minor, Currency: code}, nil
}

// MustAmount constructs an Amount and panics on invalid currency or overflow.
func MustAmount(minor int64, currency string) Amount {
	a, err := NewAmount(minor, currency)
	if err != nil {
		panic(err)
	}
	return a
}

// IsZero reports whether the amount is zero.
func (a Amount) IsZero() bool { return a.Minor == 0 }

// IsPositive reports whether the amount is strictly greater than zero.
func (a Amount) IsPositive() bool { return a.Minor > 0 }

// IsNegative reports whether the amount is strictly less than zero.
func (a Amount) IsNegative() bool { return a.Minor < 0 }

// Neg returns the negated amount.
func (a Amount) Neg() Amount {
	return Amount{Minor: -a.Minor, Currency: a.Currency}
}

// Abs returns the absolute value of the amount.
func (a Amount) Abs() Amount {
	if a.Minor < 0 {
		return Amount{Minor: -a.Minor, Currency: a.Currency}
	}
	return a
}

// Add adds two amounts of the same currency with overflow checking.
func (a Amount) Add(other Amount) (Amount, error) {
	c1, err := NormalizeCurrency(a.Currency)
	if err != nil {
		return Amount{}, err
	}
	c2, err := NormalizeCurrency(other.Currency)
	if err != nil {
		return Amount{}, err
	}
	if err := checkSafeInt(a.Minor); err != nil {
		return Amount{}, err
	}
	if err := checkSafeInt(other.Minor); err != nil {
		return Amount{}, err
	}
	if c1 != c2 {
		return Amount{}, fmt.Errorf("%w: %s vs %s", ErrCurrencyMismatch, c1, c2)
	}
	sum := new(big.Int).Add(big.NewInt(a.Minor), big.NewInt(other.Minor))
	minor, err := bigIntToSafeInt64(sum)
	if err != nil {
		return Amount{}, err
	}
	return Amount{Minor: minor, Currency: c1}, nil
}

// Sub subtracts other from a for matching currencies with overflow checking.
func (a Amount) Sub(other Amount) (Amount, error) {
	c1, err := NormalizeCurrency(a.Currency)
	if err != nil {
		return Amount{}, err
	}
	c2, err := NormalizeCurrency(other.Currency)
	if err != nil {
		return Amount{}, err
	}
	if err := checkSafeInt(a.Minor); err != nil {
		return Amount{}, err
	}
	if err := checkSafeInt(other.Minor); err != nil {
		return Amount{}, err
	}
	if c1 != c2 {
		return Amount{}, fmt.Errorf("%w: %s vs %s", ErrCurrencyMismatch, c1, c2)
	}
	diff := new(big.Int).Sub(big.NewInt(a.Minor), big.NewInt(other.Minor))
	minor, err := bigIntToSafeInt64(diff)
	if err != nil {
		return Amount{}, err
	}
	return Amount{Minor: minor, Currency: c1}, nil
}

// MultiplyRatio multiplies the amount by exact rational num/den using big.Rat
// with half-away-from-zero rounding (zero float drift).
func (a Amount) MultiplyRatio(num, den int64) (Amount, error) {
	code, err := NormalizeCurrency(a.Currency)
	if err != nil {
		return Amount{}, err
	}
	if err := checkSafeInt(a.Minor); err != nil {
		return Amount{}, err
	}
	if den == 0 {
		return Amount{}, ErrDivisionByZero
	}
	prod := new(big.Rat).Mul(big.NewRat(a.Minor, 1), big.NewRat(num, den))
	minor, err := bigIntToSafeInt64(roundHalfAwayFromZero(prod))
	if err != nil {
		return Amount{}, err
	}
	return Amount{Minor: minor, Currency: code}, nil
}

// MultiplyBasisPoints applies an integer basis-points multiplier (10000 = 100%,
// e.g. 290 = 2.90%) using exact rational math.
func (a Amount) MultiplyBasisPoints(bps int64) (Amount, error) {
	return a.MultiplyRatio(bps, 10000)
}

// Split divides a into n parts as evenly as possible, distributing any remainder
// minor units sequentially from index 0 so the sum of parts ALWAYS equals a.Minor.
func (a Amount) Split(n int) ([]Amount, error) {
	code, err := NormalizeCurrency(a.Currency)
	if err != nil {
		return nil, err
	}
	if err := checkSafeInt(a.Minor); err != nil {
		return nil, err
	}
	if n <= 0 {
		return nil, fmt.Errorf("%w: split count must be positive", ErrInvalidAllocation)
	}
	neg := a.Minor < 0
	absTotal := a.Minor
	if neg {
		absTotal = -absTotal
	}
	q := absTotal / int64(n)
	rem := int(absTotal % int64(n))

	out := make([]Amount, n)
	for i := 0; i < n; i++ {
		v := q
		if i < rem {
			v++
		}
		if neg {
			v = -v
		}
		out[i] = Amount{Minor: v, Currency: code}
	}
	return out, nil
}

// Allocate partitions a according to non-negative integer weights using exact
// integer arithmetic so the sum of returned amounts ALWAYS equals a.Minor with
// zero float drift or lost pennies. Remainder minor units are distributed one
// by one to the buckets with largest fractional remainders (ties broken by
// earlier index), matching standard accounting allocation.
func (a Amount) Allocate(weights ...int64) ([]Amount, error) {
	code, err := NormalizeCurrency(a.Currency)
	if err != nil {
		return nil, err
	}
	if err := checkSafeInt(a.Minor); err != nil {
		return nil, err
	}
	if len(weights) == 0 {
		return nil, fmt.Errorf("%w: at least one weight is required", ErrInvalidAllocation)
	}
	totalWeight := new(big.Int)
	for _, w := range weights {
		if w < 0 {
			return nil, fmt.Errorf("%w: negative weight %d", ErrInvalidAllocation, w)
		}
		totalWeight.Add(totalWeight, big.NewInt(w))
	}
	if totalWeight.Sign() <= 0 {
		return nil, fmt.Errorf("%w: sum of weights must be positive", ErrInvalidAllocation)
	}

	neg := a.Minor < 0
	absTotal := new(big.Int).SetInt64(a.Minor)
	if neg {
		absTotal.Neg(absTotal)
	}

	out := make([]Amount, len(weights))
	rems := make([]*big.Int, len(weights))
	distributed := new(big.Int)
	eligible := make([]int, 0, len(weights))

	for i, w := range weights {
		if w == 0 {
			out[i] = Amount{Minor: 0, Currency: code}
			continue
		}
		prod := new(big.Int).Mul(absTotal, big.NewInt(w))
		q, rem := new(big.Int).QuoRem(prod, totalWeight, new(big.Int))
		distributed.Add(distributed, q)
		out[i] = Amount{Minor: q.Int64(), Currency: code}
		rems[i] = rem
		eligible = append(eligible, i)
	}

	leftover := int(new(big.Int).Sub(absTotal, distributed).Int64())
	if leftover > 0 {
		sort.Slice(eligible, func(a, b int) bool {
			ia, ib := eligible[a], eligible[b]
			cmp := rems[ia].Cmp(rems[ib])
			if cmp != 0 {
				return cmp > 0
			}
			return ia < ib
		})
		for k := 0; k < leftover && k < len(eligible); k++ {
			out[eligible[k]].Minor++
		}
	}

	if neg {
		for i := range out {
			out[i].Minor = -out[i].Minor
		}
	}
	return out, nil
}

// DecimalString returns the exact decimal representation without symbol or grouping.
func (a Amount) DecimalString() string {
	s, err := MinorToDecimalString(a.Minor, a.Currency)
	if err != nil {
		return strconv.FormatInt(a.Minor, 10)
	}
	return s
}

// Format formats the amount with its currency symbol (or ISO code) and thousands
// separators, e.g. "$1,234.56", "-€42.50", "¥1,000", "KWD 12.345".
func (a Amount) Format() string {
	code, err := NormalizeCurrency(a.Currency)
	if err != nil {
		return strconv.FormatInt(a.Minor, 10)
	}
	dec, _ := MinorToDecimalString(a.Minor, code)
	neg := strings.HasPrefix(dec, "-")
	if neg {
		dec = dec[1:]
	}
	intPart, fracPart, hasDot := strings.Cut(dec, ".")
	grouped := addThousandsCommas(intPart)
	formatted := grouped
	if hasDot {
		formatted += "." + fracPart
	}
	sym, ok := currencySymbols[code]
	if !ok {
		sym = code + " "
	}
	if neg {
		return "-" + sym + formatted
	}
	return sym + formatted
}

// FormatCode formats the amount using its ISO code, e.g. "USD 19.99" or "-EUR 42.50".
func (a Amount) FormatCode() string {
	code, err := NormalizeCurrency(a.Currency)
	if err != nil {
		return strconv.FormatInt(a.Minor, 10)
	}
	dec, _ := MinorToDecimalString(a.Minor, code)
	if strings.HasPrefix(dec, "-") {
		return "-" + code + " " + dec[1:]
	}
	return code + " " + dec
}

// String implements fmt.Stringer using FormatCode.
func (a Amount) String() string {
	return a.FormatCode()
}

func addThousandsCommas(digits string) string {
	n := len(digits)
	if n <= 3 {
		return digits
	}
	var b strings.Builder
	b.Grow(n + (n-1)/3)
	first := n % 3
	if first == 0 {
		first = 3
	}
	b.WriteString(digits[:first])
	for i := first; i < n; i += 3 {
		b.WriteByte(',')
		b.WriteString(digits[i : i+3])
	}
	return b.String()
}

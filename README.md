# laravel-go-money

[![Go Reference](https://pkg.go.dev/badge/github.com/kitze/laravel-go-money.svg)](https://pkg.go.dev/github.com/kitze/laravel-go-money)
[![Go](https://img.shields.io/badge/Go-1.27+-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

ISO 4217 decimal-safe integer money math, Frankfurter v2 FX client with explicit 7-day staleness `HOLD` policy (never fabricates `$0`), and normalized multi-provider payment `RevenueState` helpers for Go and Laravel for Go.

Built for [Laravel for Go (`go.laravel.com`)](https://go.laravel.com).

## Installation

```bash
go get github.com/kitze/laravel-go-money
```

## Key Features

- **Decimal-safe integer arithmetic (`Amount`):** Exact `math/big` parsing, rounding (half away from zero), rational scaling (`MultiplyRatio`, `MultiplyBasisPoints`), penny-perfect `Split`/`Allocate`, and formatting across zero-decimal (`JPY`, `KRW`, `VND`), 2-decimal (`USD`, `EUR`, `GBP`), 3-decimal (`KWD`, `BHD`), and 4-decimal (`CLF`, `UYW`) ISO 4217 currencies.
- **Frankfurter v2 FX fetcher (`FXClient`):** Fetches USD-base daily rates, filters non-ISO/crypto quotes (e.g. `USDC`), inverts rates to `RateToUSD`, and persists idempotently into any `RateStore` (built-in thread-safe `MemoryRateStore` included).
- **Explicit 7-day staleness `HOLD` policy:** Missing or stale (>7 UTC days) exchange rates return `StatusHold` with a concrete `HoldReason` (`MISSING_RATE`, `STALE_RATE`, etc.) and `nil` amount — never fabricating `$0`.
- **Normalized `RevenueState`:** Uniform `pending` / `paid` / `partially_refunded` / `refunded` / `disputed` / `failed` state normalizers for Stripe, Lemon Squeezy, Polar, and Paddle plus `NetRevenueAmount`.
- **Laravel for Go integration:** Drop-in `money.New(...)` package registering `*money.FXClient` into the service container (`money.FXClientFrom(ctx)`).

## Quick Start

### Integer Money Math & Allocation

```go
package main

import (
	"fmt"

	"github.com/kitze/laravel-go-money"
)

func main() {
	price, _ := money.ParseAmount("19.99", "usd")
	fmt.Println(price.Minor)    // 1999
	fmt.Println(price.Format()) // $19.99

	// Penny-perfect split (sum always equals original minor units)
	parts, _ := money.MustAmount(100, "USD").Split(3)
	// parts -> [$0.34, $0.33, $0.33]
	fmt.Println(parts)
}
```

### Frankfurter v2 FX + 7-Day Staleness `HOLD` Policy

```go
fx := money.NewFXClient(money.FXConfig{
	MaxAgeDays: money.MaxExchangeRateAgeDays, // 7 days
})

_, _, _ = fx.RefreshRecentRates(ctx, 7)

res, _ := fx.ConvertToUSD(ctx, 1000, "EUR", time.Now().UTC())
if res.IsKnown() {
	fmt.Printf("USD cents: %d\n", *res.ValueInUSD)
} else if res.IsHeld() {
	// Never fabricated as $0 — handle explicitly (e.g. queue retry or mark unknown)
	fmt.Printf("Held: %s\n", res.Reason)
}
```

### Laravel for Go Integration

```go
package bootstrap

import (
	"github.com/kitze/laravel-go-money"
	laravel "go.laravel.com"
)

func Options() laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{
			money.New(func(cfg *money.Config) {
				cfg.MaxRateAgeDays = 7
			}),
		},
	}
}

// Retrieve inside any handler:
// fx := money.FXClientFrom(r.Context())
```

## API Overview

| Area | Exports |
| --- | --- |
| ISO 4217 & Math | `NormalizeCurrency`, `DecimalPlaces`, `IsZeroDecimal`, `MajorToMinor`, `MajorFloatToMinor`, `MinorToMajor`, `MinorToDecimalString`, `FormatMinor`, `NewAmount`, `ParseAmount`, `MustAmount`, `Amount` (`Add`, `Sub`, `MultiplyRatio`, `MultiplyBasisPoints`, `Split`, `Allocate`, `Format`, `FormatCode`) |
| FX & Staleness `HOLD` | `FXClient`, `FXConfig`, `RateStore`, `RateLookup`, `MemoryRateStore`, `ParseFrankfurterRates`, `ConvertMinorWithRate`, `ConvertToUSD`, `StatusKnown`, `StatusHold`, `MaxExchangeRateAgeDays` |
| Revenue Lifecycle | `RevenueState`, `RevenueSnapshot`, `CountedStates`, `StripeRevenueState`, `LemonSqueezyRevenueState`, `PolarRevenueState`, `PaddleRevenueState`, `NetRevenueAmount` |
| Laravel Package | `New`, `Package`, `Config`, `From`, `FXClientFrom` |

## Verification

```bash
go vet ./...
go test -race -count=1 ./...
```

## License

MIT — see [LICENSE](LICENSE).

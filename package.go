package money

import (
	"context"
	"net/http"
	"strings"
	"time"

	laravel "go.laravel.com"
)

// Config configures the Laravel for Go money package and FX client.
type Config struct {
	// FrankfurterBaseURL overrides the Frankfurter v2 endpoint (env: FX_API_BASE_URL).
	FrankfurterBaseURL string
	// MaxRateAgeDays sets the staleness HOLD threshold in UTC days (env: FX_MAX_RATE_AGE_DAYS, default: 7).
	MaxRateAgeDays int
	// HTTPClient optionally overrides the default HTTP client used by FXClient.
	HTTPClient *http.Client
	// RateStore optionally replaces the default in-memory RateStore (e.g. Postgres).
	RateStore RateStore
	// Now optionally overrides time.Now for testing.
	Now func() time.Time
}

// Package integrates *FXClient into a Laravel for Go application.
type Package struct {
	configure []func(*Config)
	cfg       Config
	fx        *FXClient
}

// New creates a new money Laravel package.
func New(configure ...func(*Config)) *Package {
	return &Package{configure: configure}
}

// Register installs the money package and registers *Package and *FXClient in
// the Laravel service container.
func (p *Package) Register(app *laravel.Registrar) error {
	env := app.Env()
	cfg := Config{
		FrankfurterBaseURL: firstNonEmpty(
			env.String("FX_API_BASE_URL", ""),
			env.String("FRANKFURTER_API_URL", ""),
			DefaultFrankfurterURL,
		),
		MaxRateAgeDays: env.Int("FX_MAX_RATE_AGE_DAYS", MaxExchangeRateAgeDays),
	}
	for _, fn := range p.configure {
		if fn != nil {
			fn(&cfg)
		}
	}
	if cfg.MaxRateAgeDays <= 0 {
		cfg.MaxRateAgeDays = MaxExchangeRateAgeDays
	}

	p.fx = NewFXClient(FXConfig{
		BaseURL:    cfg.FrankfurterBaseURL,
		MaxAgeDays: cfg.MaxRateAgeDays,
		HTTPClient: cfg.HTTPClient,
		Store:      cfg.RateStore,
		Now:        cfg.Now,
	})
	p.cfg = Config{
		FrankfurterBaseURL: p.fx.baseURL,
		MaxRateAgeDays:     p.fx.maxAgeDays,
		HTTPClient:         p.fx.httpClient,
		RateStore:          p.fx.store,
		Now:                p.fx.now,
	}

	app.Services(p)
	app.Services(p.fx)
	return nil
}

// FXClient returns the registered *FXClient.
func (p *Package) FXClient() *FXClient { return p.fx }

// Config returns the active package configuration.
func (p *Package) Config() Config { return p.cfg }

// From returns the registered *Package from ctx.
func From(ctx context.Context) *Package {
	return laravel.ServicesOf[*Package](ctx)
}

// FXClientFrom returns the registered *FXClient from ctx.
func FXClientFrom(ctx context.Context) *FXClient {
	return laravel.ServicesOf[*FXClient](ctx)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

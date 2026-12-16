package otel

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/durandom/token-burn/internal/forecast"
	usageprovider "github.com/durandom/token-burn/internal/provider"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
)

const (
	MetricCreditSecondsToNextExpiry     = "token_burn_credit_seconds_to_next_expiry"
	MetricCreditAmountExpiring          = "token_burn_credit_amount_expiring"
	MetricAPICreditBalance              = "token_burn_api_credit_balance"
	MetricOverageCreditsBalance         = "token_burn_overage_credits_balance"
	MetricOverageCreditsHasCredits      = "token_burn_overage_credits_has_credits"
	MetricOverageCreditsUnlimited       = "token_burn_overage_credits_unlimited"
	MetricOverageLimitReached           = "token_burn_overage_limit_reached"
	MetricResetsLastUsedUnixSeconds     = "token_burn_resets_last_used_unix_seconds"
	MetricResetsAvailable               = "token_burn_resets_available"
	MetricResetsSecondsToNextExpiry     = "token_burn_resets_seconds_to_next_expiry"
	MetricUsageUsedPercent              = "token_burn_usage_used_percent"
	MetricUsageRemainingPercent         = "token_burn_usage_remaining_percent"
	MetricUsageResetUnixSeconds         = "token_burn_usage_reset_unix_seconds"
	MetricUsageSecondsToReset           = "token_burn_usage_seconds_to_reset"
	MetricUsageWindowSeconds            = "token_burn_usage_window_seconds"
	MetricForecastBurnRatePercentPerHr  = "token_burn_forecast_burn_rate_percent_per_hour"
	MetricForecastProjectedResetPercent = "token_burn_forecast_projected_reset_percent"
	MetricForecastEstimated90Unix       = "token_burn_forecast_estimated_90_unix_seconds"
	MetricForecastEstimated100Unix      = "token_burn_forecast_estimated_100_unix_seconds"
	MetricForecastConfidence            = "token_burn_forecast_confidence"
	MetricPollRunsTotal                 = "token_burn_poll_runs_total"
	MetricPollErrorsTotal               = "token_burn_poll_errors_total"
)

type Config struct {
	Endpoint       string
	ExportInterval time.Duration
	ServiceVersion string
}

type Recorder interface {
	RecordGauge(ctx context.Context, name string, value float64, attrs ...attribute.KeyValue)
	AddCounter(ctx context.Context, name string, value int64, attrs ...attribute.KeyValue)
}

type accountGaugeCleaner interface {
	clearAccountGauges(providerName, accountID string)
	clearForecastWindowGauges(providerName, accountID, window string)
}

type gaugePoint struct {
	provider  string
	accountID string
	window    string
	hasWindow bool
	value     float64
	attrs     []attribute.KeyValue
}

type Exporter struct {
	provider *sdkmetric.MeterProvider
	meter    metric.Meter
	mu       sync.Mutex
	gauges   map[string]metric.Float64ObservableGauge
	points   map[string]map[string]gaugePoint
	counters map[string]metric.Int64Counter
}

type ForecastMetric struct {
	Provider  string
	AccountID string
	Window    string
	PlanType  string
	Source    string
	Result    forecast.Result
}

func NewOTLP(ctx context.Context, cfg Config) (*Exporter, error) {
	if cfg.Endpoint == "" {
		cfg.Endpoint = "http://localhost:4318"
	}
	if cfg.ExportInterval <= 0 {
		cfg.ExportInterval = 60 * time.Second
	}
	if cfg.ServiceVersion == "" {
		cfg.ServiceVersion = "dev"
	}

	exp, err := otlpmetrichttp.New(ctx, otlpmetrichttp.WithEndpointURL(cfg.Endpoint))
	if err != nil {
		return nil, fmt.Errorf("create OTLP metric exporter: %w", err)
	}
	reader := sdkmetric.NewPeriodicReader(exp, sdkmetric.WithInterval(cfg.ExportInterval))
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(reader),
		sdkmetric.WithResource(resource.NewSchemaless(
			attribute.String("service.name", "token-burn"),
			attribute.String("service.version", cfg.ServiceVersion),
			attribute.String("deployment.environment", "local"),
		)),
	)

	return &Exporter{
		provider: mp,
		meter:    mp.Meter("github.com/durandom/token-burn"),
		gauges:   map[string]metric.Float64ObservableGauge{},
		points:   map[string]map[string]gaugePoint{},
		counters: map[string]metric.Int64Counter{},
	}, nil
}

func (e *Exporter) Shutdown(ctx context.Context) error {
	if e == nil || e.provider == nil {
		return nil
	}
	return e.provider.Shutdown(ctx)
}

func (e *Exporter) ForceFlush(ctx context.Context) error {
	if e == nil || e.provider == nil {
		return nil
	}
	return e.provider.ForceFlush(ctx)
}

func (e *Exporter) RecordGauge(ctx context.Context, name string, value float64, attrs ...attribute.KeyValue) {
	key, providerName, accountID, window, hasWindow, copied := parseGaugeAttrs(attrs)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.ensureObservableGaugeLocked(name); err != nil {
		return
	}
	if e.points[name] == nil {
		e.points[name] = map[string]gaugePoint{}
	}
	e.points[name][key] = gaugePoint{
		provider:  providerName,
		accountID: accountID,
		window:    window,
		hasWindow: hasWindow,
		value:     value,
		attrs:     copied,
	}
}

func (e *Exporter) clearAccountGauges(providerName, accountID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, pts := range e.points {
		for k, pt := range pts {
			if pt.provider == providerName && pt.accountID == accountID {
				delete(pts, k)
			}
		}
	}
}

func (e *Exporter) clearForecastWindowGauges(providerName, accountID, window string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, name := range []string{
		MetricForecastBurnRatePercentPerHr,
		MetricForecastProjectedResetPercent,
		MetricForecastEstimated90Unix,
		MetricForecastEstimated100Unix,
		MetricForecastConfidence,
	} {
		pts := e.points[name]
		for k, pt := range pts {
			if pt.provider == providerName && pt.accountID == accountID && pt.hasWindow && pt.window == window {
				delete(pts, k)
			}
		}
	}
}

func parseGaugeAttrs(attrs []attribute.KeyValue) (key, providerName, accountID, window string, hasWindow bool, copied []attribute.KeyValue) {
	copied = make([]attribute.KeyValue, len(attrs))
	copy(copied, attrs)
	sorted := make([]attribute.KeyValue, len(attrs))
	copy(sorted, attrs)
	sort.Slice(sorted, func(i, j int) bool {
		return string(sorted[i].Key) < string(sorted[j].Key)
	})
	var b strings.Builder
	for i, kv := range sorted {
		if i > 0 {
			b.WriteByte(0)
		}
		k := string(kv.Key)
		v := kv.Value.Emit()
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(v)
		switch k {
		case "provider":
			providerName = kv.Value.AsString()
		case "account_id":
			accountID = kv.Value.AsString()
		case "window":
			window = kv.Value.AsString()
			hasWindow = true
		}
	}
	return b.String(), providerName, accountID, window, hasWindow, copied
}

func (e *Exporter) AddCounter(ctx context.Context, name string, value int64, attrs ...attribute.KeyValue) {
	counter, err := e.int64Counter(name)
	if err != nil {
		return
	}
	counter.Add(ctx, value, metric.WithAttributes(attrs...))
}

func EmitSnapshot(ctx context.Context, recorder Recorder, snap usageprovider.Snapshot, now time.Time, configured ...*forecast.ConfiguredCreditCapacity) {
	if cleaner, ok := recorder.(accountGaugeCleaner); ok {
		cleaner.clearAccountGauges(snap.Provider, snap.AccountID)
	}
	if c := snap.CreditBalance; c != nil {
		recorder.RecordGauge(ctx, MetricAPICreditBalance, float64(c.Balance.AmountMinor)/math.Pow10(c.Balance.Exponent), attribute.String("provider", snap.Provider), attribute.String("account_id", snap.AccountID), attribute.String("currency", c.Balance.Currency), attribute.String("source", snap.Source))
	}
	if len(configured) > 0 && configured[0] != nil {
		c := configured[0]
		attrs := []attribute.KeyValue{attribute.String("provider", snap.Provider), attribute.String("account_id", snap.AccountID), attribute.String("source", "configured")}
		recorder.RecordGauge(ctx, MetricCreditSecondsToNextExpiry, c.NextExpiry.Sub(now.UTC()).Seconds(), attrs...)
		if c.AmountExpiring != nil {
			recorder.RecordGauge(ctx, MetricCreditAmountExpiring, *c.AmountExpiring, attrs...)
		}
	}
	var credits []usageprovider.ResetCredit
	var events []usageprovider.ResetEvent
	if snap.ResetDetails != nil {
		credits = snap.ResetDetails.Credits
		events = snap.ResetDetails.Events
	}
	capacity := forecast.Capacity(snap.Resets, credits, events, now)
	attrs := []attribute.KeyValue{attribute.String("provider", snap.Provider), attribute.String("account_id", snap.AccountID)}
	if c := snap.OverageCredits; c != nil {
		hasCredits, unlimited := 0.0, 0.0
		if c.HasCredits {
			hasCredits = 1
		}
		if c.Unlimited {
			unlimited = 1
		}
		recorder.RecordGauge(ctx, MetricOverageCreditsHasCredits, hasCredits, attrs...)
		recorder.RecordGauge(ctx, MetricOverageCreditsUnlimited, unlimited, attrs...)
		if balance, ok := c.NumericBalance(); ok {
			recorder.RecordGauge(ctx, MetricOverageCreditsBalance, balance, attrs...)
		}
		reached := 0.0
		if c.OverageLimitReached {
			reached = 1
		}
		recorder.RecordGauge(ctx, MetricOverageLimitReached, reached, attrs...)
	}
	if capacity.OwnedResets != nil {
		recorder.RecordGauge(ctx, MetricResetsAvailable, float64(*capacity.OwnedResets), attrs...)
	}
	if capacity.NextExpiry != nil {
		recorder.RecordGauge(ctx, MetricResetsSecondsToNextExpiry, capacity.NextExpiry.Sub(now.UTC()).Seconds(), attrs...)
	}

	if capacity.LastUsed != nil {
		recorder.RecordGauge(ctx, MetricResetsLastUsedUnixSeconds, float64(capacity.LastUsed.Unix()), attrs...)
	}

	for _, win := range snap.Windows {
		attrs := usageAttrs(snap, win)
		recorder.RecordGauge(ctx, MetricUsageUsedPercent, win.UsedPercent, attrs...)
		if win.RemainingPercent != nil {
			recorder.RecordGauge(ctx, MetricUsageRemainingPercent, *win.RemainingPercent, attrs...)
		}
		if win.ResetAt != nil {
			recorder.RecordGauge(ctx, MetricUsageResetUnixSeconds, float64(win.ResetAt.Unix()), attrs...)
			recorder.RecordGauge(ctx, MetricUsageSecondsToReset, win.ResetAt.Sub(now.UTC()).Seconds(), attrs...)
		}
		if win.WindowSeconds != nil {
			recorder.RecordGauge(ctx, MetricUsageWindowSeconds, float64(*win.WindowSeconds), attrs...)
		}
	}
	recorder.AddCounter(ctx, MetricPollRunsTotal, 1, attribute.String("provider", snap.Provider), attribute.String("account_id", snap.AccountID))
}

func EmitPollError(ctx context.Context, recorder Recorder, providerName, accountID, code string) {
	if cleaner, ok := recorder.(accountGaugeCleaner); ok {
		cleaner.clearAccountGauges(providerName, accountID)
	}
	recorder.AddCounter(
		ctx,
		MetricPollErrorsTotal,
		1,
		attribute.String("provider", providerName),
		attribute.String("account_id", accountID),
		attribute.String("error_code", code),
	)
}

func EmitForecast(ctx context.Context, recorder Recorder, metric ForecastMetric) {
	if cleaner, ok := recorder.(accountGaugeCleaner); ok {
		cleaner.clearForecastWindowGauges(metric.Provider, metric.AccountID, metric.Window)
	}
	attrs := []attribute.KeyValue{
		attribute.String("provider", metric.Provider),
		attribute.String("account_id", metric.AccountID),
		attribute.String("window", metric.Window),
		attribute.String("plan_type", valueOrUnknown(metric.PlanType)),
		attribute.String("source", valueOrUnknown(metric.Source)),
	}
	if metric.Result.BurnRatePercentPerHour != nil {
		recorder.RecordGauge(ctx, MetricForecastBurnRatePercentPerHr, *metric.Result.BurnRatePercentPerHour, attrs...)
	}
	if metric.Result.ProjectedResetPercent != nil {
		recorder.RecordGauge(ctx, MetricForecastProjectedResetPercent, *metric.Result.ProjectedResetPercent, attrs...)
	}
	if metric.Result.Estimated90At != nil {
		recorder.RecordGauge(ctx, MetricForecastEstimated90Unix, float64(metric.Result.Estimated90At.Unix()), attrs...)
	}
	if metric.Result.Estimated100At != nil {
		recorder.RecordGauge(ctx, MetricForecastEstimated100Unix, float64(metric.Result.Estimated100At.Unix()), attrs...)
	}
	recorder.RecordGauge(ctx, MetricForecastConfidence, metric.Result.Confidence, attrs...)
}

func usageAttrs(snap usageprovider.Snapshot, win usageprovider.Window) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("provider", snap.Provider),
		attribute.String("account_id", snap.AccountID),
		attribute.String("window", win.Name),
		attribute.String("plan_type", valueOrUnknown(snap.PlanType)),
		attribute.String("source", valueOrUnknown(snap.Source)),
	}
}

func valueOrUnknown(value string) string {
	if value == "" {
		return "unknown"
	}
	return value
}

func (e *Exporter) ensureObservableGaugeLocked(name string) error {
	if _, ok := e.gauges[name]; ok {
		return nil
	}
	var options []metric.Float64ObservableGaugeOption
	switch name {
	case MetricOverageCreditsBalance:
		options = append(options, metric.WithUnit("{credit}"))
	case MetricOverageCreditsHasCredits, MetricOverageCreditsUnlimited, MetricOverageLimitReached:
		options = append(options, metric.WithUnit("1"))
	}
	gauge, err := e.meter.Float64ObservableGauge(name, options...)
	if err != nil {
		return err
	}
	if _, err := e.meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		e.observeGauge(name, gauge, o)
		return nil
	}, gauge); err != nil {
		return err
	}
	e.gauges[name] = gauge
	return nil
}

func (e *Exporter) observeGauge(name string, gauge metric.Float64ObservableGauge, o metric.Observer) {
	e.mu.Lock()
	pts := make([]gaugePoint, 0, len(e.points[name]))
	for _, pt := range e.points[name] {
		pts = append(pts, pt)
	}
	e.mu.Unlock()
	for _, pt := range pts {
		o.ObserveFloat64(gauge, pt.value, metric.WithAttributes(pt.attrs...))
	}
}

func (e *Exporter) int64Counter(name string) (metric.Int64Counter, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if counter, ok := e.counters[name]; ok {
		return counter, nil
	}
	counter, err := e.meter.Int64Counter(name)
	if err != nil {
		return nil, err
	}
	e.counters[name] = counter
	return counter, nil
}

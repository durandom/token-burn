package otel

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/durandom/token-burn/internal/forecast"
	usageprovider "github.com/durandom/token-burn/internal/provider"
	"go.opentelemetry.io/otel/attribute"
	collectormetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

type record struct {
	name  string
	value float64
	attrs map[string]string
}

type count struct {
	name  string
	value int64
	attrs map[string]string
}

type fakeRecorder struct {
	gauges   []record
	counters []count
}

func (f *fakeRecorder) RecordGauge(ctx context.Context, name string, value float64, attrs ...attribute.KeyValue) {
	f.gauges = append(f.gauges, record{name: name, value: value, attrs: attrsMap(attrs)})
}

func (f *fakeRecorder) AddCounter(ctx context.Context, name string, value int64, attrs ...attribute.KeyValue) {
	f.counters = append(f.counters, count{name: name, value: value, attrs: attrsMap(attrs)})
}

func TestEmitSnapshot(t *testing.T) {
	now := time.Date(2026, 6, 19, 10, 0, 0, 0, time.UTC)
	reset := now.Add(2 * time.Hour)
	remaining := 88.0
	windowSeconds := 18000
	recorder := &fakeRecorder{}

	EmitSnapshot(context.Background(), recorder, usageprovider.Snapshot{
		Provider:  "codex",
		AccountID: "codex-default",
		PlanType:  "plus",
		Source:    "wham_usage",
		Windows: []usageprovider.Window{{
			Name:             "five_hour",
			UsedPercent:      12,
			RemainingPercent: &remaining,
			ResetAt:          &reset,
			WindowSeconds:    &windowSeconds,
		}},
	}, now)

	assertGauge(t, recorder, MetricUsageUsedPercent, 12, map[string]string{
		"provider":   "codex",
		"account_id": "codex-default",
		"window":     "five_hour",
		"plan_type":  "plus",
		"source":     "wham_usage",
	})
	assertGauge(t, recorder, MetricUsageRemainingPercent, 88, nil)
	assertGauge(t, recorder, MetricUsageResetUnixSeconds, float64(reset.Unix()), nil)
	assertGauge(t, recorder, MetricUsageSecondsToReset, 7200, nil)
	assertGauge(t, recorder, MetricUsageWindowSeconds, 18000, nil)
	if len(recorder.counters) != 1 || recorder.counters[0].name != MetricPollRunsTotal {
		t.Fatalf("counters = %#v, want poll run counter", recorder.counters)
	}
}

func TestEmitForecast(t *testing.T) {
	now := time.Date(2026, 6, 19, 10, 0, 0, 0, time.UTC)
	burn := 10.0
	projectedReset := 60.0
	estimated90 := now.Add(8 * time.Hour)
	estimated100 := now.Add(9 * time.Hour)
	recorder := &fakeRecorder{}

	EmitForecast(context.Background(), recorder, ForecastMetric{
		Provider:  "claude",
		AccountID: "claude-default",
		Window:    "five_hour",
		Source:    "anthropic_oauth_usage",
		Result: forecast.Result{
			ComputedAt:             now,
			SampleCount:            3,
			BurnRatePercentPerHour: &burn,
			ProjectedResetPercent:  &projectedReset,
			Estimated90At:          &estimated90,
			Estimated100At:         &estimated100,
			Confidence:             0.8,
		},
	})

	assertGauge(t, recorder, MetricForecastBurnRatePercentPerHr, 10, map[string]string{
		"provider":   "claude",
		"account_id": "claude-default",
		"window":     "five_hour",
		"plan_type":  "unknown",
		"source":     "anthropic_oauth_usage",
	})
	assertGauge(t, recorder, MetricForecastProjectedResetPercent, 60, nil)
	assertGauge(t, recorder, MetricForecastEstimated90Unix, float64(estimated90.Unix()), nil)
	assertGauge(t, recorder, MetricForecastEstimated100Unix, float64(estimated100.Unix()), nil)
	assertGauge(t, recorder, MetricForecastConfidence, 0.8, nil)
}

func TestEmitPollError(t *testing.T) {
	recorder := &fakeRecorder{}
	EmitPollError(context.Background(), recorder, "codex", "codex-default", "auth_expired")

	if len(recorder.counters) != 1 {
		t.Fatalf("counter count = %d, want 1", len(recorder.counters))
	}
	got := recorder.counters[0]
	if got.name != MetricPollErrorsTotal || got.value != 1 {
		t.Fatalf("counter = %#v, want poll error count", got)
	}
	if got.attrs["error_code"] != "auth_expired" {
		t.Fatalf("error_code attr = %q, want auth_expired", got.attrs["error_code"])
	}
}

func TestOTLPExporterPostsMetrics(t *testing.T) {
	requests := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	exporter, err := NewOTLP(ctx, Config{
		Endpoint:       server.URL,
		ExportInterval: time.Hour,
		ServiceVersion: "test",
	})
	if err != nil {
		t.Fatalf("NewOTLP() error = %v", err)
	}
	defer exporter.Shutdown(context.Background())

	remaining := 99.0
	EmitSnapshot(ctx, exporter, usageprovider.Snapshot{
		Provider:  "test",
		AccountID: "test",
		PlanType:  "test",
		Source:    "otel_test",
		Windows: []usageprovider.Window{{
			Name:             "test",
			UsedPercent:      1,
			RemainingPercent: &remaining,
		}},
	}, time.Now())

	if err := exporter.ForceFlush(ctx); err != nil {
		t.Fatalf("ForceFlush() error = %v", err)
	}

	select {
	case path := <-requests:
		if path == "" {
			t.Fatal("OTLP request path is empty")
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for OTLP request")
	}
}

func attrsMap(attrs []attribute.KeyValue) map[string]string {
	out := map[string]string{}
	for _, attr := range attrs {
		out[string(attr.Key)] = attr.Value.AsString()
	}
	return out
}

func assertGauge(t *testing.T, recorder *fakeRecorder, name string, value float64, attrs map[string]string) {
	t.Helper()
	for _, gauge := range recorder.gauges {
		if gauge.name != name || gauge.value != value {
			continue
		}
		for key, want := range attrs {
			if got := gauge.attrs[key]; got != want {
				t.Fatalf("%s attr %s = %q, want %q", name, key, got, want)
			}
		}
		return
	}
	t.Fatalf("missing gauge %s=%v in %#v", name, value, recorder.gauges)
}

func TestResetMetricsLowCardinality(t *testing.T) {
	now := time.Date(2026, 10, 11, 10, 0, 0, 0, time.UTC)
	recorder := &fakeRecorder{}
	EmitSnapshot(context.Background(), recorder, usageprovider.Snapshot{Provider: "codex", AccountID: "local", Resets: &usageprovider.ResetSummary{AvailableCount: 2}, ResetDetails: &usageprovider.ResetDetails{Credits: []usageprovider.ResetCredit{{ID: "fake-credit", Status: "available", ResetsLeft: 1, ExpiresAt: &usageprovider.Timestamp{Time: now.Add(time.Hour)}}}}}, now)
	attrs := map[string]string{"provider": "codex", "account_id": "local"}
	assertGauge(t, recorder, MetricResetsAvailable, 2, attrs)
	assertGauge(t, recorder, MetricResetsSecondsToNextExpiry, 3600, attrs)
	for _, g := range recorder.gauges {
		for key := range g.attrs {
			if key == "credit_id" || key == "email" || key == "window" {
				t.Fatal("unexpected reset metric attribute")
			}
		}
	}
}

func TestResetMetricZeroAndUnknown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		summary *usageprovider.ResetSummary
		want    int
	}{{"zero", &usageprovider.ResetSummary{}, 1}, {"unknown", nil, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &fakeRecorder{}
			EmitSnapshot(context.Background(), recorder, usageprovider.Snapshot{Provider: "claude", AccountID: "local", Resets: tc.summary}, time.Now())
			if len(recorder.gauges) != tc.want {
				t.Fatalf("reset gauges = %d", len(recorder.gauges))
			}
			if tc.want == 1 {
				assertGauge(t, recorder, MetricResetsAvailable, 0, nil)
			}
		})
	}
}

func TestOverageGaugesSeparateFromResetMetrics(t *testing.T) {
	for _, tc := range []struct {
		name    string
		credits *usageprovider.OverageCredits
		balance float64
		reached float64
		gauges  int
	}{
		{"balance", &usageprovider.OverageCredits{Balance: "62750.0000000000", HasCredits: true, OverageLimitReached: true}, 62750, 1, 4},
		{"zero", &usageprovider.OverageCredits{Balance: "0.0000000000"}, 0, 0, 4},
		{"negative", &usageprovider.OverageCredits{Balance: "-10.5"}, -10.5, 0, 4},
		{"unlimited", &usageprovider.OverageCredits{Unlimited: true}, 0, 0, 3},
		{"has credits without balance", &usageprovider.OverageCredits{HasCredits: true}, 0, 0, 3},
		{"invalid balance", &usageprovider.OverageCredits{Balance: "invalid"}, 0, 0, 3},
		{"non-finite balance", &usageprovider.OverageCredits{Balance: "NaN"}, 0, 0, 3},
		{"unknown", nil, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &fakeRecorder{}
			EmitSnapshot(context.Background(), recorder, usageprovider.Snapshot{Provider: "codex", AccountID: "local", OverageCredits: tc.credits}, time.Now())
			if len(recorder.gauges) != tc.gauges {
				t.Fatalf("gauge count %d", len(recorder.gauges))
			}
			if tc.gauges == 4 {
				assertGauge(t, recorder, MetricOverageCreditsBalance, tc.balance, nil)
			}
			if tc.gauges > 0 {
				assertGauge(t, recorder, MetricOverageLimitReached, tc.reached, nil)
				hasCredits, unlimited := 0.0, 0.0
				if tc.credits.HasCredits {
					hasCredits = 1
				}
				if tc.credits.Unlimited {
					unlimited = 1
				}
				assertGauge(t, recorder, MetricOverageCreditsHasCredits, hasCredits, nil)
				assertGauge(t, recorder, MetricOverageCreditsUnlimited, unlimited, nil)
			}
			for _, g := range recorder.gauges {
				if len(g.attrs) != 2 || g.attrs["provider"] != "codex" || g.attrs["account_id"] != "local" {
					t.Fatal("overage attribute cardinality")
				}
			}
		})
	}
}

func TestConfiguredCreditExpiryMetrics(t *testing.T) {
	now := time.Date(2026, 10, 11, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		live  *usageprovider.OverageCredits
		count int
	}{{"known", &usageprovider.OverageCredits{Balance: "100"}, 2}, {"unknown", nil, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			capacity := forecast.CreditExpiry([]usageprovider.ConfiguredCreditGrant{{Label: "private label", Amount: 62500, ExpiresAt: now.Add(time.Hour)}}, tc.live, now)
			recorder := &fakeRecorder{}
			EmitSnapshot(context.Background(), recorder, usageprovider.Snapshot{Provider: "codex", AccountID: "local"}, now, capacity)
			if len(recorder.gauges) != tc.count {
				t.Fatalf("expiry gauges %d", len(recorder.gauges))
			}
			attrs := map[string]string{"provider": "codex", "account_id": "local", "source": "configured"}
			assertGauge(t, recorder, MetricCreditSecondsToNextExpiry, 3600, attrs)
			if tc.count == 2 {
				assertGauge(t, recorder, MetricCreditAmountExpiring, 100, attrs)
			}
			for _, g := range recorder.gauges {
				if len(g.attrs) != 3 {
					t.Fatal("grant label must not be a metric attribute")
				}
			}
		})
	}
}

func TestOTLPOverageMetrics(t *testing.T) {
	requests := make(chan *collectormetricspb.ExportMetricsServiceRequest, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req collectormetricspb.ExportMetricsServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests <- &req
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	exporter, err := NewOTLP(ctx, Config{Endpoint: server.URL, ExportInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Shutdown(context.Background())
	snap := usageprovider.Snapshot{Provider: "codex", AccountID: "local", OverageCredits: &usageprovider.OverageCredits{Balance: "42", HasCredits: true}}
	collect := func() map[string]*metricspb.Metric {
		t.Helper()
		if err := exporter.ForceFlush(ctx); err != nil {
			t.Fatal(err)
		}
		metrics := map[string]*metricspb.Metric{}
		// Exporters may skip an empty collection entirely.
		for len(requests) > 0 {
			req := <-requests
			for _, rm := range req.ResourceMetrics {
				for _, sm := range rm.ScopeMetrics {
					for _, m := range sm.Metrics {
						metrics[m.Name] = m
					}
				}
			}
		}
		return metrics
	}
	EmitSnapshot(ctx, exporter, snap, time.Now())
	metrics := collect()
	for name, want := range map[string]float64{MetricOverageCreditsBalance: 42, MetricOverageCreditsHasCredits: 1, MetricOverageCreditsUnlimited: 0, MetricOverageLimitReached: 0} {
		m := metrics[name]
		if m == nil || len(m.GetGauge().GetDataPoints()) != 1 {
			t.Fatalf("missing gauge %s", name)
		}
		point := m.GetGauge().DataPoints[0]
		if point.GetAsDouble() != want {
			t.Errorf("%s = %v, want %v", name, point.GetAsDouble(), want)
		}
		unit := "1"
		if name == MetricOverageCreditsBalance {
			unit = "{credit}"
		}
		if m.Unit != unit {
			t.Errorf("%s unit = %q, want %q", name, m.Unit, unit)
		}
		if len(point.Attributes) != 2 {
			t.Errorf("%s attributes = %v", name, point.Attributes)
		}
	}
}

func TestResetLastUsedGauge(t *testing.T) {
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	used := usageprovider.Timestamp{Time: now.Add(-time.Hour)}
	for _, tc := range []struct {
		name    string
		details *usageprovider.ResetDetails
		want    bool
	}{
		{name: "unknown"},
		{name: "redeemed credit", details: &usageprovider.ResetDetails{Credits: []usageprovider.ResetCredit{{ID: "private-id", RedeemedAt: &used}}}, want: true},
		{name: "use event", details: &usageprovider.ResetDetails{Events: []usageprovider.ResetEvent{{Kind: "used", OccurredAt: used}}}, want: true},
		{name: "grant is not use", details: &usageprovider.ResetDetails{Events: []usageprovider.ResetEvent{{Kind: "granted", OccurredAt: used}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &fakeRecorder{}
			EmitSnapshot(context.Background(), recorder, usageprovider.Snapshot{Provider: "codex", AccountID: "local", ResetDetails: tc.details}, now)
			if tc.want {
				assertGauge(t, recorder, MetricResetsLastUsedUnixSeconds, float64(used.Unix()), map[string]string{"provider": "codex", "account_id": "local"})
			}
			found := false
			for _, g := range recorder.gauges {
				if g.name == MetricResetsLastUsedUnixSeconds {
					found = true
					if len(g.attrs) != 2 {
						t.Fatal("last-use gauge has high-cardinality attributes")
					}
				}
			}
			if found != tc.want {
				t.Fatalf("last-used gauge present=%t", found)
			}
		})
	}
}

func TestConsoleBalanceMetricHasCurrency(t *testing.T) {
	recorder := &fakeRecorder{}
	EmitSnapshot(context.Background(), recorder, usageprovider.Snapshot{Provider: "claude-platform", AccountID: "console", Source: "claude_console_prepaid", CreditBalance: &usageprovider.CreditBalance{Balance: usageprovider.Money{AmountMinor: 21776, Currency: "USD", Exponent: 2}}}, time.Now())
	assertGauge(t, recorder, MetricAPICreditBalance, 217.76, map[string]string{"provider": "claude-platform", "account_id": "console", "currency": "USD", "source": "claude_console_prepaid"})
}

func TestOTLPGaugeEvictionOnSnapshotChangeAndPollError(t *testing.T) {
	requests := make(chan *collectormetricspb.ExportMetricsServiceRequest, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req collectormetricspb.ExportMetricsServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests <- &req
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	exporter, err := NewOTLP(ctx, Config{Endpoint: server.URL, ExportInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Shutdown(context.Background())

	collect := func() map[string]*metricspb.Metric {
		t.Helper()
		if err := exporter.ForceFlush(ctx); err != nil {
			t.Fatal(err)
		}
		metrics := map[string]*metricspb.Metric{}
		for len(requests) > 0 {
			req := <-requests
			for _, rm := range req.ResourceMetrics {
				for _, sm := range rm.ScopeMetrics {
					for _, m := range sm.Metrics {
						metrics[m.Name] = m
					}
				}
			}
		}
		return metrics
	}

	attrVal := func(pt *metricspb.NumberDataPoint, key string) string {
		for _, kv := range pt.Attributes {
			if kv.Key == key {
				return kv.Value.GetStringValue()
			}
		}
		return ""
	}

	now := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	reset := now.Add(4 * time.Hour)
	rem := 90.0
	winSec := 18000

	// 1. Initial snapshot for antigravity (Pro, with ResetAt) + codex sibling.
	EmitSnapshot(ctx, exporter, usageprovider.Snapshot{
		Provider:  "antigravity",
		AccountID: "antigravity-default",
		PlanType:  "Google AI Pro",
		Source:    "quota_summary",
		Windows: []usageprovider.Window{{
			Name:             "claude_and_gpt",
			UsedPercent:      10,
			RemainingPercent: &rem,
			ResetAt:          &reset,
			WindowSeconds:    &winSec,
		}},
	}, now)
	EmitSnapshot(ctx, exporter, usageprovider.Snapshot{
		Provider:  "codex",
		AccountID: "codex-default",
		PlanType:  "pro",
		Source:    "wham",
		Windows:   []usageprovider.Window{{Name: "primary", UsedPercent: 25}},
	}, now)

	// Idle export between polls must keep active gauges available.
	_ = collect()
	idle := collect()
	if got := len(idle[MetricUsageUsedPercent].GetGauge().GetDataPoints()); got != 2 {
		t.Fatalf("idle export data points = %d, want 2", got)
	}
	if got := len(idle[MetricUsageResetUnixSeconds].GetGauge().GetDataPoints()); got != 1 {
		t.Fatalf("idle reset gauge points = %d, want 1", got)
	}

	// 2. Plan upgrade (Pro -> Ultra) and omitted ResetAt must evict old Pro series and reset gauge.
	remFull := 100.0
	EmitSnapshot(ctx, exporter, usageprovider.Snapshot{
		Provider:  "antigravity",
		AccountID: "antigravity-default",
		PlanType:  "Google AI Ultra",
		Source:    "quota_summary",
		Windows: []usageprovider.Window{{
			Name:             "claude_and_gpt",
			UsedPercent:      0,
			RemainingPercent: &remFull,
			ResetAt:          nil,
			WindowSeconds:    &winSec,
		}},
	}, now.Add(5*time.Minute))

	updated := collect()
	usedPoints := updated[MetricUsageUsedPercent].GetGauge().GetDataPoints()
	if len(usedPoints) != 2 {
		t.Fatalf("updated used_percent points = %d, want 2 (no ghost Pro series)", len(usedPoints))
	}
	for _, pt := range usedPoints {
		if attrVal(pt, "provider") == "antigravity" && attrVal(pt, "plan_type") != "Google AI Ultra" {
			t.Fatalf("stale plan_type %q remained after upgrade", attrVal(pt, "plan_type"))
		}
	}
	if m := updated[MetricUsageResetUnixSeconds]; m != nil && len(m.GetGauge().GetDataPoints()) != 0 {
		t.Fatalf("stale reset_unix_seconds points remained after ResetAt became nil: %v", m.GetGauge().GetDataPoints())
	}

	// 3. Poll error evicts antigravity gauges while preserving sibling codex gauges.
	EmitPollError(ctx, exporter, "antigravity", "antigravity-default", "invalid_response")
	afterErr := collect()
	errPoints := afterErr[MetricUsageUsedPercent].GetGauge().GetDataPoints()
	if len(errPoints) != 1 || attrVal(errPoints[0], "provider") != "codex" {
		t.Fatalf("expected only codex gauge after antigravity poll error, got %v", errPoints)
	}
}

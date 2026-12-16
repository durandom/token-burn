package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/durandom/token-burn/internal/config"
	"github.com/durandom/token-burn/internal/forecast"
	"github.com/durandom/token-burn/internal/otel"
	usageprovider "github.com/durandom/token-burn/internal/provider"
	"github.com/durandom/token-burn/internal/provider/antigravity"
	"github.com/durandom/token-burn/internal/provider/claude"
	"github.com/durandom/token-burn/internal/provider/claudeplatform"
	"github.com/durandom/token-burn/internal/provider/codex"
	"github.com/durandom/token-burn/internal/provider/copilot"
	"github.com/durandom/token-burn/internal/provider/xai"
	"github.com/durandom/token-burn/internal/provider/zai"
	"github.com/durandom/token-burn/internal/store"
)

type Options struct {
	Config                 config.Config
	Providers              map[string]usageprovider.Provider
	Recorder               otel.Recorder
	Now                    func() time.Time
	CommandRunner          CommandRunner
	CredentialRefreshState *CredentialRefreshState
	// Verbose, when non-nil, receives diagnostic lines (rate-limit skips,
	// credential auto-refresh, backoff timing). Under systemd this is the
	// process stdout, so lines land in the journal and systemctl status.
	Verbose io.Writer
}

func (o Options) logf(format string, args ...any) {
	if o.Verbose == nil {
		return
	}
	fmt.Fprintf(o.Verbose, "verbose: "+format+"\n", args...)
}

type Backoff struct {
	Base    time.Duration
	Max     time.Duration
	current time.Duration // active backoff; 0 == steady state (no backoff)
}

type PollResult struct {
	Snapshots []usageprovider.Snapshot
	Errors    []PollError
}

func (o Options) logPollCycle(result PollResult, failed bool, delay time.Duration) {
	o.logf("poll cycle: snapshots=%d errors=%d poll_failed=%t next_poll_in=%s", len(result.Snapshots), len(result.Errors), failed, delay)
}

type PollError struct {
	Provider   string
	AccountID  string
	Code       string
	HTTPStatus int
	Err        error
}

type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) error
}

type execCommandRunner struct{}

type CredentialRefreshState struct {
	mu      sync.Mutex
	lastRun map[string]time.Time
}

const (
	minRateLimitCooldown = 5 * time.Minute
	maxRateLimitCooldown = time.Hour
	authRefreshCooldown  = 30 * time.Minute
	authRefreshTimeout   = 2 * time.Minute
)

func Run(ctx context.Context, opts Options) error {
	if opts.Config.PollInterval <= 0 {
		opts.Config.PollInterval = config.DefaultPollInterval
	}
	db, err := store.Open(ctx, opts.Config.DatabasePath)
	if err != nil {
		return err
	}
	defer db.Close()

	var recorder otel.Recorder
	var exporter *otel.Exporter
	if opts.Config.OTel.Enabled {
		exporter, err = otel.NewOTLP(ctx, otel.Config{
			Endpoint:       opts.Config.OTel.Endpoint,
			ExportInterval: opts.Config.OTel.ExportInterval,
			ServiceVersion: "dev",
		})
		if err != nil {
			return err
		}
		defer exporter.Shutdown(context.Background())
		recorder = exporter
	}
	if opts.Recorder != nil {
		recorder = opts.Recorder
	}
	if opts.CredentialRefreshState == nil {
		opts.CredentialRefreshState = &CredentialRefreshState{}
	}
	pollRequests, closeControl, err := listenForPollRequests(ctx, config.DefaultControlSocketPath())
	if err != nil {
		return err
	}
	defer closeControl()

	backoff := Backoff{Base: opts.Config.PollInterval, Max: 15 * time.Minute}
	for {
		result, err := PollOnce(ctx, db, opts.withRecorder(recorder))
		if err != nil {
			return err
		}
		failed := shouldBackoff(result)
		delay := backoff.NextDelay(failed)
		opts.logPollCycle(result, failed, delay)
		now := opts.now()
		nextPollAt := now.Add(delay)
		if err := db.UpsertDaemonState(ctx, store.DaemonState{UpdatedAt: now, PollInterval: delay, NextPollAt: &nextPollAt}); err != nil {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-pollRequests:
			timer.Stop()
			opts.logf("manual poll requested")
		case <-timer.C:
		}
	}
}

// RequestPoll asks the running daemon to poll immediately. The TUI uses this
// control path instead of polling providers itself.
func RequestPoll(ctx context.Context) error {
	return requestPollPath(ctx, config.DefaultControlSocketPath())
}

func requestPollPath(ctx context.Context, path string) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return fmt.Errorf("connect to daemon: %w", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("poll\n")); err != nil {
		return fmt.Errorf("request daemon poll: %w", err)
	}
	return nil
}

func listenForPollRequests(ctx context.Context, path string) (<-chan struct{}, func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, nil, fmt.Errorf("create daemon control directory: %w", err)
	}
	if info, err := os.Stat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, nil, fmt.Errorf("daemon control path is not a socket: %s", path)
		}
		conn, dialErr := net.DialTimeout("unix", path, 100*time.Millisecond)
		if dialErr == nil {
			conn.Close()
			return nil, nil, errors.New("another token-burn daemon is already listening")
		}
		_ = os.Remove(path)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, nil, fmt.Errorf("listen for daemon control requests: %w", err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		listener.Close()
		_ = os.Remove(path)
		return nil, nil, fmt.Errorf("restrict daemon control socket: %w", err)
	}
	requests := make(chan struct{}, 1)
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				buf := make([]byte, 16)
				n, err := conn.Read(buf)
				if err != nil || string(buf[:n]) != "poll\n" {
					return
				}
				select {
				case requests <- struct{}{}:
				case <-ctx.Done():
					return
				default:
				}
				_, _ = conn.Write([]byte("queued\n"))
			}()
		}
	}()
	closeControl := func() {
		listener.Close()
		<-serveDone
		_ = os.Remove(path)
	}
	return requests, closeControl, nil
}

func shouldBackoff(result PollResult) bool {
	return len(result.Errors) > 0 && len(result.Snapshots) == 0
}

func (b *Backoff) NextDelay(failed bool) time.Duration {
	if b.Base <= 0 {
		b.Base = config.DefaultPollInterval
	}
	if b.Max <= 0 {
		b.Max = 15 * time.Minute
	}
	// current == 0 is the steady state (no active backoff). It is kept
	// distinct from current == Base (a first failure, primed to double) so a
	// recovery that lands exactly on Base resets fully instead of doubling on
	// the next failure.
	if !failed {
		// Multiplicative decrease: probe back toward Base, then steady state.
		if b.current <= 0 {
			return b.Base
		}
		b.current /= 2
		if b.current <= b.Base {
			b.current = 0
			return b.Base
		}
		return b.current
	}
	// Multiplicative increase: first failure holds at Base, then doubles.
	if b.current <= 0 {
		b.current = b.Base
	} else {
		b.current *= 2
	}
	if b.current > b.Max {
		b.current = b.Max
	}
	return b.current
}

func PollOnce(ctx context.Context, db *store.Store, opts Options) (PollResult, error) {
	var result PollResult
	now := opts.now()
	for _, acct := range opts.Config.Accounts {
		if !acct.IsEnabled() {
			continue
		}
		startedAt := opts.now()
		if acct.Provider == claudeplatform.ID {
			last, err := db.LatestPollAttempt(ctx, acct.Provider, acct.ID)
			if err != nil {
				return result, err
			}
			if last != nil && startedAt.Before(last.Add(claudeplatform.PollInterval)) {
				continue
			}
		}
		skip, cooldownRemaining, err := shouldSkipRateLimitedAccount(ctx, db, acct.Provider, acct.ID, startedAt, opts.Config.PollInterval)
		if err != nil {
			return result, err
		}
		if skip {
			opts.logf("%s/%s rate-limited: skipping poll, cooldown remaining=%s", acct.Provider, acct.ID, cooldownRemaining.Round(time.Second))
			continue
		}
		if acct.Provider == "codex" {
			var err error
			acct.ResetDetailsAfter, err = db.ResetDetailsAfter(ctx, acct.Provider, acct.ID)
			if err != nil {
				return result, err
			}
		}
		client, ok := opts.providerFor(acct.Provider)
		if !ok {
			pollErr := PollError{
				Provider:  acct.Provider,
				AccountID: acct.ID,
				Code:      string(usageprovider.ErrUnsupportedAccountShape),
				Err:       errors.New("unsupported provider"),
			}
			result.Errors = append(result.Errors, pollErr)
			if err := recordPollError(ctx, db, pollErr, startedAt, opts.now()); err != nil {
				return result, err
			}
			continue
		}
		snap, err := fetchAccount(ctx, opts.Config.HTTPTimeout, client, acct)
		if err != nil {
			pollErr := pollErrorFrom(acct.Provider, acct.ID, err)
			opts.logf("%s/%s fetch error: code=%s http=%d", acct.Provider, acct.ID, orNone(pollErr.Code), pollErr.HTTPStatus)
			if shouldAttemptCredentialRefresh(opts, pollErr, startedAt) {
				opts.logf("%s/%s auth expired: attempting credential auto-refresh", acct.Provider, acct.ID)
				markCredentialRefreshAttempt(opts, pollErr, startedAt)
				if refreshErr := refreshCredentials(ctx, opts, pollErr); refreshErr == nil {
					snap, err = fetchAccount(ctx, opts.Config.HTTPTimeout, client, acct)
					if err == nil {
						opts.logf("%s/%s credential auto-refresh succeeded: fetch recovered", acct.Provider, acct.ID)
						if err := db.InsertSnapshot(ctx, snap, store.InsertOptions{}); err != nil {
							return result, err
						}
						if err := recordPollSuccess(ctx, db, snap.Provider, snap.AccountID, startedAt, opts.now()); err != nil {
							return result, err
						}
						if err := db.EnrichResetSnapshot(ctx, &snap); err != nil {
							return result, err
						}
						result.Snapshots = append(result.Snapshots, snap)
						opts.logSnapshot(snap, now)
						if opts.Recorder != nil {
							otel.EmitSnapshot(ctx, opts.Recorder, snap, now, forecast.CreditExpiry(opts.Config.CreditGrants[snap.Provider], snap.OverageCredits, now))
							emitForecasts(ctx, opts.Recorder, db, snap, now)
						}
						continue
					}
					pollErr = pollErrorFrom(acct.Provider, acct.ID, err)
					opts.logf("%s/%s credential auto-refresh ran but fetch still failing: code=%s http=%d", acct.Provider, acct.ID, orNone(pollErr.Code), pollErr.HTTPStatus)
				} else {
					opts.logf("%s/%s credential auto-refresh failed: %s", acct.Provider, acct.ID, redactErrorMessage(refreshErr))
				}
			}
			result.Errors = append(result.Errors, pollErr)
			if err := recordPollError(ctx, db, pollErr, startedAt, opts.now()); err != nil {
				return result, err
			}
			if opts.Recorder != nil {
				otel.EmitPollError(ctx, opts.Recorder, pollErr.Provider, pollErr.AccountID, pollErr.Code)
			}
			continue
		}
		if err := db.InsertSnapshot(ctx, snap, store.InsertOptions{}); err != nil {
			return result, err
		}
		if err := recordPollSuccess(ctx, db, snap.Provider, snap.AccountID, startedAt, opts.now()); err != nil {
			return result, err
		}
		if err := db.EnrichResetSnapshot(ctx, &snap); err != nil {
			return result, err
		}
		result.Snapshots = append(result.Snapshots, snap)
		opts.logSnapshot(snap, now)
		if opts.Recorder != nil {
			otel.EmitSnapshot(ctx, opts.Recorder, snap, now, forecast.CreditExpiry(opts.Config.CreditGrants[snap.Provider], snap.OverageCredits, now))
			emitForecasts(ctx, opts.Recorder, db, snap, now)
		}
	}
	return result, nil
}

func fetchAccount(ctx context.Context, timeout time.Duration, client usageprovider.Provider, acct config.Account) (usageprovider.Snapshot, error) {
	if timeout <= 0 {
		timeout = config.DefaultHTTPTimeout
	}
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return client.Fetch(fetchCtx, usageprovider.Account{
		Provider:              acct.Provider,
		ID:                    acct.ID,
		ProviderAccountID:     acct.ProviderAccountID,
		AuthFile:              acct.AuthFile,
		ClaudeCLIVersion:      acct.ClaudeCLIVersion,
		AntigravityCLIVersion: acct.AntigravityCLIVersion,
		ResetDetailsAfter:     acct.ResetDetailsAfter,
		CredentialsFile:       acct.CredentialsFile,
	})
}

func (o Options) logSnapshot(snap usageprovider.Snapshot, now time.Time) {
	if o.Verbose == nil {
		return
	}
	for _, win := range snap.Windows {
		msg := fmt.Sprintf("%s/%s window %s: used=%.1f%%", snap.Provider, snap.AccountID, win.Name, win.UsedPercent)
		if win.RemainingPercent != nil {
			msg += fmt.Sprintf(" remaining=%.1f%%", *win.RemainingPercent)
		}
		if win.ResetAt != nil {
			msg += fmt.Sprintf(" reset_in=%s", win.ResetAt.Sub(now).Round(time.Second))
		}
		msg += fmt.Sprintf(" limit_reached=%t", win.LimitReached)
		o.logf("%s", msg)
	}
}

func orNone(s string) string {
	if strings.TrimSpace(s) == "" {
		return "none"
	}
	return s
}

func shouldAttemptCredentialRefresh(opts Options, pollErr PollError, now time.Time) bool {
	if strings.ToLower(strings.TrimSpace(pollErr.Provider)) != "antigravity" {
		return false
	}
	if pollErr.Code != string(usageprovider.ErrAuthExpired) {
		return false
	}
	if opts.CredentialRefreshState == nil {
		return false
	}
	key := credentialRefreshKey(pollErr)
	opts.CredentialRefreshState.mu.Lock()
	defer opts.CredentialRefreshState.mu.Unlock()
	lastRun := opts.CredentialRefreshState.lastRun[key]
	return lastRun.IsZero() || now.Sub(lastRun) >= authRefreshCooldown
}

func markCredentialRefreshAttempt(opts Options, pollErr PollError, now time.Time) {
	if opts.CredentialRefreshState == nil {
		return
	}
	key := credentialRefreshKey(pollErr)
	opts.CredentialRefreshState.mu.Lock()
	defer opts.CredentialRefreshState.mu.Unlock()
	if opts.CredentialRefreshState.lastRun == nil {
		opts.CredentialRefreshState.lastRun = map[string]time.Time{}
	}
	opts.CredentialRefreshState.lastRun[key] = now
}

func credentialRefreshKey(pollErr PollError) string {
	return strings.ToLower(strings.TrimSpace(pollErr.Provider)) + "/" + strings.TrimSpace(pollErr.AccountID)
}

func refreshCredentials(ctx context.Context, opts Options, pollErr PollError) error {
	switch strings.ToLower(strings.TrimSpace(pollErr.Provider)) {
	case "antigravity":
		refreshCtx, cancel := context.WithTimeout(ctx, authRefreshTimeout)
		defer cancel()
		return opts.commandRunner().Run(refreshCtx, "agy", "models")
	default:
		return nil
	}
}

func providerRateLimitBaseCooldown(pollInterval time.Duration) time.Duration {
	if pollInterval <= 0 {
		pollInterval = config.DefaultPollInterval
	}
	cooldown := 3 * pollInterval
	if cooldown < minRateLimitCooldown {
		return minRateLimitCooldown
	}
	return cooldown
}

func shouldSkipRateLimitedAccount(ctx context.Context, db *store.Store, providerName, accountID string, now time.Time, pollInterval time.Duration) (bool, time.Duration, error) {
	if pollInterval <= 0 {
		pollInterval = config.DefaultPollInterval
	}
	baseCooldown := providerRateLimitBaseCooldown(pollInterval)
	if baseCooldown <= 0 {
		return false, 0, nil
	}
	since := now.Add(-maxRateLimitCooldown)
	runs, err := db.PollRuns(ctx, store.PollRunFilter{
		Provider:  providerName,
		AccountID: accountID,
		Since:     &since,
	})
	if err != nil {
		return false, 0, err
	}
	if len(runs) == 0 {
		return false, 0, nil
	}
	cooldown, latest := rateLimitCooldownForRuns(runs, baseCooldown, maxRateLimitCooldown)
	if cooldown <= 0 {
		return false, 0, nil
	}
	remaining := cooldown - now.Sub(latest.StartedAt)
	if remaining <= 0 {
		return false, 0, nil
	}
	return true, remaining, nil
}

func rateLimitCooldownForRuns(runs []store.PollRun, baseCooldown, maxCooldown time.Duration) (time.Duration, store.PollRun) {
	if len(runs) == 0 || baseCooldown <= 0 {
		return 0, store.PollRun{}
	}
	latest := runs[len(runs)-1]
	if latest.Status != "error" || latest.ErrorCode != string(usageprovider.ErrRateLimited) {
		return 0, latest
	}
	consecutive := 0
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].Status != "error" || runs[i].ErrorCode != string(usageprovider.ErrRateLimited) {
			break
		}
		consecutive++
	}
	cooldown := baseCooldown
	for i := 1; i < consecutive; i++ {
		cooldown *= 2
		if maxCooldown > 0 && cooldown >= maxCooldown {
			return maxCooldown, latest
		}
	}
	if maxCooldown > 0 && cooldown > maxCooldown {
		return maxCooldown, latest
	}
	return cooldown, latest
}

func recordPollSuccess(ctx context.Context, db *store.Store, providerName, accountID string, startedAt, finishedAt time.Time) error {
	latencyMS := int(finishedAt.Sub(startedAt).Milliseconds())
	return db.RecordPollRun(ctx, store.PollRun{
		StartedAt:  startedAt,
		FinishedAt: &finishedAt,
		Provider:   providerName,
		AccountID:  accountID,
		Status:     "success",
		LatencyMS:  &latencyMS,
	})
}

func recordPollError(ctx context.Context, db *store.Store, pollErr PollError, startedAt, finishedAt time.Time) error {
	latencyMS := int(finishedAt.Sub(startedAt).Milliseconds())
	return db.RecordPollRun(ctx, store.PollRun{
		StartedAt:    startedAt,
		FinishedAt:   &finishedAt,
		Provider:     pollErr.Provider,
		AccountID:    pollErr.AccountID,
		Status:       "error",
		HTTPStatus:   optionalInt(pollErr.HTTPStatus),
		ErrorCode:    pollErr.Code,
		ErrorMessage: redactErrorMessage(pollErr.Err),
		LatencyMS:    &latencyMS,
	})
}

func optionalInt(value int) *int {
	if value == 0 {
		return nil
	}
	return &value
}

func redactErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	for _, marker := range []string{"Bearer ", "access_token", "refresh_token", "id_token", "authorization", "cookie", "session"} {
		if strings.Contains(strings.ToLower(msg), strings.ToLower(marker)) {
			return "[REDACTED]"
		}
	}
	return msg
}

func (o Options) providerFor(name string) (usageprovider.Provider, bool) {
	if o.Providers != nil {
		if provider, ok := o.Providers[strings.ToLower(strings.TrimSpace(name))]; ok {
			return provider, true
		}
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "codex":
		return codex.New(), true
	case "claude-platform":
		return claudeplatform.New(), true
	case "claude", "claude_code":
		return claude.New(), true
	case "copilot", "github_copilot":
		return copilot.New(), true
	case "antigravity", "agy":
		return antigravity.New(), true
	case "xai", "grok":
		return xai.New(), true
	case "zai":
		return zai.New(), true
	case "zai-coding-cn", "zhipuai", "zai-cn":
		return zai.NewCN(), true
	default:
		return nil, false
	}
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now().UTC()
	}
	return time.Now().UTC()
}

func (o Options) withRecorder(recorder otel.Recorder) Options {
	o.Recorder = recorder
	return o
}

func (o Options) commandRunner() CommandRunner {
	if o.CommandRunner != nil {
		return o.CommandRunner
	}
	return execCommandRunner{}
}

func (execCommandRunner) Run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, resolveExecutable(name), args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		message := strings.TrimSpace(string(out))
		if message != "" {
			return fmt.Errorf("%w: %s", err, message)
		}
		return err
	}
	return nil
}

func resolveExecutable(name string) string {
	if path, err := exec.LookPath(name); err == nil {
		return path
	}
	if name != "agy" {
		return name
	}
	for _, candidate := range []string{"/opt/homebrew/bin/agy", "/usr/local/bin/agy", "/usr/bin/agy"} {
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() {
			return candidate
		}
	}
	return name
}

func pollErrorFrom(providerName, accountID string, err error) PollError {
	out := PollError{
		Provider:  providerName,
		AccountID: accountID,
		Err:       err,
	}
	var perr *usageprovider.Error
	if errors.As(err, &perr) {
		out.Code = string(perr.Code)
		out.HTTPStatus = perr.HTTPStatus
	} else {
		out.Code = "unknown"
	}
	return out
}

func emitForecasts(ctx context.Context, recorder otel.Recorder, db *store.Store, snap usageprovider.Snapshot, now time.Time) {
	for _, win := range snap.Windows {
		since := now.Add(-7 * 24 * time.Hour)
		samples, err := db.History(ctx, store.HistoryFilter{
			Provider:   snap.Provider,
			AccountID:  snap.AccountID,
			WindowName: win.Name,
			Since:      &since,
		})
		if err != nil {
			continue
		}
		observations := make([]forecast.Observation, 0, len(samples))
		for _, sample := range samples {
			observations = append(observations, forecast.Observation{
				ObservedAt:  sample.ObservedAt,
				UsedPercent: sample.UsedPercent,
				ResetAt:     sample.ResetAt,
			})
		}
		otel.EmitForecast(ctx, recorder, otel.ForecastMetric{
			Provider:  snap.Provider,
			AccountID: snap.AccountID,
			Window:    win.Name,
			PlanType:  snap.PlanType,
			Source:    snap.Source,
			Result:    forecast.Calculate(observations, now),
		})
	}
}

func (e PollError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("%s/%s: %s", e.Provider, e.AccountID, e.Code)
	}
	return fmt.Sprintf("%s/%s: %s: %v", e.Provider, e.AccountID, e.Code, e.Err)
}

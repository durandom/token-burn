package tui

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/durandom/token-burn/internal/config"
	"github.com/durandom/token-burn/internal/daemon"
	"github.com/durandom/token-burn/internal/forecast"
	"github.com/durandom/token-burn/internal/otelread"
	"github.com/durandom/token-burn/internal/provider"
	"github.com/durandom/token-burn/internal/store"
)

const refreshInterval = 60 * time.Second

type LayoutMode string

const (
	LayoutAuto    LayoutMode = "auto"
	LayoutNormal  LayoutMode = "normal"
	LayoutCompact LayoutMode = "compact"
	LayoutUltra   LayoutMode = "ultra"
)

func ParseLayoutMode(value string) (LayoutMode, error) {
	switch mode := LayoutMode(strings.ToLower(strings.TrimSpace(value))); mode {
	case LayoutAuto, LayoutNormal, LayoutCompact, LayoutUltra:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid TUI layout %q; want auto, normal, compact, or ultra", value)
	}
}

type Model struct {
	cfg            config.Config
	theme          Theme
	styles         styles
	width          int
	height         int
	layoutMode     LayoutMode
	version        string
	staleAfter     time.Duration
	lastPoll       time.Time
	lastGood       time.Time
	loading        bool
	samples        []store.Sample
	creditExpiry   map[string]*forecast.ConfiguredCreditCapacity
	overageCredits map[string]*provider.OverageCredits
	creditBalances map[string]*store.CreditBalanceSnapshot
	capacities     map[string]forecast.ResetCapacity
	forecasts      []forecastRow
	statuses       map[string]accountPollStatus
	errors         []string
	daemonState    *store.DaemonState
	dataSource     string
}

type tickMsg struct{}
type refreshMsg struct {
	samples        []store.Sample
	creditExpiry   map[string]*forecast.ConfiguredCreditCapacity
	overageCredits map[string]*provider.OverageCredits
	creditBalances map[string]*store.CreditBalanceSnapshot
	capacities     map[string]forecast.ResetCapacity
	forecasts      []forecastRow
	statuses       map[string]accountPollStatus
	errors         []string
	lastPoll       time.Time
	lastGood       time.Time
	daemonState    *store.DaemonState
	dataSource     string
}

type pollErrorMsg struct{ err error }

type accountPollStatus struct {
	run            store.PollRun
	hasRun         bool
	latestSuccess  time.Time
	latestSampleAt time.Time
	recentErrors   int
}

type forecastRow struct {
	Provider string
	Account  string
	Window   string
	Result   forecast.Result
}

func NewModel(cfg config.Config) Model {
	return NewModelWithLayout(cfg, LayoutAuto)
}

func (m Model) WithVersion(version string) Model {
	m.version = strings.TrimSpace(version)
	if m.version == "" {
		m.version = "dev"
	}
	return m
}

func NewModelWithLayout(cfg config.Config, layout LayoutMode) Model {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = config.DefaultPollInterval
	}
	if layout == "" {
		layout = LayoutAuto
	}
	mode, err := ParseThemeMode(cfg.TUI.Theme)
	if err != nil {
		mode = ThemeAuto
	}
	theme := ThemeForMode(mode, lipgloss.HasDarkBackground())
	return Model{
		cfg:        cfg,
		theme:      theme,
		styles:     newStyles(theme),
		layoutMode: layout,
		staleAfter: staleSampleThreshold(cfg.PollInterval),
		loading:    true,
	}
}

func (m Model) Init() tea.Cmd {
	return tea.Batch(m.refresh(), tickAfter(refreshInterval))
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil
	case tea.KeyMsg:
		switch msg.String() {
		case "q", "ctrl+c", "esc":
			return m, tea.Quit
		case "r":
			m.loading = true
			return m, m.refresh()
		case "p":
			m.loading = true
			return m, tea.Batch(requestPoll(m.cfg), m.refresh())
		}
	case tickMsg:
		m.loading = true
		return m, tea.Batch(m.refresh(), tickAfter(refreshInterval))
	case refreshMsg:
		m.loading = false
		m.samples = msg.samples
		m.creditExpiry = msg.creditExpiry
		m.overageCredits = msg.overageCredits
		m.creditBalances = msg.creditBalances
		m.capacities = msg.capacities
		m.forecasts = msg.forecasts
		m.statuses = msg.statuses
		m.errors = msg.errors
		m.lastPoll = msg.lastPoll
		m.lastGood = msg.lastGood
		m.daemonState = msg.daemonState
		m.dataSource = msg.dataSource
		return m, nil
	case pollErrorMsg:
		m.loading = false
		m.errors = append(m.errors, msg.err.Error())
		return m, nil
	}
	return m, nil
}

func (m Model) View() string {
	var b strings.Builder
	st := m.styles

	b.WriteString(st.title.Render("token-burn"))
	if m.version != "" {
		b.WriteString(st.subtle.Render(" " + m.version))
	}
	if m.loading {
		b.WriteString(st.subtle.Render("  refreshing..."))
	}
	b.WriteString("  ")
	if !m.lastPoll.IsZero() {
		b.WriteString(st.subtle.Render("last poll " + m.lastPoll.Local().Format("15:04:05")))
	} else {
		b.WriteString(st.subtle.Render("waiting for first poll"))
	}
	if !m.lastGood.IsZero() {
		b.WriteString(st.subtle.Render(" · last success " + m.lastGood.Local().Format("15:04:05")))
	} else {
		b.WriteString(st.subtle.Render(" · no successful refresh yet"))
	}
	b.WriteString("\n")
	b.WriteString(st.subtle.Render("q quit  r reload  p poll  " + m.sourceLabel(time.Now())))
	b.WriteString("\n\n")

	if len(m.errors) > 0 {
		b.WriteString(panelAtWidth(st.panelBad, m.width).Render(st.heading.Render("Errors") + "\n" + strings.Join(m.errors, "\n")))
		b.WriteString("\n\n")
	}

	if len(m.samples) == 0 && !m.hasCapacity() {
		prefix := b.String()
		empty := panelAtWidth(st.panel, m.width).Render(st.subtle.Render("No samples yet."))
		if m.height > 0 {
			required := lipgloss.Height(prefix + empty)
			if required > m.height {
				prefix = resizeHintPrefix(prefix, st, required)
			}
		}
		return m.constrainView(prefix + empty)
	}

	prefix := b.String()
	layout := m.usageLayout(false)
	switch m.layoutMode {
	case LayoutCompact:
		layout = m.usageLayout(true)
		layout.mergeBorders = true
	case LayoutUltra:
		layout = m.ultraUsageLayout()
		layout.mergeBorders = true
	case LayoutNormal:
		// Keep the two-line layout even when it exceeds the viewport.
	default:
		if m.width > 0 && m.width < 64 {
			layout = m.usageLayout(true)
		}
	}
	usage := m.renderUsage(layout)
	if m.layoutMode == LayoutAuto && m.height > 0 {
		// Auto mode escalates density in two steps, using the cheaper option
		// whenever it already fits: compact rows first, then merged panel
		// borders only if compact rows alone still overflow the viewport.
		if !layout.compact && lipgloss.Height(prefix+usage) > m.height {
			layout = m.usageLayout(true)
			usage = m.renderUsage(layout)
		}
		if layout.compact && !layout.mergeBorders && lipgloss.Height(prefix+usage) > m.height {
			layout.mergeBorders = true
			usage = m.renderUsage(layout)
		}
	}
	if m.height > 0 {
		required := lipgloss.Height(prefix + usage)
		if required > m.height {
			prefix = resizeHintPrefix(prefix, st, required)
			b.Reset()
			b.WriteString(prefix)
		}
	}
	b.WriteString(usage)
	return m.constrainView(b.String())
}

func requestPoll(cfg config.Config) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), cfg.HTTPTimeout)
		defer cancel()
		if err := daemon.RequestPoll(ctx); err != nil {
			return pollErrorMsg{err: err}
		}
		return nil
	}
}

func resizeHintPrefix(prefix string, st styles, required int) string {
	lines := strings.Split(prefix, "\n")
	if len(lines) < 2 {
		return prefix
	}
	lines[1] = st.warn.Render(fmt.Sprintf("resize: need %d rows", required)) + st.subtle.Render(" · q quit")
	return strings.Join(lines, "\n")
}

func (m Model) constrainView(view string) string {
	if m.width <= 0 {
		return view
	}
	return lipgloss.NewStyle().MaxWidth(max(1, m.width)).Render(view)
}

func (m Model) sourceLabel(now time.Time) string {
	if m.dataSource == "openobserve" {
		return "source OpenObserve"
	}
	return m.daemonPollLabel(now)
}

type usageLayout struct {
	panelWidth   int
	nameWidth    int
	barWidth     int
	compact      bool
	mergeBorders bool
}

func (m Model) usageLayout(compact bool) usageLayout {
	layout := usageLayout{nameWidth: 28, barWidth: 24, compact: compact}
	if m.width <= 0 {
		return layout
	}
	layout.panelWidth = m.width
	frameWidth := m.styles.panel.GetHorizontalFrameSize()
	contentWidth := max(1, m.width-frameWidth)
	if compact {
		if contentWidth < 38 {
			layout.nameWidth = clampInt(contentWidth-10, 4, 12)
			layout.barWidth = 0
			return layout
		}
		layout.nameWidth = clampInt(contentWidth/5, 12, 24)
		layout.barWidth = clampInt(contentWidth-layout.nameWidth-38, 10, 24)
		return layout
	}
	layout.nameWidth = clampInt(contentWidth/4, 16, 28)
	layout.barWidth = clampInt(contentWidth/4, 12, 36)
	return layout
}

func (m Model) ultraUsageLayout() usageLayout {
	layout := m.usageLayout(true)
	layout.barWidth = 0
	if m.width > 0 {
		contentWidth := max(1, m.width-m.styles.panel.GetHorizontalFrameSize())
		layout.nameWidth = clampInt(contentWidth-10, 4, 20)
	}
	return layout
}

func clampInt(value, low, high int) int {
	if value < low {
		return low
	}
	if value > high {
		return high
	}
	return value
}

func panelAtWidth(panel lipgloss.Style, width int) lipgloss.Style {
	if width <= 0 {
		return panel
	}
	return panel.Width(max(1, width-panel.GetHorizontalBorderSize()))
}

// continuationBorder swaps the rounded border's top corners for its
// tee corners, so a panel whose predecessor omitted its bottom border
// (see renderUsage) reads as one shared divider line instead of a
// dangling top edge.
func continuationBorder() lipgloss.Border {
	b := lipgloss.RoundedBorder()
	b.TopLeft = b.MiddleLeft
	b.TopRight = b.MiddleRight
	return b
}

func (m Model) renderUsage(layout usageLayout) string {
	grouped := map[string][]store.Sample{}
	for _, sample := range m.samples {
		key := sample.Provider + "/" + sample.AccountID
		grouped[key] = append(grouped[key], sample)
	}
	for key, c := range m.creditExpiry {
		if c != nil {
			if _, ok := grouped[key]; !ok {
				grouped[key] = nil
			}
		}
	}
	for key, c := range m.creditBalances {
		if c != nil {
			if _, ok := grouped[key]; !ok {
				grouped[key] = nil
			}
		}
	}
	for key, c := range m.overageCredits {
		if c != nil {
			if _, ok := grouped[key]; !ok {
				grouped[key] = nil
			}
		}
	}
	for key, c := range m.capacities {
		if c.OwnedResets != nil {
			if _, ok := grouped[key]; !ok {
				grouped[key] = nil
			}
		}
	}
	forecasts := map[string]forecastRow{}
	for _, row := range m.forecasts {
		forecasts[forecastKey(row.Provider, row.Account, row.Window)] = row
	}
	for _, acct := range m.cfg.Accounts {
		if !acct.IsEnabled() {
			continue
		}
		if acct.Provider == "claude-platform" {
			key := accountKey(acct.Provider, acct.ID)
			if _, ok := grouped[key]; !ok {
				grouped[key] = nil
			}
		}
	}
	keys := sortedKeys(grouped)

	var blocks []string
	for keyIndex, key := range keys {
		rows := grouped[key]
		sort.Slice(rows, func(i, j int) bool { return rows[i].WindowName < rows[j].WindowName })
		var b strings.Builder
		now := time.Now()
		status := m.statuses[key]
		b.WriteString(renderAccountHeader(m.styles, key, rows, status, now))
		if c, ok := m.capacities[key]; ok && c.OwnedResets != nil {
			expiry := "unknown"
			used := "unknown"
			if c.NextExpiry != nil {
				expiry = c.NextExpiry.Local().Format("Jan 02 15:04")
			}
			if c.LastUsed != nil {
				used = c.LastUsed.Local().Format("Jan 02 15:04")
			}
			b.WriteString(fmt.Sprintf("\n  resets owned %d · next expiry %s · last used %s", *c.OwnedResets, expiry, used))
		}
		if c := m.creditBalances[key]; c != nil {
			line := "API balance " + c.Credits.Balance.String()
			if expiry := c.Credits.NextExpiry(now); expiry != nil {
				line += " · next expiry " + expiry.Local().Format("Jan 02 2006")
			}
			line += " · observed " + c.ObservedAt.Local().Format("Jan 02 15:04")
			b.WriteString("\n  " + line)
			for _, grant := range c.Credits.Grants {
				label := grant.Name
				if label == "" {
					label = strings.ReplaceAll(grant.Program, "_", " ")
				}
				if label == "" {
					label = "credit grant"
				}
				line := label + ": " + grant.Remaining.String() + " remaining"
				if grant.Granted != nil {
					line += " of " + grant.Granted.String()
				}
				if grant.ExpiresAt != nil {
					line += " · expires " + grant.ExpiresAt.Local().Format("Jan 02 2006 15:04")
				} else {
					line += " · expiry unknown"
				}
				b.WriteString("\n  " + line)
			}
		}
		if line := creditLine(m.overageCredits[key], m.creditExpiry[key]); line != "" {
			b.WriteString("\n  " + line)
		}
		b.WriteString("\n")
		for _, row := range rows {
			forecastRow, ok := forecasts[forecastKey(row.Provider, row.AccountID, row.WindowName)]
			if !ok {
				b.WriteString(renderUsageLineWithLayout(m.styles, row, nil, now, m.staleAfter, layout))
			} else {
				b.WriteString(renderUsageLineWithLayout(m.styles, row, &forecastRow, now, m.staleAfter, layout))
			}
			b.WriteString("\n")
		}
		panel := panelAtWidth(accountPanelStyle(m.styles, rows, forecasts), layout.panelWidth)
		if layout.mergeBorders {
			if keyIndex > 0 {
				panel = panel.BorderStyle(continuationBorder())
			}
			if keyIndex < len(keys)-1 {
				panel = panel.BorderBottom(false)
			}
		}
		blocks = append(blocks, panel.Render(strings.TrimRight(b.String(), "\n")))
	}
	return lipgloss.JoinVertical(lipgloss.Left, blocks...)
}

func accountHeader(key string, rows []store.Sample) string {
	for _, row := range rows {
		if strings.TrimSpace(row.PlanType) != "" {
			return key + "  " + displayPlanType(row.PlanType)
		}
	}
	return key
}

func renderAccountHeader(st styles, key string, rows []store.Sample, status accountPollStatus, now time.Time) string {
	header := accountHeader(key, rows)
	health := renderAccountHealth(st, status, now)
	if header == key {
		return st.provider.Render(key) + health
	}
	plan := strings.TrimPrefix(header, key)
	return st.provider.Render(key) + st.subtle.Render(plan) + health
}

func displayPlanType(plan string) string {
	plan = strings.TrimSpace(plan)
	if plan == "" {
		return ""
	}
	return strings.ReplaceAll(plan, "_", " ")
}

func accountPanelStyle(st styles, rows []store.Sample, forecasts map[string]forecastRow) lipgloss.Style {
	level := 0
	for _, row := range rows {
		level = max(level, riskLevel(row.UsedPercent))
		if forecastRow, ok := forecasts[forecastKey(row.Provider, row.AccountID, row.WindowName)]; ok {
			if projected := forecastRow.Result.ProjectedResetPercent; projected != nil {
				level = max(level, riskLevel(*projected))
			}
		}
	}
	switch level {
	case 2:
		return st.panelBad
	case 1:
		return st.panelWarn
	default:
		return st.panelGood
	}
}

func riskLevel(percent float64) int {
	switch {
	case percent >= 100:
		return 2
	case percent >= 70:
		return 1
	default:
		return 0
	}
}

func renderAccountHealth(st styles, status accountPollStatus, now time.Time) string {
	if currentPollFailure(status) {
		style := st.bad
		if pollFailureSeverity(status, now) < 2 {
			style = st.warn
		}
		return style.Render("  " + pollFailureSummary(status, now))
	}
	if !status.latestSuccess.IsZero() {
		return st.good.Render("  ok " + formatRelativeTime(status.latestSuccess, now))
	}
	if !status.latestSampleAt.IsZero() {
		return st.warn.Render("  sample " + formatRelativeTime(status.latestSampleAt, now))
	}
	return st.subtle.Render("  no poll yet")
}

func pollFailureSummary(status accountPollStatus, now time.Time) string {
	parts := []string{}
	hasFreshSuccessPrefix := false
	if pollFailureSeverity(status, now) < 2 && !status.latestSuccess.IsZero() {
		parts = append(parts, "ok "+formatRelativeTime(status.latestSuccess, now))
		parts = append(parts, "latest refresh "+pollFailureReason(status.run))
		hasFreshSuccessPrefix = true
	} else {
		parts = append(parts, pollFailureReason(status.run))
	}
	if hasFreshSuccessPrefix {
		// The soft-throttled path already leads with the last successful refresh.
	} else if !status.latestSuccess.IsZero() {
		parts = append(parts, "last success "+formatRelativeTime(status.latestSuccess, now))
	} else if !status.latestSampleAt.IsZero() {
		parts = append(parts, "sample "+formatRelativeTime(status.latestSampleAt, now))
	} else {
		parts = append(parts, "no successful refresh")
	}
	if action := pollFailureAction(status.run); action != "" {
		parts = append(parts, action)
	}
	return strings.Join(parts, " · ")
}

func pollFailureSeverity(status accountPollStatus, now time.Time) int {
	if !currentPollFailure(status) {
		return 0
	}
	code := strings.TrimSpace(status.run.ErrorCode)
	success := latestKnownSuccess(status)
	successAge := time.Duration(0)
	if !success.IsZero() {
		successAge = now.Sub(success)
	}
	switch code {
	case "rate_limited":
		if success.IsZero() || successAge >= time.Hour {
			return 2
		}
		return 1
	case "transient_http_failure":
		if status.recentErrors >= 3 || success.IsZero() || successAge >= 15*time.Minute {
			return 2
		}
		return 1
	}
	return 2
}

func pollFailureReason(run store.PollRun) string {
	code := strings.TrimSpace(run.ErrorCode)
	message := strings.ToLower(run.ErrorMessage)
	switch code {
	case "auth_expired":
		return "auth expired"
	case "auth_missing":
		return "auth missing"
	case "rate_limited":
		return "rate limited"
	case "transient_http_failure":
		if strings.Contains(message, "no such host") || strings.Contains(message, "bad file descriptor") || strings.Contains(message, "dial tcp") {
			return "network error"
		}
		return "http error"
	case "invalid_response":
		return "invalid response"
	}
	if code != "" {
		return strings.ReplaceAll(code, "_", " ")
	}
	return "poll failed"
}

func pollFailureAction(run store.PollRun) string {
	provider := strings.ToLower(strings.TrimSpace(run.Provider))
	code := strings.TrimSpace(run.ErrorCode)
	switch {
	case provider == "claude-platform" && (code == "auth_expired" || code == "auth_missing"):
		return "Console login required; reimport sessionKey"
	case provider == "antigravity" && code == "auth_expired":
		return "run: agy models"
	case provider == "copilot" && code == "auth_missing":
		return "check: gh auth status"
	}
	return ""
}

// daemonPollLabel shows the daemon's polling cadence only while its published
// state is a live lease. A stopped or crashed daemon cannot renew the lease, so
// the label eventually falls back to the configured interval.
func (m Model) daemonPollLabel(now time.Time) string {
	if daemonStateIsLive(m.daemonState, now, m.cfg.HTTPTimeout) {
		return "daemon poll " + formatDuration(m.daemonState.PollInterval)
	}
	return "daemon poll " + formatDuration(m.cfg.PollInterval) + " (config)"
}

func daemonStateIsLive(state *store.DaemonState, now time.Time, httpTimeout time.Duration) bool {
	if state == nil || state.UpdatedAt.IsZero() || state.PollInterval <= 0 {
		return false
	}

	if httpTimeout <= 0 {
		httpTimeout = config.DefaultHTTPTimeout
	}

	// Once the timer fires, allow one provider timeout for the next poll to
	// finish and one TUI refresh interval for the result to become visible.
	// UpdatedAt plus PollInterval is the hard upper bound; an explicit earlier
	// NextPollAt can shorten, but never extend, a malformed lease.
	grace := httpTimeout + refreshInterval
	leaseExpiresAt := state.UpdatedAt.Add(state.PollInterval + grace)
	if state.NextPollAt != nil && !state.NextPollAt.IsZero() {
		scheduledExpiry := state.NextPollAt.Add(grace)
		if scheduledExpiry.Before(leaseExpiresAt) {
			leaseExpiresAt = scheduledExpiry
		}
	}
	return now.Before(leaseExpiresAt)
}

func (m Model) refresh() tea.Cmd {
	cfg := m.cfg
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), cfg.HTTPTimeout)
		defer cancel()
		now := time.Now()
		if cfg.OTel.Read.Mode == "openobserve" {
			return remoteRefresh(ctx, cfg, now)
		}
		local := localRefresh(ctx, cfg, now)
		localFresh := !local.lastGood.IsZero() && now.Sub(local.lastGood) <= staleSampleThreshold(cfg.PollInterval)
		if cfg.OTel.Read.Mode != "auto" || localFresh {
			return local
		}
		remote := remoteRefresh(ctx, cfg, now)
		if len(remote.samples) == 0 && len(remote.errors) > 0 && len(local.errors) > 0 {
			remote.errors = append(local.errors, remote.errors...)
		}
		return remote
	}
}

func localRefresh(ctx context.Context, cfg config.Config, now time.Time) refreshMsg {
	db, err := store.Open(ctx, cfg.DatabasePath)
	if err != nil {
		return refreshMsg{errors: []string{err.Error()}, lastPoll: now}
	}
	defer db.Close()

	var errors []string
	pollStatus := map[string]accountPollStatus{}
	capacities := map[string]forecast.ResetCapacity{}
	overageCredits := map[string]*provider.OverageCredits{}
	creditBalances := map[string]*store.CreditBalanceSnapshot{}
	creditExpiry := map[string]*forecast.ConfiguredCreditCapacity{}

	var samples []store.Sample
	for _, acct := range cfg.Accounts {
		if !acct.IsEnabled() {
			continue
		}
		credit, err := db.LatestCreditBalance(ctx, acct.Provider, acct.ID)
		if err != nil {
			errors = append(errors, err.Error())
		} else {
			creditBalances[accountKey(acct.Provider, acct.ID)] = credit
		}
		credits, err := db.LatestOverageCredits(ctx, acct.Provider, acct.ID)
		if err != nil {
			errors = append(errors, err.Error())
		} else {
			overageCredits[accountKey(acct.Provider, acct.ID)] = credits
		}
		creditExpiry[accountKey(acct.Provider, acct.ID)] = forecast.CreditExpiry(cfg.CreditGrants[acct.Provider], credits, now)
		h, err := db.ResetHistory(ctx, acct.Provider, acct.ID)
		if err != nil {
			errors = append(errors, err.Error())
		} else {
			capacities[accountKey(acct.Provider, acct.ID)] = forecast.Capacity(h.Summary, h.Credits, h.Events, now)
		}
		status, err := latestPollStatus(ctx, db, acct.Provider, acct.ID, now)
		if err != nil {
			errors = append(errors, err.Error())
		} else {
			pollStatus[accountKey(acct.Provider, acct.ID)] = status
		}

		latest, err := db.LatestSamples(ctx, acct.Provider, acct.ID)
		if err != nil {
			errors = append(errors, err.Error())
			continue
		}
		samples = append(samples, latest...)
		if sampleAt := latestSampleTime(latest); !sampleAt.IsZero() {
			key := accountKey(acct.Provider, acct.ID)
			status := pollStatus[key]
			status.latestSampleAt = sampleAt
			if status.latestSuccess.IsZero() {
				status.latestSuccess = sampleAt
			}
			pollStatus[key] = status
		}
	}
	forecasts := buildForecastRows(ctx, db, samples, now)
	var daemonState *store.DaemonState
	if state, ok, err := db.LatestDaemonState(ctx); err != nil {
		errors = append(errors, err.Error())
	} else if ok {
		daemonState = &state
	}
	return refreshMsg{
		samples:        samples,
		capacities:     capacities,
		overageCredits: overageCredits,
		creditBalances: creditBalances,
		creditExpiry:   creditExpiry,
		forecasts:      forecasts,
		statuses:       pollStatus,
		errors:         errors,
		lastPoll:       latestPollOrSampleTime(pollStatus, samples),
		lastGood:       latestSuccessTime(pollStatus, samples),
		daemonState:    daemonState,
		dataSource:     "sqlite",
	}
}

func remoteRefresh(ctx context.Context, cfg config.Config, now time.Time) refreshMsg {
	snapshot, err := otelread.NewClient(cfg.OTel.Read).Fetch(ctx, now)
	if err != nil {
		return refreshMsg{errors: []string{err.Error()}, lastPoll: now}
	}
	samples := make([]store.Sample, 0, len(snapshot.Samples))
	for _, sample := range snapshot.Samples {
		if cfg.IsAccountDisabled(sample.Provider, sample.AccountID) {
			continue
		}
		samples = append(samples, sample)
	}
	forecasts := make([]forecastRow, 0, len(snapshot.Forecasts))
	for _, row := range snapshot.Forecasts {
		if cfg.IsAccountDisabled(row.Provider, row.Account) {
			continue
		}
		forecasts = append(forecasts, forecastRow{Provider: row.Provider, Account: row.Account, Window: row.Window, Result: row.Result})
	}
	statuses := map[string]accountPollStatus{}
	for _, sample := range samples {
		key := accountKey(sample.Provider, sample.AccountID)
		status := statuses[key]
		if sample.ObservedAt.After(status.latestSuccess) {
			status.latestSuccess = sample.ObservedAt
			status.latestSampleAt = sample.ObservedAt
		}
		statuses[key] = status
	}
	creditExpiry := map[string]*forecast.ConfiguredCreditCapacity{}
	for _, a := range cfg.Accounts {
		if !a.IsEnabled() {
			continue
		}
		creditExpiry[accountKey(a.Provider, a.ID)] = forecast.CreditExpiry(cfg.CreditGrants[a.Provider], nil, now)
	}
	latest := latestSampleTime(samples)
	return refreshMsg{creditExpiry: creditExpiry, samples: samples, forecasts: forecasts, statuses: statuses, lastPoll: latest, lastGood: latest, dataSource: "openobserve"}
}

func latestPollStatus(ctx context.Context, db *store.Store, providerName, accountID string, now time.Time) (accountPollStatus, error) {
	since := now.Add(-7 * 24 * time.Hour)
	runs, err := db.PollRuns(ctx, store.PollRunFilter{
		Provider:  providerName,
		AccountID: accountID,
		Since:     &since,
	})
	if err != nil {
		return accountPollStatus{}, err
	}
	if len(runs) == 0 {
		return accountPollStatus{}, nil
	}
	status := accountPollStatus{run: runs[len(runs)-1], hasRun: true}
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].Status == "success" {
			status.latestSuccess = runs[i].StartedAt
			break
		}
	}
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].Status != "error" {
			break
		}
		status.recentErrors++
	}
	return status, nil
}

func pollStatusErrors(statuses map[string]accountPollStatus) []string {
	var keys []string
	for key := range statuses {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var errors []string
	for _, key := range keys {
		status := statuses[key]
		if !currentPollFailure(status) {
			continue
		}
		message := strings.TrimSpace(status.run.ErrorMessage)
		if message == "" {
			message = strings.TrimSpace(status.run.ErrorCode)
		}
		if message == "" {
			message = "poll failed"
		}
		errors = append(errors, fmt.Sprintf("%s latest poll failed: %s", key, message))
	}
	return errors
}

func latestPollOrSampleTime(statuses map[string]accountPollStatus, samples []store.Sample) time.Time {
	latest := latestSampleTime(samples)
	for _, status := range statuses {
		if status.hasRun && status.run.StartedAt.After(latest) {
			latest = status.run.StartedAt
		}
	}
	return latest
}

func formatProjectedPercent(percent float64) string {
	if percent > 999 {
		return ">999%"
	}
	return fmt.Sprintf("%.0f%%", percent)
}

func latestSuccessTime(statuses map[string]accountPollStatus, samples []store.Sample) time.Time {
	latest := latestSampleTime(samples)
	for _, status := range statuses {
		if status.latestSuccess.After(latest) {
			latest = status.latestSuccess
		}
	}
	return latest
}

func latestKnownSuccess(status accountPollStatus) time.Time {
	if status.latestSuccess.After(status.latestSampleAt) {
		return status.latestSuccess
	}
	return status.latestSampleAt
}

func currentPollFailure(status accountPollStatus) bool {
	if !status.hasRun || status.run.Status != "error" {
		return false
	}
	success := latestKnownSuccess(status)
	return success.IsZero() || status.run.StartedAt.After(success)
}

func latestSampleTime(samples []store.Sample) time.Time {
	var latest time.Time
	for _, sample := range samples {
		if sample.ObservedAt.After(latest) {
			latest = sample.ObservedAt
		}
	}
	return latest
}

func buildForecastRows(ctx context.Context, db *store.Store, samples []store.Sample, now time.Time) []forecastRow {
	var out []forecastRow
	since := now.Add(-7 * 24 * time.Hour)
	for _, sample := range samples {
		history, err := db.History(ctx, store.HistoryFilter{
			Provider:   sample.Provider,
			AccountID:  sample.AccountID,
			WindowName: sample.WindowName,
			Since:      &since,
		})
		if err != nil {
			continue
		}
		observations := make([]forecast.Observation, 0, len(history))
		for _, item := range history {
			observations = append(observations, forecast.Observation{
				ObservedAt:  item.ObservedAt,
				UsedPercent: item.UsedPercent,
				ResetAt:     item.ResetAt,
			})
		}
		out = append(out, forecastRow{
			Provider: sample.Provider,
			Account:  sample.AccountID,
			Window:   sample.WindowName,
			Result:   forecast.Calculate(observations, now),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		a := out[i].Provider + out[i].Account + out[i].Window
		b := out[j].Provider + out[j].Account + out[j].Window
		return a < b
	})
	return out
}

func tickAfter(d time.Duration) tea.Cmd {
	return tea.Tick(d, func(time.Time) tea.Msg { return tickMsg{} })
}

func renderUsageLine(st styles, sample store.Sample, forecastRow *forecastRow, now time.Time, staleAfter time.Duration) string {
	return renderUsageLineWithLayout(st, sample, forecastRow, now, staleAfter, usageLayout{nameWidth: 28, barWidth: 24})
}

func renderUsageLineWithLayout(st styles, sample store.Sample, forecastRow *forecastRow, now time.Time, staleAfter time.Duration, layout usageLayout) string {
	color := st.good
	switch {
	case sample.UsedPercent >= 90:
		color = st.bad
	case sample.UsedPercent >= 70:
		color = st.warn
	}
	reset := ""
	if sample.ResetAt != nil {
		reset = "resets " + formatRelativeTime(*sample.ResetAt, now)
	}
	stale := staleSampleLabel(sample, now, staleAfter)
	expired := resetExpiredLabel(sample, now)
	detail := renderDetail(st, reset, forecastRow, sample, now, stale != "" || expired != "")
	if stale != "" {
		if detail == "" {
			detail = st.warn.Render(stale)
		} else {
			detail = st.warn.Render(stale) + st.subtle.Render(" · ") + detail
		}
	}
	if expired != "" {
		if detail == "" {
			detail = st.warn.Render(expired)
		} else {
			detail = detail + st.subtle.Render(" · ") + st.warn.Render(expired)
		}
	}
	nameWidth := max(1, layout.nameWidth)
	name := fmt.Sprintf("%-*s", nameWidth, truncateCell(displayWindowName(sample.WindowName), nameWidth))
	line := "  " + st.heading.Render(name)
	if layout.barWidth > 0 {
		line += " " + renderBarWidthWithReset(st, sample.UsedPercent, projectedResetPercent(forecastRow), color, layout.barWidth, sample.ResetAt, sample.WindowSeconds, now)
	}
	line += " " + color.Render(fmt.Sprintf("%5.1f%%", sample.UsedPercent))
	if layout.compact {
		if detail == "" {
			return line
		}
		separator := st.subtle.Render(" · ")
		if layout.panelWidth > 0 {
			contentWidth := max(1, layout.panelWidth-st.panel.GetHorizontalFrameSize())
			available := contentWidth - lipgloss.Width(line) - lipgloss.Width(separator)
			if available <= 0 {
				return line
			}
			detail = ansi.Truncate(detail, available, "…")
		}
		return line + separator + detail
	}
	return fmt.Sprintf("%s\n  %-*s %s", line, nameWidth, "", detail)
}

func staleSampleLabel(sample store.Sample, now time.Time, staleAfter time.Duration) string {
	if sample.ObservedAt.IsZero() {
		return ""
	}
	if now.Sub(sample.ObservedAt) <= staleAfter {
		return ""
	}
	return "stale " + formatRelativeTime(sample.ObservedAt, now)
}

func resetExpiredLabel(sample store.Sample, now time.Time) string {
	if sample.ResetAt == nil || sample.ResetAt.After(now) {
		return ""
	}
	return "reset expired"
}

func staleSampleThreshold(pollInterval time.Duration) time.Duration {
	if pollInterval <= 0 {
		pollInterval = config.DefaultPollInterval
	}
	threshold := 3 * pollInterval
	if threshold < 15*time.Minute {
		return 15 * time.Minute
	}
	return threshold
}

func renderDetail(st styles, reset string, forecastRow *forecastRow, sample store.Sample, now time.Time, suppressForecast bool) string {
	var parts []string
	if reset != "" && !suppressForecast {
		parts = append(parts, st.subtle.Render(reset))
	}
	if suppressForecast {
		return strings.Join(parts, st.subtle.Render(" · "))
	}
	if forecastRow == nil {
		parts = append(parts, st.subtle.Render("need history"))
		return strings.Join(parts, st.subtle.Render(" · "))
	}
	parts = append(parts, renderInlineForecast(st, *forecastRow, sample, now)...)
	return strings.Join(parts, st.subtle.Render(" · "))
}

func accountKey(providerName, accountID string) string {
	return providerName + "/" + accountID
}

func renderBar(st styles, percent float64, projected *float64, color lipgloss.Style) string {
	return renderBarWidth(st, percent, projected, color, 24)
}

func renderBarWidth(st styles, percent float64, projected *float64, color lipgloss.Style, width int) string {
	return renderBarWidthWithReset(st, percent, projected, color, width, nil, nil, time.Time{})
}

func renderBarWidthWithReset(st styles, percent float64, projected *float64, color lipgloss.Style, width int, resetAt *time.Time, windowSeconds *int, now time.Time) string {
	width = max(1, width)
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	filled := int((percent/100)*float64(width) + 0.5)
	if filled > width {
		filled = width
	}

	projectedFilled := filled
	forecastStyle := st.subtle
	if projected != nil {
		value := *projected
		if value < percent {
			value = percent
		}
		if value > 100 {
			value = 100
		}
		projectedFilled = int((value/100)*float64(width) + 0.5)
		if projectedFilled > width {
			projectedFilled = width
		}
		switch {
		case value >= 100:
			forecastStyle = st.bad
		case value >= 70:
			forecastStyle = st.warn
		default:
			forecastStyle = st.good
		}
	}

	marker := -1
	if resetAt != nil && windowSeconds != nil && *windowSeconds > 0 && resetAt.After(now) {
		duration := time.Duration(*windowSeconds) * time.Second
		remaining := resetAt.Sub(now)
		if remaining <= duration {
			elapsedFraction := float64(duration-remaining) / float64(duration)
			marker = min(width-1, max(0, int(elapsedFraction*float64(width))))
		}
	}

	var b strings.Builder
	b.WriteString("[")
	for i := 0; i < width; i++ {
		switch {
		case i == marker:
			markerColor := st.barBg.GetForeground()
			colored := false
			if i < filled {
				markerColor = color.GetForeground()
				colored = true
			} else if i < projectedFilled {
				markerColor = forecastStyle.GetForeground()
				colored = true
			}
			if colored {
				b.WriteString(st.resetMark.Background(markerColor).Render("│"))
			} else {
				b.WriteString(st.resetMark.Render("│"))
			}
		case i < filled:
			b.WriteString(color.Render("█"))
		case i < projectedFilled:
			b.WriteString(forecastStyle.Render("▒"))
		default:
			b.WriteString(st.barBg.Render("─"))
		}
	}
	b.WriteString("]")
	return b.String()
}

func projectedResetPercent(row *forecastRow) *float64 {
	if row == nil {
		return nil
	}
	return row.Result.ProjectedResetPercent
}

func renderInlineForecast(st styles, row forecastRow, sample store.Sample, now time.Time) []string {
	if row.Result.BurnRatePercentPerHour == nil {
		message := ""
		switch row.Result.InsufficientDataReason {
		case "":
			message = "need history"
		case "one_sample":
			message = "need another sample"
		case "no_samples":
			message = "no history"
		case "flat_usage":
			message = "flat usage"
		default:
			message = row.Result.InsufficientDataReason
		}
		return []string{st.subtle.Render(message)}
	}
	rateStyle := forecastValueStyle(st, sample.UsedPercent)
	if row.Result.ProjectedResetPercent != nil {
		rateStyle = forecastValueStyle(st, *row.Result.ProjectedResetPercent)
	}
	parts := []string{rateStyle.Render(fmt.Sprintf("%.1f%%/h", *row.Result.BurnRatePercentPerHour))}
	if row.Result.ProjectedResetPercent != nil {
		projected := *row.Result.ProjectedResetPercent
		parts = append(parts, forecastValueStyle(st, projected).Render("reset ~"+formatProjectedPercent(projected)))
	}
	if row.Result.Estimated100At != nil {
		if sample.ResetAt != nil && row.Result.Estimated100At.After(*sample.ResetAt) {
			parts = append(parts, st.good.Render("reset first"))
		} else {
			parts = append(parts, st.bad.Render("100% "+formatRelativeTime(*row.Result.Estimated100At, now)))
		}
	} else if row.Result.Estimated90At != nil {
		if sample.ResetAt != nil && row.Result.Estimated90At.After(*sample.ResetAt) {
			parts = append(parts, st.good.Render("reset first"))
		} else {
			parts = append(parts, st.warn.Render("90% "+formatRelativeTime(*row.Result.Estimated90At, now)))
		}
	}
	return parts
}

func forecastValueStyle(st styles, percent float64) lipgloss.Style {
	switch {
	case percent >= 100:
		return st.bad
	case percent >= 70:
		return st.warn
	default:
		return st.good
	}
}

func displayWindowName(name string) string {
	if strings.HasPrefix(name, "additional_") {
		switch {
		case strings.HasSuffix(name, "_primary"):
			return "additional primary"
		case strings.HasSuffix(name, "_secondary"):
			return "additional secondary"
		}
	}
	name = strings.TrimPrefix(name, "additional_codex_")
	name = strings.ReplaceAll(name, "_", " ")
	return name
}

func formatRelativeTime(target, now time.Time) string {
	if now.IsZero() {
		now = time.Now()
	}
	d := target.Sub(now)
	prefix := "in "
	if d < 0 {
		d = -d
		prefix = ""
	}
	if d < time.Minute {
		if prefix == "" {
			return "now"
		}
		return "in <1m"
	}

	rounded := d.Round(time.Minute)
	days := int(rounded / (24 * time.Hour))
	rounded -= time.Duration(days) * 24 * time.Hour
	hours := int(rounded / time.Hour)
	rounded -= time.Duration(hours) * time.Hour
	minutes := int(rounded / time.Minute)

	var parts []string
	if days > 0 {
		parts = append(parts, fmt.Sprintf("%dd", days))
	}
	if hours > 0 && len(parts) < 2 {
		parts = append(parts, fmt.Sprintf("%dh", hours))
	}
	if days == 0 && minutes > 0 && len(parts) < 2 {
		parts = append(parts, fmt.Sprintf("%dm", minutes))
	}
	if len(parts) == 0 {
		parts = append(parts, "<1m")
	}
	value := strings.Join(parts, " ")
	if prefix == "" {
		return value + " ago"
	}
	return prefix + value
}

func formatDuration(value time.Duration) string {
	if value <= 0 {
		value = config.DefaultPollInterval
	}
	if value%time.Hour == 0 {
		return fmt.Sprintf("%dh", int(value/time.Hour))
	}
	if value%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(value/time.Minute))
	}
	if value%time.Second == 0 {
		return fmt.Sprintf("%ds", int(value/time.Second))
	}
	return value.String()
}

func truncateCell(value string, width int) string {
	if width <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= width {
		return value
	}
	if width == 1 {
		return "…"
	}
	return string(runes[:width-1]) + "…"
}

func forecastKey(provider, account, window string) string {
	return provider + "\x00" + account + "\x00" + window
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (m Model) hasCapacity() bool {
	for _, acct := range m.cfg.Accounts {
		if acct.IsEnabled() && acct.Provider == "claude-platform" {
			return true
		}
	}
	for _, c := range m.creditBalances {
		if c != nil {
			return true
		}
	}
	for _, c := range m.creditExpiry {
		if c != nil {
			return true
		}
	}
	for _, c := range m.overageCredits {
		if c != nil {
			return true
		}
	}
	for _, c := range m.capacities {
		if c.OwnedResets != nil {
			return true
		}
	}
	return false
}

// creditLine folds live overage credits and the next configured expiry into
// one dashboard line, e.g. "credits 62,750 · 62,500 expire Dec 31 (configured)".
func creditLine(live *provider.OverageCredits, expiry *forecast.ConfiguredCreditCapacity) string {
	if live == nil && expiry == nil {
		return ""
	}
	balance := "unknown"
	if live != nil {
		switch {
		case live.Unlimited:
			balance = "unlimited"
		case live.Balance != "":
			balance = formatCredits(live.Balance)
		}
	}
	line := "credits " + balance
	if expiry != nil {
		amount := "unknown amount"
		if expiry.AmountExpiring != nil {
			amount = formatCredits(strconv.FormatFloat(*expiry.AmountExpiring, 'f', -1, 64))
		}
		line += fmt.Sprintf(" · %s expire %s (configured)", amount, expiry.NextExpiry.Local().Format("Jan 02 2006"))
	}
	if live != nil && live.OverageLimitReached {
		line += " · overage limit reached"
	}
	return line
}

// formatCredits renders a decimal credit amount with thousands separators and
// without trailing zero decimals; unparsable input is returned unchanged.
func formatCredits(s string) string {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return s
	}
	sign := ""
	if v < 0 {
		sign, v = "-", -v
	}
	digits, frac, _ := strings.Cut(strconv.FormatFloat(math.Round(v*100)/100, 'f', -1, 64), ".")
	if frac != "" {
		frac = "." + frac
	}
	var b strings.Builder
	for i, r := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return sign + b.String() + frac
}

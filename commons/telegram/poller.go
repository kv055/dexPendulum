package telegram

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// OffsetStore persists the next getUpdates offset per bot so a restart neither
// replays handled updates nor loses unhandled ones.
type OffsetStore interface {
	// LoadOffset returns the stored next offset; found=false when the bot has
	// never been polled.
	LoadOffset(ctx context.Context, botID int64) (offset int64, found bool, err error)
	SaveOffset(ctx context.Context, botID int64, offset int64) error
}

// UpdateHandler handles one update. A non-nil error means "not handled": the
// poller retries the same update and does not advance the offset.
type UpdateHandler func(ctx context.Context, u ReceivedUpdate) error

// PollerSettings reports the current bot token and whether this process should
// consume updates via getUpdates (false while a webhook is configured or the
// bot is not set up). It is read before every poll, so settings reloads take
// effect on the next iteration; call Reload to cut a running long poll short.
type PollerSettings func() (token string, active bool)

// UpdatePoller is the getUpdates consumer used when no public webhook exists.
// Telegram allows exactly one consumer per bot (a webhook or one poller), so a
// deployment must run at most one UpdatePoller per bot token.
type UpdatePoller struct {
	settings PollerSettings
	offsets  OffsetStore
	handle   UpdateHandler
	http     *http.Client
	log      *slog.Logger

	// PollTimeout is the getUpdates long-poll window.
	PollTimeout time.Duration
	// IdleInterval is how often an inactive poller re-checks its settings.
	IdleInterval time.Duration
	// RetryBackoff is the pause after an API or handler error.
	RetryBackoff time.Duration
	// MaxAttempts bounds handler retries for one update before it is skipped,
	// so one poisoned update cannot block every later button press.
	MaxAttempts int

	reload chan struct{}
	mu     sync.Mutex
	cancel context.CancelFunc
}

// NewUpdatePoller builds a poller. httpClient may be nil; its timeout must
// exceed PollTimeout, so the default is 30s polls with a 45s client timeout.
func NewUpdatePoller(settings PollerSettings, offsets OffsetStore, handle UpdateHandler, httpClient *http.Client, log *slog.Logger) *UpdatePoller {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 45 * time.Second}
	}
	if log == nil {
		log = slog.Default()
	}
	return &UpdatePoller{
		settings:     settings,
		offsets:      offsets,
		handle:       handle,
		http:         httpClient,
		log:          log,
		PollTimeout:  30 * time.Second,
		IdleInterval: PollInterval,
		RetryBackoff: 5 * time.Second,
		MaxAttempts:  10,
		reload:       make(chan struct{}, 1),
	}
}

// Reload makes the poller re-read its settings now, aborting an in-flight long
// poll. Call it after the Telegram settings change.
func (p *UpdatePoller) Reload() {
	select {
	case p.reload <- struct{}{}:
	default:
	}
	p.mu.Lock()
	if p.cancel != nil {
		p.cancel()
	}
	p.mu.Unlock()
}

// BotID returns the numeric bot id prefix of a token ("123:abc" → 123), or 0.
func BotID(token string) int64 {
	head, _, _ := strings.Cut(strings.TrimSpace(token), ":")
	id, err := strconv.ParseInt(head, 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// Run polls until ctx ends.
func (p *UpdatePoller) Run(ctx context.Context) {
	var (
		current  string // token the poller is attached to; "" = inactive
		offset   int64
		attempts = map[int64]int{}
	)
	for ctx.Err() == nil {
		token, active := p.settings()
		token = strings.TrimSpace(token)
		if !active || token == "" {
			if current != "" {
				p.log.Info("telegram poller: stopped (webhook configured or bot not set up)")
				current = ""
			}
			p.wait(ctx, p.IdleInterval)
			continue
		}
		if token != current {
			next, err := p.attach(ctx, token)
			if err != nil {
				p.log.Warn("telegram poller: attach failed", "error", err)
				p.wait(ctx, p.RetryBackoff)
				continue
			}
			current, offset = token, next
			clear(attempts)
			p.log.Info("telegram poller: consuming updates via getUpdates", "bot_id", BotID(token), "offset", offset)
		}

		pollCtx, cancel := context.WithCancel(ctx)
		p.mu.Lock()
		p.cancel = cancel
		p.mu.Unlock()
		updates, err := GetUpdatesWithToken(pollCtx, token, offset, int(p.PollTimeout/time.Second), p.http)
		reloaded := pollCtx.Err() != nil
		cancel()
		p.mu.Lock()
		p.cancel = nil
		p.mu.Unlock()
		if err != nil {
			if reloaded || ctx.Err() != nil {
				continue
			}
			if IsConflict(err) {
				// A webhook was registered behind our back (or a second poller
				// runs). Re-attach, which deletes the webhook again.
				p.log.Warn("telegram poller: getUpdates conflict; re-attaching", "error", err)
				current = ""
			} else {
				p.log.Warn("telegram poller: getUpdates failed", "error", err)
			}
			p.wait(ctx, p.RetryBackoff)
			continue
		}
		offset = p.process(ctx, token, offset, updates, attempts)
	}
}

// attach deletes any webhook and loads the persisted offset. On a bot's first
// activation the backlog is skipped: replaying day-old button presses could
// act on decisions the operator no longer means.
func (p *UpdatePoller) attach(ctx context.Context, token string) (int64, error) {
	if err := DeleteWebhookWithToken(ctx, token, p.http); err != nil {
		return 0, err
	}
	botID := BotID(token)
	offset, found, err := p.offsets.LoadOffset(ctx, botID)
	if err != nil {
		return 0, err
	}
	if found {
		return offset, nil
	}
	last, err := GetUpdatesWithToken(ctx, token, -1, 0, p.http)
	if err != nil {
		return 0, err
	}
	offset = 0
	if len(last) > 0 {
		offset = last[len(last)-1].UpdateID + 1
		p.log.Warn("telegram poller: first activation, skipping pending updates", "bot_id", botID, "next_offset", offset)
	}
	if err := p.offsets.SaveOffset(ctx, botID, offset); err != nil {
		return 0, err
	}
	return offset, nil
}

// process handles updates in order and persists the offset after each handled
// update. It stops at the first failure so that update is fetched again.
func (p *UpdatePoller) process(ctx context.Context, token string, offset int64, updates []ReceivedUpdate, attempts map[int64]int) int64 {
	botID := BotID(token)
	for _, u := range updates {
		if u.UpdateID < offset {
			continue
		}
		if err := p.handle(ctx, u); err != nil {
			attempts[u.UpdateID]++
			n := attempts[u.UpdateID]
			if n < p.MaxAttempts && ctx.Err() == nil {
				p.log.Warn("telegram poller: update not handled; will retry", "update_id", u.UpdateID, "attempt", n, "error", err)
				p.wait(ctx, p.RetryBackoff)
				return offset
			}
			p.log.Error("telegram poller: giving up on update", "update_id", u.UpdateID, "attempts", n, "error", err)
		}
		delete(attempts, u.UpdateID)
		offset = u.UpdateID + 1
		if err := p.offsets.SaveOffset(ctx, botID, offset); err != nil {
			// Telegram also forgets updates below the next getUpdates offset, so
			// the in-memory offset stays authoritative until the next save.
			p.log.Warn("telegram poller: persist offset failed", "offset", offset, "error", err)
		}
	}
	return offset
}

func (p *UpdatePoller) wait(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-p.reload:
	case <-t.C:
	}
}

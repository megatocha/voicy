// SPDX-License-Identifier: Apache-2.0
package bot

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/asterfield-dev/tg"
	"github.com/asterfield-dev/voicy/internal/db"
	"github.com/asterfield-dev/voicy/internal/decide"
	"github.com/asterfield-dev/voicy/internal/deepgram"
	"github.com/asterfield-dev/voicy/internal/i18n"
	"github.com/asterfield-dev/voicy/internal/media"
	"github.com/asterfield-dev/voicy/internal/metrics"
	"github.com/asterfield-dev/voicy/internal/settings"
	"github.com/asterfield-dev/voicy/internal/stats"
	"github.com/asterfield-dev/voicy/internal/transcript"
)

const (
	maxUpdateRetries       = 3
	defaultMaxMediaBytes   = int64(20 << 20)
	defaultMaxMediaSeconds = 3600
	defaultWorkers         = 4
	defaultExtractAbove    = int64(20 << 20)
	defaultStatsTTL        = 5 * time.Minute

	// Telegram clears a chat action after five seconds, so a single call is
	// invisible for anything but the shortest clip.
	chatActionInterval = 4 * time.Second
)

type Store interface {
	Touch(context.Context, tg.User, *tg.Chat) error
	GetCached(ctx context.Context, fileID, variant string) (db.Cached, bool, error)
	TranscriptByToken(ctx context.Context, userID int64, token string) (db.Cached, bool, error)
	SaveTranscript(ctx context.Context, fileID, uniqueID, kind, variant string, res deepgram.Result) error
	CreateJob(ctx context.Context, updateID, messageID, userID, chatID int64, kind, fileID, variant, retrievalToken string) (db.Job, error)
	CompleteJob(ctx context.Context, id int64, status, errCode string, cacheHit bool, res deepgram.Result) error
	BilledAudioSince(ctx context.Context, userID int64, since time.Time) ([]db.BilledAudio, error)
	MarkDelivered(ctx context.Context, id int64) error
	FailUpdate(ctx context.Context, updateID int64, errCode string) error
	UserSettings(ctx context.Context, userID int64) (settings.Settings, error)
	SetSetting(ctx context.Context, userID int64, key string, value bool) (settings.Settings, error)
	SetSTTLanguage(ctx context.Context, userID int64, language string) (settings.Settings, error)
	SetLanguage(ctx context.Context, userID int64, lang string) error
	ClearLanguage(ctx context.Context, userID int64) error
	EffectiveLanguage(ctx context.Context, userID int64) (string, bool, error)
	UserStats(context.Context, int64) (stats.Snapshot, error)
	GlobalStats(context.Context) (stats.Snapshot, error)
	Offset(context.Context) (int64, error)
	AdvanceOffset(context.Context, int64) error
}

type Telegram interface {
	DeleteWebhook(context.Context) error
	GetUpdates(context.Context, int64, int) ([]tg.Update, error)
	GetMe(context.Context) (tg.Me, error)
	SetMyCommandsForScope(context.Context, []tg.BotCommand, *tg.BotCommandScope) error
	SendMessage(context.Context, int64, string, *tg.InlineKeyboardMarkup) (tg.Message, error)
	SendEphemeralMessage(context.Context, int64, int64, int64, string, *tg.InlineKeyboardMarkup) (tg.Message, error)
	SendRichHTML(context.Context, int64, int64, int, string, *tg.InlineKeyboardMarkup, ...tg.RichOption) (tg.Message, error)
	EditEphemeralMessageText(ctx context.Context, chatID, receiverUserID, ephemeralMessageID int64, text string, markup *tg.InlineKeyboardMarkup) error
	EditEphemeralRichHTML(ctx context.Context, chatID, receiverUserID, ephemeralMessageID int64, body string, markup *tg.InlineKeyboardMarkup, opts ...tg.RichOption) error
	EditMessageText(context.Context, int64, int64, string, *tg.InlineKeyboardMarkup) error
	EditMessageRichHTML(ctx context.Context, chatID, messageID int64, body string, markup *tg.InlineKeyboardMarkup, opts ...tg.RichOption) error
	DeleteMessage(context.Context, int64, int64) error
	DeleteEphemeralMessage(ctx context.Context, chatID, receiverUserID, ephemeralMessageID int64) error
	AnswerCallbackQuery(context.Context, string, string) error
	SendChatAction(context.Context, int64, int, string) error
	GetFile(context.Context, string) (tg.File, error)
	DownloadToFile(ctx context.Context, filePath, dst string, maxBytes int64) error
}

type STT interface {
	Transcribe(ctx context.Context, path string, contentType string, opts deepgram.Options) (deepgram.Result, error)
}

type Bot struct {
	store        Store
	tg           Telegram
	stt          STT
	log          *slog.Logger
	self         string
	lastPoll     atomic.Int64
	ready        atomic.Bool
	maxBytes     int64
	maxSecs      int
	workers      int
	stats        *statsCache
	extractor    *media.Extractor
	tmpDir       string
	extractAbove int64
	// dailyAudio is how much audio one person may have sent to Deepgram in any
	// 24 hours. Zero means no limit.
	dailyAudio time.Duration
	// version is the build the About card names, the same string /healthz
	// reports, so a screenshot of the card identifies the running binary.
	version string
	// pulseEvery is how often the typing indicator is refreshed. It is a field
	// so tests can observe several ticks without sleeping for seconds.
	pulseEvery time.Duration
}

func New(store Store, tg Telegram, stt STT, log *slog.Logger) *Bot {
	return &Bot{
		store:        store,
		tg:           tg,
		stt:          stt,
		log:          log,
		maxBytes:     defaultMaxMediaBytes,
		maxSecs:      defaultMaxMediaSeconds,
		workers:      defaultWorkers,
		stats:        newStatsCache(defaultStatsTTL),
		pulseEvery:   chatActionInterval,
		extractAbove: defaultExtractAbove,
		version:      "dev",
	}
}

// SetVersion names the build in the About card. It defaults to "dev", which is
// what an unstamped local binary honestly is.
func (b *Bot) SetVersion(v string) {
	if v != "" {
		b.version = v
	}
}

// SetMediaTools configures audio extraction and, on the same extractor, the
// optional denoising filter for the retry. A nil extractor is fine: files are
// then sent to Deepgram exactly as Telegram stored them.
func (b *Bot) SetMediaTools(extractor *media.Extractor, tmpDir string, extractAbove int64) {
	b.extractor = extractor
	b.tmpDir = tmpDir
	if extractAbove > 0 {
		b.extractAbove = extractAbove
	}
}

// SetWorkers bounds how many updates are handled at once. One transcription can
// take minutes, and handling updates one at a time made every other user in
// every other chat wait behind it.
func (b *Bot) SetWorkers(n int) {
	if n > 0 {
		b.workers = n
	}
}

func (b *Bot) SetStatsTTL(ttl time.Duration) {
	if ttl > 0 {
		b.stats = newStatsCache(ttl)
	}
}

func (b *Bot) SetMediaLimits(maxBytes int64, maxDuration time.Duration) {
	if maxBytes > 0 {
		b.maxBytes = maxBytes
	}
	if maxDuration > 0 {
		b.maxSecs = int(maxDuration.Seconds())
	}
}

// SetDailyAudioLimit holds each person to a rolling 24-hour allowance of audio
// sent to Deepgram. Zero, the default, turns the limit off.
func (b *Bot) SetDailyAudioLimit(limit time.Duration) {
	if limit >= 0 {
		b.dailyAudio = limit
	}
}

func (b *Bot) Initialized() bool { return b.ready.Load() }

func (b *Bot) LastPoll() time.Time {
	unix := b.lastPoll.Load()
	if unix == 0 {
		return time.Time{}
	}
	return time.Unix(unix, 0)
}

// RegisterCommands publishes the command list once per language Voicy speaks,
// plus a language-less default. Telegram picks the list matching the client's
// language, so an English menu no longer greets a Russian or Ukrainian user.
//
// The direct-chat menu is one entry. Statistics, language, help and about are
// tabs of the /start panel, and a command that only opens a tab already reachable
// by a button is the same door listed twice. /v and /vp stay in the group menu
// because they act on a message somebody points at, which no panel can do.
// The four commands still answer for anyone who types them from memory; they are
// simply not advertised.
func (b *Bot) RegisterCommands(ctx context.Context) error {
	for _, lang := range append([]string{""}, i18n.Codes()...) {
		text := lang
		if text == "" {
			text = i18n.DefaultLang
		}
		private := []tg.BotCommand{
			{Command: "start", Description: i18n.T(text, "cmd.start")},
		}
		if err := b.tg.SetMyCommandsForScope(ctx, private,
			&tg.BotCommandScope{Type: "all_private_chats", LanguageCode: lang}); err != nil {
			return err
		}
		group := []tg.BotCommand{
			{Command: "start", Description: i18n.T(text, "cmd.start_group"), IsEphemeral: true},
			{Command: "v", Description: i18n.T(text, "cmd.v")},
			{Command: "vp", Description: i18n.T(text, "cmd.vp"), IsEphemeral: true},
		}
		if err := b.tg.SetMyCommandsForScope(ctx, group,
			&tg.BotCommandScope{Type: "all_group_chats", LanguageCode: lang}); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bot) initialize(ctx context.Context) error {
	webhookDeleted := false
	for attempt := 1; ctx.Err() == nil; attempt++ {
		if !webhookDeleted {
			if err := b.tg.DeleteWebhook(ctx); err != nil {
				b.log.Warn("telegram initialization failed", "step", "deleteWebhook", "attempt", attempt, "error", err)
				if !waitContext(ctx, retryDelay(attempt)) {
					return ctx.Err()
				}
				continue
			}
			webhookDeleted = true
		}
		me, err := b.tg.GetMe(ctx)
		if err != nil || me.Username == "" {
			if err == nil {
				err = fmt.Errorf("telegram getMe returned empty username")
			}
			b.log.Warn("telegram initialization failed", "step", "getMe", "attempt", attempt, "error", err)
			if !waitContext(ctx, retryDelay(attempt)) {
				return ctx.Err()
			}
			continue
		}
		b.self = me.Username
		if err := b.RegisterCommands(ctx); err != nil {
			b.log.Warn("telegram initialization failed", "step", "setMyCommands", "attempt", attempt, "error", err)
			if !waitContext(ctx, retryDelay(attempt)) {
				return ctx.Err()
			}
			continue
		}
		b.ready.Store(true)
		b.log.Info("telegram initialized", "username", b.self)
		return nil
	}
	return ctx.Err()
}

func (b *Bot) Run(ctx context.Context) error {
	if err := b.initialize(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	offset, err := b.store.Offset(ctx)
	if err != nil {
		// Starting from 0 replays at most the updates Telegram still holds; every
		// job is keyed on update_id, so a replay is deduplicated rather than
		// duplicated. Refusing to start would be the worse failure.
		b.log.Error("telegram offset load failed; starting from the oldest pending update", "error", err)
		offset = 0
	}
	var pollFailures int
	for ctx.Err() == nil {
		updates, err := b.tg.GetUpdates(ctx, offset, 25)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			pollFailures++
			metrics.PollFailures.Inc()
			delay := time.Duration(pollFailures) * time.Second
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			if pollFailures <= 3 || pollFailures%10 == 0 {
				b.log.Error("telegram polling failed", "error", err, "retry_in", delay)
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(delay):
			}
			continue
		}
		if pollFailures > 0 {
			b.log.Info("telegram polling recovered", "after_failures", pollFailures)
			pollFailures = 0
		}
		b.lastPoll.Store(time.Now().Unix())
		if len(updates) == 0 {
			continue
		}
		b.processBatch(ctx, updates)
		if ctx.Err() != nil {
			return nil
		}
		// The offset only moves once the whole batch is done, so an update that
		// is still in flight is never confirmed to Telegram.
		offset = updates[len(updates)-1].UpdateID + 1
		if err := b.store.AdvanceOffset(ctx, offset); err != nil {
			// The in-memory offset still moves, so the loop makes progress.
			// A restart before the next successful write replays the batch,
			// which CreateJob deduplicates on update_id.
			b.log.Error("telegram offset persist failed", "offset", offset, "error", err)
		}
	}
	return nil
}

// processBatch handles one poll batch with bounded concurrency. Updates from the
// same user run in arrival order on one goroutine: two voices from one person
// must not race for the same job row, and their answers must not arrive
// reordered. Different users run in parallel up to b.workers, which is the whole
// point — a ten-minute recording no longer blocks everyone else.
//
// The batch is a barrier: it returns only when every update is finished, which
// is what makes advancing the offset afterwards safe.
func (b *Bot) processBatch(ctx context.Context, updates []tg.Update) {
	groups := groupByUser(updates)
	if len(groups) == 1 {
		for _, upd := range groups[0] {
			if ctx.Err() != nil {
				return
			}
			b.handleWithRetry(ctx, upd)
		}
		return
	}
	slots := make(chan struct{}, b.workers)
	var wg sync.WaitGroup
	for _, group := range groups {
		wg.Add(1)
		go func(group []tg.Update) {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-slots }()
			for _, upd := range group {
				if ctx.Err() != nil {
					return
				}
				b.handleWithRetry(ctx, upd)
			}
		}(group)
	}
	wg.Wait()
}

// groupByUser splits a batch into per-user runs, preserving both the order of
// users and the order of each user's updates.
func groupByUser(updates []tg.Update) [][]tg.Update {
	index := map[int64]int{}
	var groups [][]tg.Update
	for _, upd := range updates {
		id := updateUserID(upd)
		if at, ok := index[id]; ok {
			groups[at] = append(groups[at], upd)
			continue
		}
		index[id] = len(groups)
		groups = append(groups, []tg.Update{upd})
	}
	return groups
}

// updateUserID identifies the person an update belongs to. Updates with no user
// share bucket zero, which keeps them ordered among themselves.
func updateUserID(upd tg.Update) int64 {
	switch {
	case upd.Callback != nil:
		return upd.Callback.From.ID
	case upd.Message != nil && upd.Message.From != nil:
		return upd.Message.From.ID
	case upd.MyChatMember != nil:
		return upd.MyChatMember.From.ID
	}
	return 0
}

func (b *Bot) handleWithRetry(ctx context.Context, upd tg.Update) {
	for attempt := 1; attempt <= maxUpdateRetries; attempt++ {
		err := b.Handle(ctx, upd)
		if err == nil {
			metrics.UpdatesHandled.Inc()
			return
		}
		if ctx.Err() != nil {
			return
		}
		if attempt < maxUpdateRetries {
			b.log.Error("telegram update failed; will retry", "update_id", upd.UpdateID, "attempt", attempt, "error", err)
			if !waitContext(ctx, jitterDuration(250*time.Millisecond)) {
				return
			}
			continue
		}
		b.log.Error("telegram update permanently failed; dropping", "update_id", upd.UpdateID, "attempts", maxUpdateRetries, "error", err)
		metrics.UpdatesDropped.Inc()
		if err := b.store.FailUpdate(ctx, upd.UpdateID, "retry_exhausted"); err != nil {
			// The stale-job reaper closes this row later; losing the
			// bookkeeping write is not a reason to stop serving users.
			b.log.Error("failing update job failed", "update_id", upd.UpdateID, "error", err)
		}
	}
}

func retryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > 6 {
		attempt = 6
	}
	return time.Duration(1<<(attempt-1)) * time.Second
}

// jitterDuration spreads retries over +/-50% so concurrent replicas and repeated
// failures of the same update do not line up on the same instant.
func jitterDuration(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	half := int64(d / 2)
	return d - time.Duration(half) + time.Duration(rand.Int63n(2*half+1))
}

func waitContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Handle is the shipped entry point for one Telegram update.
func (b *Bot) Handle(ctx context.Context, upd tg.Update) error {
	act := decide.Decide(upd, b.self)
	if act.Kind == decide.Ignore {
		return nil
	}
	if act.Kind == decide.Callback {
		owner, _, ok := parseMenuCB(act.CallbackData)
		if !ok {
			return b.tg.AnswerCallbackQuery(ctx, act.CallbackID, "")
		}
		if act.UserID != owner {
			return b.tg.AnswerCallbackQuery(ctx, act.CallbackID, transcript.NotYoursText(transcript.LangOf(act.LanguageCode)))
		}
		if err := b.tg.AnswerCallbackQuery(ctx, act.CallbackID, ""); err != nil {
			b.log.Warn("answerCallbackQuery failed", "error", err)
		}
	}
	if act.User.ID != 0 {
		chat := act.Chat
		if err := b.store.Touch(ctx, act.User, &chat); err != nil {
			if act.Kind == decide.Start && act.Ephemeral {
				b.log.Warn("core touch failed after deciding start", "error", err)
			} else {
				return err
			}
		}
	}
	if act.Kind == decide.Membership {
		b.log.Info("chat membership changed", "chat_id", act.ChatID, "chat_type", act.Chat.Type, "status", act.Arg)
		return nil
	}
	lang := b.resolveLang(ctx, act)
	switch act.Kind {
	case decide.Start:
		return b.handleStart(ctx, act, lang)
	case decide.Help:
		text, markup := helpPanel(lang, act.UserID, scopeOf(act.Chat))
		_, err := b.tg.SendMessage(ctx, act.ChatID, text, markup)
		return err
	case decide.About:
		text, markup := aboutPanel(lang, act.UserID, b.version, scopeOf(act.Chat))
		_, err := b.tg.SendMessage(ctx, act.ChatID, text, markup)
		return err
	case decide.Stats:
		return b.handleStats(ctx, act, lang, false)
	case decide.Retrieve:
		return b.handleRetrieve(ctx, act, lang)
	case decide.Nudge:
		_, err := b.tg.SendMessage(ctx, act.ChatID, transcript.NudgeText(lang), nil)
		return err
	case decide.Unsupported:
		_, err := b.tg.SendMessage(ctx, act.ChatID, transcript.UnsupportedText(lang), nil)
		return err
	case decide.Language:
		return b.handleLanguage(ctx, act, lang)
	case decide.Callback:
		return b.handleCallback(ctx, act, lang)
	case decide.Transcribe:
		return b.transcribe(ctx, act, lang)
	default:
		return nil
	}
}

// resolveLang prefers the manual language choice stored in the core hub
// (shared with the other bots) and falls back to the Telegram profile hint.
// The core may hold any fleet-supported language; LangOf normalizes it.
func (b *Bot) resolveLang(ctx context.Context, act decide.Action) string {
	fallback := transcript.LangOf(act.LanguageCode)
	if act.UserID == 0 {
		return fallback
	}
	eff, ok, err := b.store.EffectiveLanguage(ctx, act.UserID)
	if err != nil {
		b.log.Warn("effective language failed", "user_id", act.UserID, "error", err)
		return fallback
	}
	if !ok || eff == "" {
		return fallback
	}
	return transcript.LangOf(eff)
}

// speechLanguage is the language to name in the Deepgram request, or "" to let
// Deepgram detect it. Detection does not know Arabic, Persian, Belarusian and
// about two dozen other languages nova-3 does transcribe (see
// deepgram.HintLanguages), so for a person who speaks one of them the answer
// comes from, in order: the language they picked in Settings, the language the
// shared core hub resolved for them, and the language_code Telegram sent with
// this update. The first source with an opinion decides, even when its language
// needs no hint: a person who picked Russian in the bot and has an Arabic
// Telegram client reads Russian, and naming Arabic for every message they send
// would run each of them twice.
//
// It is the raw code from core, not resolveLang's: that one folds every
// language the interface cannot render into English, which would erase "fa".
//
// A guess about the speaker is not a fact about the audio, which may be in any
// language, in a group by somebody else. Deepgram's Transcribe repeats a named
// run with detection when it comes back empty or unsure.
func (b *Bot) speechLanguage(ctx context.Context, act decide.Action, s settings.Settings) string {
	if code := deepgram.HintFor(s.STTLanguage); code != "" {
		return code
	}
	if act.UserID != 0 {
		eff, ok, err := b.store.EffectiveLanguage(ctx, act.UserID)
		switch {
		case err != nil:
			b.log.Warn("effective language failed", "user_id", act.UserID, "error", err)
		case ok && eff != "":
			return deepgram.HintFor(eff)
		}
	}
	return deepgram.HintFor(act.LanguageCode)
}

func (b *Bot) handleLanguage(ctx context.Context, act decide.Action, lang string) error {
	if code := normalizeLangChoice(act.Arg); code != "" {
		if err := b.store.SetLanguage(ctx, act.UserID, code); err != nil {
			b.log.Warn("set language failed", "user_id", act.UserID, "error", err)
		} else {
			lang = code
		}
	}
	text, markup := languagePanel(lang, act.UserID, scopeOf(act.Chat))
	_, err := b.tg.SendMessage(ctx, act.ChatID, text, markup)
	return err
}

// normalizeLangChoice maps a /language argument or callback code to a supported
// language. Empty or unrecognized input means "just open the panel", so an
// unknown code never silently rewrites the shared preference.
func normalizeLangChoice(s string) string {
	code := i18n.Normalize(s)
	if code == "" || !i18n.IsSupported(code) {
		return ""
	}
	return code
}

func (b *Bot) handleStart(ctx context.Context, act decide.Action, lang string) error {
	text, markup := homePanel(lang, act.UserID, scopeOf(act.Chat))
	if act.Ephemeral {
		_, err := b.tg.SendEphemeralMessage(ctx, act.ChatID, act.UserID, act.EphemeralMessageID, text, markup)
		return err
	}
	_, err := b.tg.SendMessage(ctx, act.ChatID, text, markup)
	return err
}

func (b *Bot) handleStats(ctx context.Context, act decide.Action, lang string, global bool) error {
	snap, err := b.snapshot(ctx, act.UserID, global)
	if err != nil {
		return err
	}
	text, markup := statsPanel(lang, act.UserID, snap, global, scopeOf(act.Chat))
	_, err = b.tg.SendMessage(ctx, act.ChatID, text, markup)
	return err
}

// snapshot serves the statistics panel from the in-memory cache, recomputing at
// most one snapshot per key at a time. The peak-hour histogram scans the jobs
// table, and the My/All tabs are two taps apart, so an uncached panel turned
// idle toggling into a stream of scans.
func (b *Bot) snapshot(ctx context.Context, userID int64, global bool) (stats.Snapshot, error) {
	key := userID
	if global {
		key = 0
	}
	now := time.Now()
	cached, fresh, ok := b.stats.get(key, now)
	if ok && fresh {
		return cached, nil
	}
	if !ok {
		// Nothing to show yet: compute inline, the user is waiting on it.
		snap, err := b.computeStats(ctx, userID, global)
		if err != nil {
			return stats.EmptySnapshot(), err
		}
		b.stats.put(key, snap, now)
		return snap, nil
	}
	// Stale but usable: answer now and refresh behind the reply.
	if b.stats.beginRefresh(key) {
		go func() {
			defer b.stats.endRefresh(key)
			refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			snap, err := b.computeStats(refreshCtx, userID, global)
			if err != nil {
				b.log.Warn("stats refresh failed", "global", global, "error", err)
				return
			}
			b.stats.put(key, snap, time.Now())
		}()
	}
	return cached, nil
}

func (b *Bot) computeStats(ctx context.Context, userID int64, global bool) (stats.Snapshot, error) {
	if global {
		return b.store.GlobalStats(ctx)
	}
	return b.store.UserStats(ctx, userID)
}

func (b *Bot) handleRetrieve(ctx context.Context, act decide.Action, lang string) error {
	cached, ok, err := b.store.TranscriptByToken(ctx, act.UserID, act.Arg)
	if err != nil {
		return err
	}
	if !ok {
		return b.handleStart(ctx, act, lang)
	}
	s, err := b.store.UserSettings(ctx, act.UserID)
	if err != nil {
		return err
	}
	res := deepgram.Result{
		Text: cached.Transcript, Language: cached.Language, Confidence: cached.Confidence,
		Duration: cached.Duration, RequestID: cached.RequestID, WordCount: cached.WordCount, Turns: cached.Turns,
	}
	return b.sendRichParts(ctx, act.ChatID, 0, act.ThreadID, transcript.RichParts(res, lang, s))
}

func (b *Bot) handleCallback(ctx context.Context, act decide.Action, lang string) error {
	owner, action, ok := parseMenuCB(act.CallbackData)
	if !ok {
		return nil
	}
	if act.UserID != owner {
		return nil
	}
	sc := scopeOf(act.Chat)
	switch action {
	case "home":
		text, markup := homePanel(lang, owner, sc)
		return b.editPanel(ctx, act, text, markup)
	case "help":
		text, markup := helpPanel(lang, owner, sc)
		return b.editPanel(ctx, act, text, markup)
	case "stats", "statsp", "statsg":
		global := action == "statsg"
		snap, err := b.snapshot(ctx, act.UserID, global)
		if err != nil {
			return err
		}
		text, markup := statsPanel(lang, owner, snap, global, sc)
		return b.editPanel(ctx, act, text, markup)
	case "about":
		text, markup := aboutPanel(lang, owner, b.version, sc)
		return b.editPanel(ctx, act, text, markup)
	case "lang":
		text, markup := languagePanel(lang, owner, sc)
		return b.editPanel(ctx, act, text, markup)
	case "langauto":
		if err := b.store.ClearLanguage(ctx, owner); err != nil {
			return err
		}
		// The manual choice is gone, so ask the hub what the language is now
		// rather than assuming the Telegram hint: another automatic source may
		// still answer for this person, and the panel has to be drawn in the
		// language they are actually about to read.
		text, markup := languagePanel(b.resolveLang(ctx, act), owner, sc)
		return b.editPanel(ctx, act, text, markup)
	case "set":
		s, err := b.store.UserSettings(ctx, owner)
		if err != nil {
			return err
		}
		text, markup := settingsPanel(lang, owner, s, sc)
		return b.editPanel(ctx, act, text, markup)
	case "stt":
		s, err := b.store.UserSettings(ctx, owner)
		if err != nil {
			return err
		}
		text, markup := recognitionPanel(lang, owner, s, sc)
		return b.editPanel(ctx, act, text, markup)
	case "close":
		return b.deletePanel(ctx, act)
	}
	if code, ok := strings.CutPrefix(action, "stt:"); ok {
		// "auto" is the way back to deciding from the profile, and it is stored as
		// the empty string. Anything else must be a language Deepgram's detection
		// lacks, so the column cannot hold what a request must not name.
		if code == "auto" {
			code = ""
		} else if code = deepgram.HintFor(code); code == "" {
			return nil
		}
		s, err := b.store.SetSTTLanguage(ctx, owner, code)
		if err != nil {
			return err
		}
		text, markup := recognitionPanel(lang, owner, s, sc)
		return b.editPanel(ctx, act, text, markup)
	}
	if code, ok := strings.CutPrefix(action, "lang:"); ok {
		code = normalizeLangChoice(code)
		if code == "" {
			return nil
		}
		if err := b.store.SetLanguage(ctx, owner, code); err != nil {
			return err
		}
		text, markup := languagePanel(code, owner, sc)
		return b.editPanel(ctx, act, text, markup)
	}
	if raw, ok := strings.CutPrefix(action, "set:"); ok {
		key, valueRaw, hasValue := strings.Cut(raw, ":")
		if _, valid := settings.SpecOf(key); !valid {
			return nil
		}
		if !hasValue || (valueRaw != "0" && valueRaw != "1") {
			return nil
		}
		s, err := b.store.SetSetting(ctx, owner, key, valueRaw == "1")
		if err != nil {
			return err
		}
		text, markup := settingsPanel(lang, owner, s, sc)
		return b.editPanel(ctx, act, text, markup)
	}
	return nil
}

// panelIsAddressable reports whether a callback may act on the message it names.
//
// Telegram lets a client send any callback data for any message it can see, not
// only the buttons it was shown. The owner id inside the data stops one person
// driving another's panel, but not somebody forging their own id against a
// message that was never a panel -- and in a group Voicy's public messages are
// transcripts, which somebody asked for and everyone can read.
//
// So in a group only an ephemeral message is addressable: it is already visible
// to one person, and acting on it at that person's request destroys nothing
// that was not theirs. In a direct chat every message is that person's own, and
// the panel is edited in place as before.
func panelIsAddressable(act decide.Action) bool {
	if act.Ephemeral && act.EphemeralMessageID != 0 {
		return true
	}
	return act.Chat.Type == "private"
}

func (b *Bot) editPanel(ctx context.Context, act decide.Action, text string, markup *tg.InlineKeyboardMarkup) error {
	if act.Ephemeral && act.EphemeralMessageID != 0 {
		return b.tg.EditEphemeralMessageText(ctx, act.ChatID, act.UserID, act.EphemeralMessageID, text, markup)
	}
	if !panelIsAddressable(act) {
		return nil
	}
	return b.tg.EditMessageText(ctx, act.ChatID, act.CallbackMessageID, text, markup)
}

func (b *Bot) deletePanel(ctx context.Context, act decide.Action) error {
	if act.Ephemeral && act.EphemeralMessageID != 0 {
		return b.tg.DeleteEphemeralMessage(ctx, act.ChatID, act.UserID, act.EphemeralMessageID)
	}
	if !panelIsAddressable(act) {
		return nil
	}
	return b.tg.DeleteMessage(ctx, act.ChatID, act.CallbackMessageID)
}

func (b *Bot) transcribe(ctx context.Context, act decide.Action, lang string) error {
	if act.Media == nil || act.Media.FileID == "" {
		return nil
	}
	raw, err := b.store.UserSettings(ctx, act.UserID)
	if err != nil {
		return err
	}
	s := raw.Normalized()
	// The language is part of what the transcript is, so it is part of the cache
	// key and has to be settled before anything looks the file up.
	speech := b.speechLanguage(ctx, act, s)
	variant := s.VariantFor(speech)
	// A denoising retry can change the transcript of a distrusted recording,
	// so recordings transcribed with a denoiser configured are a different
	// cache variant, per denoiser — the same reason a named language is.
	variant += b.extractor.DenoiseVariantSuffix()
	token, err := retrievalToken()
	if err != nil {
		return err
	}
	job, err := b.store.CreateJob(ctx, act.UpdateID, act.MessageID, act.UserID, act.ChatID, act.Media.Kind, act.Media.FileID, variant, token)
	if err != nil {
		return err
	}
	if job.Status == "sent" || job.Status == "empty" || job.Status == "failed" || job.Status == "limited" {
		return nil
	}
	if job.Delivered {
		// A previous attempt sent the transcript and then lost the database.
		// Finish the bookkeeping instead of sending the same text again.
		metrics.RedeliverySkips.Inc()
		b.log.Warn("job already delivered; completing without resending", "update_id", act.UpdateID, "job_id", job.ID)
		return b.completeDelivered(ctx, job.ID, act.Media.FileID, variant)
	}

	// The ephemeral placeholder has to be opened before anything slow: Telegram
	// only accepts it within 15 seconds of the command.
	prog, err := b.openEphemeralPlaceholder(ctx, act, lang)
	if err != nil {
		return err
	}
	defer prog.stopPulse()
	if b.mediaTooLarge(act.Media.Duration, act.Media.FileSize) {
		return b.failJob(ctx, job.ID, "media_limit", act, prog, transcript.TooLargeText(lang))
	}

	if cached, ok, err := b.store.GetCached(ctx, act.Media.FileID, variant); err != nil {
		return err
	} else if ok {
		res := deepgram.Result{
			Text: cached.Transcript, Language: cached.Language, Confidence: cached.Confidence,
			Duration: cached.Duration, RequestID: cached.RequestID, WordCount: cached.WordCount, Turns: cached.Turns,
		}
		metrics.CacheHits.Inc()
		if err := b.deliverOnce(ctx, job.ID, act, lang, s, res, job.RetrievalToken, prog); err != nil {
			return err
		}
		return b.completeJob(ctx, job.ID, "sent", "", true, res)
	}

	// The allowance is checked only now: a cache hit costs nothing and is served
	// whatever is left of it, and a refusal here spends nothing on the download.
	// allowanceLeft also bounds a possible denoising retry below: the retry
	// bills Deepgram a second time, and the first run fitting the allowance
	// must not be how a person ends up past it.
	allowanceLeft := time.Duration(-1)
	if b.dailyAudio > 0 {
		now := time.Now()
		usage, err := b.store.BilledAudioSince(ctx, act.UserID, now.Add(-dailyWindow))
		if err != nil {
			return err
		}
		if wait, ok := dailyAllowance(usage, b.dailyAudio, act.Media.Duration, now); !ok {
			metrics.DailyLimited.Inc()
			b.log.Info("daily audio limit reached", "update_id", act.UpdateID, "duration", act.Media.Duration, "wait", wait.Round(time.Minute))
			return b.closeJob(ctx, job.ID, "limited", "daily_limit", act, prog, transcript.DailyLimitText(lang, b.dailyAudio, wait))
		}
		var usedSeconds float64
		for _, u := range usage {
			usedSeconds += u.Seconds
		}
		allowanceLeft = b.dailyAudio - time.Duration((usedSeconds+float64(act.Media.Duration))*float64(time.Second))
	}

	metrics.CacheMisses.Inc()
	// Only a cache miss is slow enough to be worth announcing, so the direct
	// chat placeholder and the typing pulse start here rather than above.
	b.openDirectPlaceholder(ctx, act, lang, prog)
	prog.startPulse(ctx, b, act)

	file, err := b.tg.GetFile(ctx, act.Media.FileID)
	if err != nil {
		b.log.Error("getFile failed", "file_id", act.Media.FileID, "update_id", act.UpdateID, "error", err)
		return b.failJob(ctx, job.ID, "get_file", act, prog, transcript.ErrorText(lang))
	}
	if b.mediaTooLarge(act.Media.Duration, file.FileSize) {
		return b.failJob(ctx, job.ID, "media_limit", act, prog, transcript.TooLargeText(lang))
	}
	audioPath, ctype, cleanup, err := b.fetchAudio(ctx, act, file, prog, lang)
	defer cleanup()
	if err != nil {
		stage := "download"
		if errors.Is(err, errExtract) {
			stage = "extract"
		}
		if errors.Is(err, errTooLarge) {
			return b.failJob(ctx, job.ID, "media_limit", act, prog, transcript.TooLargeText(lang))
		}
		b.log.Error("preparing audio failed", "file_id", act.Media.FileID, "update_id", act.UpdateID, "stage", stage, "error", err)
		return b.failJob(ctx, job.ID, stage, act, prog, transcript.ErrorText(lang))
	}

	// s is already normalized, so these options match the variant the transcript
	// is cached under.
	opts := deepgram.Options{
		SmartFormat:     s.SmartFormat,
		Paragraphs:      s.Paragraphs,
		FillerWords:     s.FillerWords,
		ProfanityFilter: s.Profanity,
		Diarize:         s.Diarize,
		Language:        speech,
		// A client-side deadline hint and metrics weight only; it never reaches
		// the Deepgram query.
		AudioSeconds: act.Media.Duration,
	}
	res, err := b.stt.Transcribe(ctx, audioPath, ctype, opts)
	if err != nil {
		b.log.Error("deepgram failed", "file_id", act.Media.FileID, "update_id", act.UpdateID, "kind", act.Media.Kind, "duration", act.Media.Duration, "error", err)
		return b.failJob(ctx, job.ID, "deepgram", act, prog, transcript.ErrorText(lang))
	}
	if deepgram.Distrusted(res) {
		res = b.retryDenoised(ctx, act, audioPath, opts, res, allowanceLeft)
	}
	if strings.TrimSpace(res.Text) == "" {
		b.log.Info("empty transcript", "file_id", act.Media.FileID, "update_id", act.UpdateID)
		metrics.EmptyResults.Inc()
		if err := b.deliverOnce(ctx, job.ID, act, lang, s, res, job.RetrievalToken, prog); err != nil {
			return err
		}
		return b.completeJob(ctx, job.ID, "empty", "empty", false, res)
	}
	if err := b.store.SaveTranscript(ctx, act.Media.FileID, act.Media.FileUniqueID, act.Media.Kind, variant, res); err != nil {
		return err
	}
	if err := b.deliverOnce(ctx, job.ID, act, lang, s, res, job.RetrievalToken, prog); err != nil {
		return err
	}
	return b.completeJob(ctx, job.ID, "sent", "", false, res)
}

// retryDenoised cleans a recording whose transcription was empty or unsure
// and transcribes the cleaned audio, keeping whichever result deserves to be
// delivered. Every failure on this path returns the original result: the
// retry is an enhancement of a transcript we already paid for, never a new
// way for a job to fail. Both Deepgram runs count toward the billed audio,
// so the daily allowance sees the retry too.
func (b *Bot) retryDenoised(ctx context.Context, act decide.Action, audioPath string, opts deepgram.Options, first deepgram.Result, allowanceLeft time.Duration) deepgram.Result {
	if !b.extractor.DenoiseEnabled() {
		return first
	}
	if act.Media.Duration > media.MaxDenoiseSeconds {
		b.log.Info("denoising retry skipped: recording too long",
			"update_id", act.UpdateID, "duration", act.Media.Duration)
		return first
	}
	// The retry bills a second full run. allowanceLeft is what remained of
	// the daily allowance after the first run's estimated duration; when it
	// cannot cover another run of this recording, the retry is skipped and
	// the distrusted transcript stands — exceeding the allowance silently
	// would be worse than delivering it.
	if allowanceLeft >= 0 && billedSeconds(first) > allowanceLeft.Seconds() {
		b.log.Info("denoising retry skipped: daily allowance would be exceeded",
			"update_id", act.UpdateID, "allowance_left", allowanceLeft.Round(time.Second))
		return first
	}
	metrics.DenoiseRetries.Inc()
	b.log.Info("transcription distrusted; retrying on denoised audio",
		"update_id", act.UpdateID, "file_id", act.Media.FileID, "filter", b.extractor.DenoiseFilter(),
		"confidence", first.Confidence, "words", first.WordCount)
	cleaned, err := b.extractor.Denoise(ctx, audioPath)
	if err != nil {
		b.log.Warn("denoising failed; keeping first transcript", "update_id", act.UpdateID, "error", err)
		return first
	}
	defer func() { _ = os.Remove(cleaned) }()

	second, err := b.stt.Transcribe(ctx, cleaned, media.DenoisedContentType, opts)
	if err != nil {
		b.log.Warn("denoised transcription failed; keeping first transcript", "update_id", act.UpdateID, "error", err)
		return first
	}
	picked, won := deepgram.PickBetter(first, second)
	picked.Billed = billedSeconds(first) + billedSeconds(second)
	if won {
		metrics.DenoiseWins.Inc()
	}
	b.log.Info("denoising retry finished",
		"update_id", act.UpdateID, "picked", map[bool]string{true: "denoised", false: "original"}[won],
		"first_confidence", first.Confidence, "first_words", first.WordCount,
		"retry_confidence", second.Confidence, "retry_words", second.WordCount)
	return picked
}

// billedSeconds is the audio Deepgram billed for one result: the summed
// Billed when a transcription itself already ran twice, else its duration.
func billedSeconds(r deepgram.Result) float64 {
	if r.Billed > 0 {
		return r.Billed
	}
	return r.Duration
}

// completeDelivered closes a job whose transcript was already sent. The cached
// transcript is what the user received, so statistics stay accurate; if the
// cache row is gone the job still reaches a terminal state, just uncounted.
func (b *Bot) completeDelivered(ctx context.Context, jobID int64, fileID, variant string) error {
	cached, ok, err := b.store.GetCached(ctx, fileID, variant)
	if err != nil || !ok {
		if err != nil {
			b.log.Warn("cache lookup for a delivered job failed", "job_id", jobID, "error", err)
		}
		return b.completeJob(ctx, jobID, "sent", "delivered_uncounted", true, deepgram.Result{})
	}
	res := deepgram.Result{
		Text: cached.Transcript, Language: cached.Language, Confidence: cached.Confidence,
		Duration: cached.Duration, RequestID: cached.RequestID, WordCount: cached.WordCount, Turns: cached.Turns,
	}
	return b.completeJob(ctx, jobID, "sent", "", true, res)
}

// deliverOnce sends the transcript and immediately records that it reached the
// user, so a later failure of the terminal transition cannot cause a resend.
func (b *Bot) deliverOnce(ctx context.Context, jobID int64, act decide.Action, lang string, s settings.Settings, res deepgram.Result, token string, prog *progress) error {
	if err := b.deliver(ctx, act, lang, s, res, token, prog); err != nil {
		return err
	}
	if err := b.store.MarkDelivered(ctx, jobID); err != nil {
		b.log.Error("marking a delivered job failed", "job_id", jobID, "error", err)
	}
	metrics.TranscriptsSent.Inc()
	return nil
}

var (
	errTooLarge = errors.New("media exceeds the configured limit")
	errExtract  = errors.New("audio extraction failed")
)

// fetchAudio streams the media to a temporary file and, when the source is a
// video or simply large, replaces it with a small mono Opus track. The returned
// cleanup removes everything it created and is safe to call on any path.
func (b *Bot) fetchAudio(ctx context.Context, act decide.Action, file tg.File, prog *progress, lang string) (path, contentType string, cleanup func(), err error) {
	var created []string
	cleanup = func() {
		for _, p := range created {
			_ = os.Remove(p)
		}
	}

	dir := b.tmpDir
	if dir == "" {
		dir = os.TempDir()
	}
	source := filepath.Join(dir, "voicy-"+strconv.FormatInt(act.UpdateID, 10)+extensionOf(file.FilePath, act.Media.FileName))
	if err := b.tg.DownloadToFile(ctx, file.FilePath, source, b.maxBytes); err != nil {
		_ = os.Remove(source)
		if strings.Contains(err.Error(), "exceeds") {
			return "", "", cleanup, fmt.Errorf("%w: %v", errTooLarge, err)
		}
		return "", "", cleanup, err
	}
	created = append(created, source)

	if !b.extractor.Needed(act.Media.IsVideo, fileSize(source), b.extractAbove) {
		return source, media.ContentType(act.Media.Kind, act.Media.MimeType, act.Media.FileName), cleanup, nil
	}

	// Tell the user why a video takes a moment longer than a voice message.
	b.announce(ctx, act, prog, transcript.ExtractingText(lang))
	track, err := b.extractor.Extract(ctx, source)
	if err != nil {
		// A video whose audio cannot be demuxed is not worth a Deepgram call.
		if act.Media.IsVideo {
			return "", "", cleanup, fmt.Errorf("%w: %v", errExtract, err)
		}
		b.log.Warn("extraction failed; sending the original", "update_id", act.UpdateID, "error", err)
		return source, media.ContentType(act.Media.Kind, act.Media.MimeType, act.Media.FileName), cleanup, nil
	}
	created = append(created, track)
	return track, media.ExtractedContentType, cleanup, nil
}

// announce updates whatever placeholder is already on screen. It is purely
// informational, so a failure is not worth interrupting the job for.
func (b *Bot) announce(ctx context.Context, act decide.Action, prog *progress, text string) {
	switch {
	case prog.ephemeralOK:
		_ = b.tg.EditEphemeralMessageText(ctx, act.ChatID, act.UserID, prog.ephemeralID, text, nil)
	case prog.directID != 0:
		_ = b.tg.EditMessageRichHTML(ctx, act.ChatID, prog.directID, text, nil)
	}
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// extensionOf keeps a recognizable suffix on the temporary file so ffmpeg can
// use it as a hint when a container is ambiguous.
func extensionOf(candidates ...string) string {
	for _, c := range candidates {
		if ext := strings.ToLower(filepath.Ext(c)); len(ext) > 1 && len(ext) <= 6 {
			return ext
		}
	}
	return ".bin"
}

func retrievalToken() (string, error) {
	raw := make([]byte, 18)
	if _, err := cryptorand.Read(raw); err != nil {
		return "", fmt.Errorf("generate retrieval token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func (b *Bot) mediaTooLarge(duration int, size int64) bool {
	return (duration > 0 && duration > b.maxSecs) || (size > 0 && size > b.maxBytes)
}

// dailyWindow is the span the daily allowance is counted over. It rolls rather
// than resetting at midnight, which would mean a different midnight for every
// person depending on where they are.
const dailyWindow = 24 * time.Hour

// dailyAllowance reports whether seconds more audio fit the allowance on top of
// usage, the billed audio of the last dailyWindow ordered oldest first. When
// they do not, it also returns how long until enough of usage has aged out of
// the window for them to fit.
func dailyAllowance(usage []db.BilledAudio, limit time.Duration, seconds int, now time.Time) (time.Duration, bool) {
	// Telegram does not report a duration for every document. Such a file is
	// let through as long as anything at all is left of the allowance.
	if seconds < 1 {
		seconds = 1
	}
	over := float64(seconds) - limit.Seconds()
	for _, u := range usage {
		over += u.Seconds
	}
	if over <= 0 {
		return 0, true
	}
	for _, u := range usage {
		over -= u.Seconds
		if over <= 0 {
			return max(u.At.Add(dailyWindow).Sub(now), 0), false
		}
	}
	// Even an empty window could not hold this file. Configuration keeps the
	// allowance at least as long as the longest accepted file, so a running bot
	// never gets here; if it does, a full window is the honest answer.
	return dailyWindow, false
}

func (b *Bot) completeJob(ctx context.Context, id int64, status, errCode string, cacheHit bool, res deepgram.Result) error {
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		err = b.store.CompleteJob(ctx, id, status, errCode, cacheHit, res)
		if err == nil {
			return nil
		}
		if attempt < 3 && !waitContext(ctx, time.Duration(attempt)*100*time.Millisecond) {
			return ctx.Err()
		}
	}
	return err
}

func (b *Bot) failJob(ctx context.Context, id int64, code string, act decide.Action, prog *progress, text string) error {
	metrics.JobFailures.Inc(code)
	return b.closeJob(ctx, id, "failed", code, act, prog, text)
}

// closeJob ends a job that produced no transcript and tells the person why.
func (b *Bot) closeJob(ctx context.Context, id int64, status, code string, act decide.Action, prog *progress, text string) error {
	if err := b.completeJob(ctx, id, status, code, false, deepgram.Result{}); err != nil {
		return err
	}
	prog.stopPulse()
	if err := b.deliverStatus(ctx, act, text, prog); err != nil {
		b.log.Warn("failed to deliver job status", "update_id", act.UpdateID, "error", err)
	}
	return nil
}

// progress is everything Voicy has already shown the user about one in-flight
// transcription: the ephemeral placeholder in a group, the ordinary placeholder
// in a direct chat, and the repeating typing indicator.
type progress struct {
	ephemeralID int64
	ephemeralOK bool
	directID    int64
	stop        context.CancelFunc
	done        chan struct{}
}

// startPulse keeps the typing indicator alive. Telegram clears a chat action
// after five seconds, so the single call this replaced was invisible for
// anything longer than a short clip.
func (p *progress) startPulse(ctx context.Context, b *Bot, act decide.Action) {
	if p.stop != nil {
		return
	}
	pulseCtx, cancel := context.WithCancel(ctx)
	p.stop = cancel
	p.done = make(chan struct{})
	go func() {
		defer close(p.done)
		ticker := time.NewTicker(b.pulseEvery)
		defer ticker.Stop()
		for {
			_ = b.tg.SendChatAction(pulseCtx, act.ChatID, act.ThreadID, "typing")
			select {
			case <-pulseCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// stopPulse ends the indicator and waits for the goroutine, so no chat action
// can land after the transcript and revive a "typing" status.
func (p *progress) stopPulse() {
	if p.stop == nil {
		return
	}
	p.stop()
	<-p.done
	p.stop = nil
}

func (b *Bot) openEphemeralPlaceholder(ctx context.Context, act decide.Action, lang string) (*progress, error) {
	prog := &progress{}
	if act.Visibility != decide.Private || act.Chat.Type == "private" || act.EphemeralMessageID == 0 {
		return prog, nil
	}
	replyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	msg, err := b.tg.SendEphemeralMessage(replyCtx, act.ChatID, act.UserID, act.EphemeralMessageID, transcript.WorkingText(lang), nil)
	cancel()
	if err != nil {
		return prog, fmt.Errorf("open ephemeral placeholder: %w", err)
	}
	if msg.EphemeralMessageID == 0 {
		return prog, fmt.Errorf("open ephemeral placeholder: telegram returned empty ephemeral_message_id")
	}
	prog.ephemeralID = msg.EphemeralMessageID
	prog.ephemeralOK = true
	return prog, nil
}

// openDirectPlaceholder answers a direct chat immediately with "Transcribing…"
// and remembers the message so the result can replace it. Failing to post it is
// not fatal: the transcript is still delivered as a new message.
func (b *Bot) openDirectPlaceholder(ctx context.Context, act decide.Action, lang string, prog *progress) {
	if act.Chat.Type != "private" || prog.ephemeralOK {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// Sent as a rich message so it replies to the voice, keeps the topic, and
	// can later be edited into the transcript in the same format.
	msg, err := b.tg.SendRichHTML(sendCtx, act.ChatID, act.ReplyToID, act.ThreadID, transcript.WorkingText(lang), nil)
	if err != nil {
		b.log.Warn("direct placeholder failed", "update_id", act.UpdateID, "error", err)
		return
	}
	prog.directID = msg.MessageID
}

func (b *Bot) finishEphemeral(ctx context.Context, act decide.Action, placeholderID int64, text string) error {
	return b.tg.EditEphemeralMessageText(ctx, act.ChatID, act.UserID, placeholderID, text, nil)
}

func (b *Bot) deliver(ctx context.Context, act decide.Action, lang string, s settings.Settings, res deepgram.Result, token string, prog *progress) error {
	prog.stopPulse()
	parts := transcript.RichParts(res, lang, s)
	if act.Visibility == decide.Private && act.Chat.Type != "private" {
		// Telegram accepts a new ephemeral message only within 15 seconds of the
		// command that triggered it, and transcription has long outlived that
		// window. Editing the placeholder is therefore the only private surface
		// left, and Bot API 10.3 lets that edit carry a full rich transcript
		// instead of the 4096 characters a plain text edit allows.
		if prog.ephemeralOK && len(parts) == 1 {
			err := b.tg.EditEphemeralRichHTML(ctx, act.ChatID, act.UserID, prog.ephemeralID, parts[0], nil)
			if err == nil {
				return nil
			}
			b.log.Warn("ephemeral rich edit failed; trying direct message", "update_id", act.UpdateID, "error", err)
		}
		if err := b.sendRichParts(ctx, act.UserID, 0, 0, parts); err == nil {
			if prog.ephemeralOK {
				return b.finishEphemeral(ctx, act, prog.ephemeralID, transcript.SentPrivatelyText(lang))
			}
			return nil
		}
		if !prog.ephemeralOK || b.self == "" || token == "" {
			return fmt.Errorf("private rich transcript delivery unavailable")
		}
		return b.finishEphemeral(ctx, act, prog.ephemeralID, transcript.PrivateTranscriptLinkText(lang, b.self, token))
	}
	// A direct chat already shows "Transcribing…": turn that message into the
	// transcript instead of leaving it above a second one.
	if prog.directID != 0 {
		err := b.tg.EditMessageRichHTML(ctx, act.ChatID, prog.directID, parts[0], nil)
		if err == nil {
			// Remaining parts chain off the message the user is already reading.
			return b.sendRichParts(ctx, act.ChatID, prog.directID, act.ThreadID, parts[1:])
		}
		b.log.Warn("direct placeholder edit failed; sending a new message", "update_id", act.UpdateID, "error", err)
		// Otherwise the transcript would arrive under a stranded "Transcribing…".
		_ = b.tg.DeleteMessage(ctx, act.ChatID, prog.directID)
	}
	return b.sendRichParts(ctx, act.ChatID, act.ReplyToID, act.ThreadID, parts)
}

func (b *Bot) deliverStatus(ctx context.Context, act decide.Action, text string, prog *progress) error {
	if prog.ephemeralOK {
		return b.finishEphemeral(ctx, act, prog.ephemeralID, text)
	}
	if act.Visibility == decide.Private && act.Chat.Type != "private" {
		return fmt.Errorf("ephemeral delivery unavailable")
	}
	if prog.directID != 0 {
		// The placeholder is a rich message, so its edits stay rich too.
		return b.tg.EditMessageRichHTML(ctx, act.ChatID, prog.directID, text, nil)
	}
	return b.sendRichParts(ctx, act.ChatID, act.ReplyToID, act.ThreadID, []string{text})
}

func (b *Bot) sendRichParts(ctx context.Context, chatID, replyTo int64, threadID int, parts []string) error {
	for _, part := range parts {
		msg, err := b.tg.SendRichHTML(ctx, chatID, replyTo, threadID, part, nil)
		if err != nil {
			// A group that turned into a supergroup mid-request answers with the
			// new chat id. The reply target and topic belong to the old chat, so
			// the retry drops both.
			var apiErr *tg.APIError
			if errors.As(err, &apiErr) && apiErr.MigrateToChatID != 0 && apiErr.MigrateToChatID != chatID {
				b.log.Info("chat migrated; resending", "from", chatID, "to", apiErr.MigrateToChatID)
				chatID, replyTo, threadID = apiErr.MigrateToChatID, 0, 0
				msg, err = b.tg.SendRichHTML(ctx, chatID, replyTo, threadID, part, nil)
			}
		}
		if err != nil {
			return err
		}
		if msg.MessageID != 0 {
			replyTo = msg.MessageID
		} else {
			replyTo = 0
		}
	}
	return nil
}

// SPDX-License-Identifier: Apache-2.0
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultTelegramAPIBase is Telegram's own server. A self-hosted one is set
// through TELEGRAM_API_BASE.
const DefaultTelegramAPIBase = "https://api.telegram.org"

// DefaultDenoiseModel is where the image puts the DPDFNet model.
const DefaultDenoiseModel = "/app/models/dpdfnet-baseline.onnx"

type Config struct {
	TelegramBotToken    string
	TelegramAPIBase     string
	DeepgramAPIKey      string
	DatabaseURL         string
	MigrationsDir       string
	AutoMigrate         bool
	HTTPAddr            string
	LogLevel            string
	TranscriptRetention time.Duration
	MaxMediaBytes       int64
	MaxMediaDuration    time.Duration
	// UserDailyAudioLimit is how much audio one person may have sent to
	// Deepgram in any 24 hours. Zero turns the limit off.
	UserDailyAudioLimit time.Duration
	JobStaleAfter       time.Duration
	MaxConcurrentJobs   int
	StatsTimezone       string
	StatsCacheTTL       time.Duration
	FFmpegPath          string
	// DenoiseFilter picks the denoiser for the retry (see docs/denoising.md):
	// "dpdfnet" (the DPDFNet network, run in Go), "afftdn" (an ffmpeg
	// filter), or "" (off, the default).
	DenoiseFilter string
	// DenoiseModel is the DPDFNet ONNX file dpdfnet loads. The image ships
	// it at the default path.
	DenoiseModel      string
	MediaTmpDir       string
	ExtractAboveBytes int64
	// BotAPIFilesDir is the working directory of a self-hosted Bot API server
	// as this process sees it. Such a server runs with --local, which means it
	// answers getFile with an absolute path and serves nothing over HTTP, so
	// the directory has to be mounted.
	BotAPIFilesDir string
	// TelegramReadyWait allows a self-hosted server to still be starting: it
	// shares a lifecycle with the bot and often loses the race by seconds.
	TelegramReadyWait time.Duration
}

func Load() (Config, error) {
	cfg := Config{
		TelegramBotToken: strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")),
		DeepgramAPIKey:   strings.TrimSpace(os.Getenv("DEEPGRAM_API_KEY")),
		DatabaseURL:      strings.TrimSpace(os.Getenv("DATABASE_URL")),
		TelegramAPIBase:  strings.TrimRight(valueOrDefault("TELEGRAM_API_BASE", DefaultTelegramAPIBase), "/"),
		MigrationsDir:    valueOrDefault("MIGRATIONS_DIR", "./migrations"),
		HTTPAddr:         valueOrDefault("HTTP_ADDR", ":8080"),
		LogLevel:         valueOrDefault("LOG_LEVEL", "info"),
	}
	var err error
	if cfg.AutoMigrate, err = strconv.ParseBool(valueOrDefault("AUTO_MIGRATE", "true")); err != nil {
		return Config{}, fmt.Errorf("AUTO_MIGRATE must be a boolean: %w", err)
	}
	if cfg.TranscriptRetention, err = time.ParseDuration(valueOrDefault("TRANSCRIPT_RETENTION", "2160h")); err != nil || cfg.TranscriptRetention <= 0 {
		return Config{}, fmt.Errorf("TRANSCRIPT_RETENTION must be a positive duration")
	}
	if cfg.MaxMediaBytes, err = strconv.ParseInt(valueOrDefault("MAX_MEDIA_BYTES", "20971520"), 10, 64); err != nil || cfg.MaxMediaBytes <= 0 {
		return Config{}, fmt.Errorf("MAX_MEDIA_BYTES must be a positive integer")
	}
	if cfg.MaxMediaDuration, err = time.ParseDuration(valueOrDefault("MAX_MEDIA_DURATION", "1h")); err != nil || cfg.MaxMediaDuration <= 0 {
		return Config{}, fmt.Errorf("MAX_MEDIA_DURATION must be a positive duration")
	}
	if cfg.UserDailyAudioLimit, err = time.ParseDuration(valueOrDefault("USER_DAILY_AUDIO_LIMIT", "1h")); err != nil || cfg.UserDailyAudioLimit < 0 {
		return Config{}, fmt.Errorf("USER_DAILY_AUDIO_LIMIT must be a duration, or 0 to turn the limit off")
	}
	// A file longer than the daily allowance could never be transcribed, and the
	// person would be told to come back tomorrow for something tomorrow cannot fix.
	if cfg.UserDailyAudioLimit > 0 && cfg.UserDailyAudioLimit < cfg.MaxMediaDuration {
		return Config{}, fmt.Errorf("USER_DAILY_AUDIO_LIMIT must be 0 or at least MAX_MEDIA_DURATION (%s)", cfg.MaxMediaDuration)
	}
	if cfg.JobStaleAfter, err = time.ParseDuration(valueOrDefault("JOB_STALE_AFTER", "30m")); err != nil || cfg.JobStaleAfter <= 0 {
		return Config{}, fmt.Errorf("JOB_STALE_AFTER must be a positive duration")
	}
	if cfg.MaxConcurrentJobs, err = strconv.Atoi(valueOrDefault("MAX_CONCURRENT_JOBS", "4")); err != nil || cfg.MaxConcurrentJobs < 1 || cfg.MaxConcurrentJobs > 64 {
		return Config{}, fmt.Errorf("MAX_CONCURRENT_JOBS must be an integer between 1 and 64")
	}
	if cfg.StatsCacheTTL, err = time.ParseDuration(valueOrDefault("STATS_CACHE_TTL", "5m")); err != nil || cfg.StatsCacheTTL <= 0 {
		return Config{}, fmt.Errorf("STATS_CACHE_TTL must be a positive duration")
	}
	if cfg.ExtractAboveBytes, err = strconv.ParseInt(valueOrDefault("EXTRACT_ABOVE_BYTES", "20971520"), 10, 64); err != nil || cfg.ExtractAboveBytes <= 0 {
		return Config{}, fmt.Errorf("EXTRACT_ABOVE_BYTES must be a positive integer")
	}
	// An empty FFMPEG_PATH disables extraction; media then goes to Deepgram as
	// Telegram stored it.
	cfg.FFmpegPath = strings.TrimSpace(os.Getenv("FFMPEG_PATH"))
	if _, set := os.LookupEnv("FFMPEG_PATH"); !set {
		cfg.FFmpegPath = "ffmpeg"
	}
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("DENOISE_FILTER"))); v {
	case "", "off":
		cfg.DenoiseFilter = ""
	case "afftdn", "dpdfnet":
		cfg.DenoiseFilter = v
	default:
		return Config{}, fmt.Errorf("DENOISE_FILTER must be dpdfnet, afftdn or off (got %q)", v)
	}
	cfg.DenoiseModel = valueOrDefault("DENOISE_MODEL", DefaultDenoiseModel)
	cfg.BotAPIFilesDir = strings.TrimRight(strings.TrimSpace(os.Getenv("BOT_API_FILES_DIR")), "/")
	cfg.MediaTmpDir = strings.TrimSpace(os.Getenv("MEDIA_TMP_DIR"))
	cfg.StatsTimezone = valueOrDefault("STATS_TIMEZONE", "Europe/Kyiv")
	if !validTimezone(cfg.StatsTimezone) {
		return Config{}, fmt.Errorf("STATS_TIMEZONE must be an IANA zone name such as Europe/Kyiv")
	}
	if cfg.TelegramReadyWait, err = time.ParseDuration(valueOrDefault("TELEGRAM_READY_WAIT", "30s")); err != nil || cfg.TelegramReadyWait < 0 {
		return Config{}, fmt.Errorf("TELEGRAM_READY_WAIT must be a duration")
	}
	if !strings.HasPrefix(cfg.TelegramAPIBase, "http://") && !strings.HasPrefix(cfg.TelegramAPIBase, "https://") {
		return Config{}, fmt.Errorf("TELEGRAM_API_BASE must be an http or https URL")
	}
	// A self-hosted server runs with --local, and a --local server answers
	// getFile with an absolute path while serving nothing over HTTP. Without a
	// mounted data directory every transcription would fail on download, so
	// this is a configuration error rather than a runtime surprise.
	if cfg.TelegramAPIBase != DefaultTelegramAPIBase && cfg.BotAPIFilesDir == "" {
		return Config{}, fmt.Errorf("BOT_API_FILES_DIR is required with a self-hosted TELEGRAM_API_BASE: such a server hands over files by absolute path and serves none over HTTP, so its data directory must be mounted")
	}
	if cfg.TelegramBotToken == "" {
		return Config{}, fmt.Errorf("TELEGRAM_BOT_TOKEN is required")
	}
	if cfg.DeepgramAPIKey == "" {
		return Config{}, fmt.Errorf("DEEPGRAM_API_KEY is required")
	}
	if cfg.DatabaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL is required")
	}
	return cfg, nil
}

// validTimezone keeps the value inside the IANA character set. PostgreSQL is
// the one that resolves the zone, and it receives the name as a bound
// parameter, so this is a readability guard rather than a security boundary.
func validTimezone(tz string) bool {
	if tz == "" || len(tz) > 64 {
		return false
	}
	for _, r := range tz {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '/', r == '_', r == '-', r == '+':
		default:
			return false
		}
	}
	return true
}

func valueOrDefault(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

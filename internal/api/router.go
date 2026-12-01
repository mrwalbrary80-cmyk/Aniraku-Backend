package api

import (
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/rs/zerolog"

	"github.com/Aniraku/Aniraku-Backend/internal/api/middleware"
	"github.com/Aniraku/Aniraku-Backend/internal/api/v1"
	"github.com/Aniraku/Aniraku-Backend/internal/auth"
	"github.com/Aniraku/Aniraku-Backend/internal/config"
)

// envInt reads a numeric env override, falling back to def when unset or
// malformed. Used for rate-limit tuning knobs.
func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// http_pprof is the standard net/http/pprof mux, bound to the admin group
// only when the server config opts in.
var http_pprof = newPprofMux()

func NewRouter(cfg *config.Config, log zerolog.Logger) (*chi.Mux, *middleware.RateLimiter) {
	r := chi.NewRouter()

	r.Use(middleware.RealIP)
	r.Use(chimw.CleanPath)
	r.Use(middleware.RequestID)
	r.Use(middleware.Recover(log))
	r.Use(middleware.Logging(log))
	r.Use(middleware.SecurityHeaders)
	r.Use(middleware.CORS)

	// Edge hardening: internal-token gate.
	r.Use(middleware.InternalToken)

	// Compression applies only to the JSON API response bodies.
	jsonCompress := func(next http.Handler) http.Handler {
		return chimw.Compress(5, "application/json", "text/plain")(next)
	}

	// Rate limiter.
	rl := middleware.NewRateLimiter(
		envInt("ANIRAKU_RATE_LIMIT", 30),
		envInt("ANIRAKU_RATE_BURST", 60),
		time.Second,
	)

	// Supabase JWKS configuration.
	jwksURL := cfg.Supabase.JWKSURL
	if jwksURL == "" {
		jwksURL = strings.TrimRight(cfg.Supabase.URL, "/") + "/auth/v1/.well-known/jwks.json"
	}

	jwks := auth.NewJWKS(jwksURL, log)
	issuer := strings.TrimRight(cfg.Supabase.URL, "/") + "/auth/v1"
	verifier := auth.NewVerifier(jwks, issuer, cfg.Supabase.JWTAud, log)
	authMiddleware := auth.Middleware(verifier, log)

	h := v1.NewHandlers(cfg, log)

	// Public endpoints.
	r.Group(func(r chi.Router) {
		r.Use(rl.Middleware)
		r.Use(jsonCompress)

		r.Get("/api/v1/health", h.Health)
		r.Get("/health", h.RootHealth)
		r.Get("/api/v1/version", h.Version)

		r.With(middleware.CacheShort).Get("/api/v1/anime/{id}", h.GetAnime)
		r.With(middleware.CacheShort).Get("/api/v1/anime/{id}/episodes", h.GetEpisodes)
		r.Get("/api/v1/anime/{id}/subtitles", h.GetAnimeSubtitles)
		r.With(middleware.CacheShort).Get("/api/v1/anime/{id}/track", h.GetAnimeTrack)
		r.With(middleware.CacheShort).Get("/api/v1/anime/{id}/logo", h.GetAnimeLogo)
		r.With(middleware.CacheShort).Get("/api/v1/anime/{id}/similar", h.GetSimilar)
		r.With(middleware.CacheShort).Get("/api/v1/anime/{id}/relations", h.GetRelations)

		r.Post("/api/v1/stream", h.Stream)
		r.Get("/api/v1/servers", h.GetServers)

		// Media proxy endpoints.
		r.Get("/api/v1/proxy", h.Proxy)
		r.Head("/api/v1/proxy", h.Proxy)

		// HLS proxy endpoint.
		r.Get("/api/v1/proxy.m3u8", h.Proxy)
		r.Head("/api/v1/proxy.m3u8", h.Proxy)

		r.Get("/api/v1/download", h.Download)
		r.Get("/ani/v1/epsrc", h.LegacyEpsrc)
		r.Post("/api/v1/anilist", h.AniListProxy)
	})

	// Auth-required endpoints.
	r.Group(func(r chi.Router) {
		r.Use(rl.Middleware)
		r.Use(jsonCompress)
		r.Use(authMiddleware)

		r.Post("/api/v1/anime/{id}/progress", h.SaveAnimeProgress)
		r.Post("/api/v1/anime/{animeId}/episode/{episode}/rating", h.SaveEpisodeRating)
		r.Get("/api/v1/anime/{animeId}/ratings", h.GetEpisodeRatings)
		r.Get("/api/v1/continue-watching", h.GetContinueWatching)

		r.Post("/api/v1/import/mal", h.ImportMAL)
		r.Post("/api/v1/import/anilist", h.ImportAniList)
		r.Get("/api/v1/import/{jobId}", h.ImportStatus)

		r.Post("/api/v1/export/mal", h.ExportMAL)
		r.Post("/api/v1/export/anilist", h.ExportAniList)

		r.Get("/api/v1/profile/{username}", h.GetProfile)
		r.Put("/api/v1/profile", h.UpdateProfile)

		r.Post("/api/v1/favorites", h.AddFavorite)
		r.Delete("/api/v1/favorites/{mediaId}", h.RemoveFavorite)
		r.Get("/api/v1/favorites", h.ListFavorites)

		r.Post("/api/v1/logs", h.ClientLog)

		r.Get("/api/v1/settings/{key}", h.GetSetting)
		r.Put("/api/v1/settings/{key}", h.UpdateSetting)

		r.Get("/api/v1/notifications", h.GetNotifications)
		r.Put("/api/v1/notifications/{id}/read", h.MarkNotificationRead)
		r.Put("/api/v1/notifications/read-all", h.MarkAllNotificationsRead)

		r.Get("/api/v1/sync", h.SyncStatus)
		r.Get("/api/v1/sync/{provider}/authorize", h.SyncAuthorize)
		r.Post("/api/v1/sync/callback", h.SyncCallbackGeneric)
		r.Post("/api/v1/sync/{provider}/callback", h.SyncCallback)
		r.Delete("/api/v1/sync/{provider}", h.SyncDisconnect)
		r.Post("/api/v1/sync/update", h.SyncUpdate)
		r.Put("/api/v1/sync/score", h.SyncScore)
	})

	// Admin-only endpoints.
	r.Group(func(r chi.Router) {
		r.Use(rl.Middleware)
		r.Use(jsonCompress)
		r.Use(authMiddleware)
		r.Use(auth.RequireAdmin(cfg.Supabase.URL, cfg.Supabase.AnonKey, log))

		r.Get("/api/v1/admin/stats", h.AdminStats)
		r.Get("/api/v1/metrics", h.Metrics)

		if cfg.Server.EnablePprof {
			r.Mount("/debug/pprof", http_pprof)
		}
	})

	// Unknown paths return JSON 404.
	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	})

	return r, rl
}

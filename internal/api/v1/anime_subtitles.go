package v1

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"
)

const animeSDKBaseURLEnv = "ANIME_SDK_BASE_URL"

const (
	defaultAnimeSubtitleAccept    = "text/vtt, text/plain;q=0.9, */*;q=0.5"
	defaultAnimeSubtitleUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/131.0.0.0 Safari/537.36"
)

var subtitleCuePattern = regexp.MustCompile(`(?m)^\s*(?:\d+\s*\n)?\d{2}:\d{2}(?::\d{2})?[.,]\d{3}\s+-->\s+\d{2}:\d{2}(?::\d{2})?[.,]\d{3}`)

type animeSDKSubtitle struct {
	URL      string `json:"url"`
	Label    string `json:"label"`
	Language string `json:"language"`
	Format   string `json:"format"`
	Encoding string `json:"encoding"`
}

type animeSDKTracks struct {
	Subtitles []animeSDKSubtitle `json:"subtitles"`
	Headers   map[string]string  `json:"headers"`
}

type readyAnimeSubtitle struct {
	URL      string `json:"url"`
	Label    string `json:"label"`
	Language string `json:"language"`
	Format   string `json:"format"`
	Provider string `json:"provider"`
}

func (h *Handlers) GetAnimeSubtitles(w http.ResponseWriter, r *http.Request) {
	animeID, err := strconv.Atoi(chi.URLParam(r, "id"))
	if err != nil || animeID <= 0 {
		h.respondError(w, http.StatusBadRequest, "invalid anime id")
		return
	}
	episode, err := strconv.Atoi(r.URL.Query().Get("episode"))
	if err != nil || episode <= 0 {
		h.respondError(w, http.StatusBadRequest, "invalid episode")
		return
	}
	var season *int
	if rawSeason := strings.TrimSpace(r.URL.Query().Get("season")); rawSeason != "" {
		value, parseErr := strconv.Atoi(rawSeason)
		if parseErr != nil || value < 0 {
			h.respondError(w, http.StatusBadRequest, "invalid season")
			return
		}
		season = &value
	}

	baseURL, err := animeSDKBaseURL()
	if err != nil {
		h.respondError(w, http.StatusServiceUnavailable, "anime SDK is not configured")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()

	providers := []string{"megaplay", "anikoto"}
	if excludedProvider := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("excludeProvider"))); excludedProvider != "" {
		switch excludedProvider {
		case "megaplay":
			providers = []string{"anikoto"}
		case "anikoto":
			providers = []string{"megaplay"}
		default:
			h.respondError(w, http.StatusBadRequest, "invalid subtitle provider")
			return
		}
	}
	results := make(chan animeSubtitleProviderResult, len(providers))
	for _, provider := range providers {
		go func(provider string) {
			results <- h.fetchAndVerifyAnimeSubtitleProvider(
				ctx,
				r,
				baseURL,
				animeID,
				episode,
				provider,
			)
		}(provider)
	}
	subdlResult := make(chan animeSubtitleProviderResult, 1)
	go func() {
		subdlResult <- h.fetchAndVerifySubDLSubtitleProvider(
			ctx,
			r,
			baseURL,
			animeID,
			episode,
			season,
		)
	}()
	wyzieTracksResult := make(chan animeSDKTrackLookupResult, 1)
	go func() {
		tracks, status, lookupErr := h.requestAnimeSDKWyzieTracks(
			ctx,
			baseURL,
			animeID,
			episode,
			season,
		)
		wyzieTracksResult <- animeSDKTrackLookupResult{
			tracks: tracks,
			status: status,
			err:    lookupErr,
		}
	}()

	failedRequests := 0
	var currentSubtitles []readyAnimeSubtitle
	for received := 0; received < len(providers); received++ {
		select {
		case result := <-results:
			if result.failed {
				failedRequests++
			}
			if hasArabicAnimeSubtitle(result.subtitles) {
				cancel()
				respondReadyAnimeSubtitles(h, w, animeID, episode, result.subtitles)
				return
			}
			currentSubtitles = append(currentSubtitles, result.subtitles...)
		case <-ctx.Done():
			h.respondError(w, http.StatusGatewayTimeout, "subtitle source verification timed out")
			return
		}
	}

	select {
	case result := <-subdlResult:
		if result.failed {
			failedRequests++
		}
		if hasArabicAnimeSubtitle(result.subtitles) {
			currentSubtitles = append(currentSubtitles, result.subtitles...)
		}
	case <-ctx.Done():
		h.respondError(w, http.StatusGatewayTimeout, "subtitle source verification timed out")
		return
	}

	if !hasArabicAnimeSubtitle(currentSubtitles) {
		var lookup animeSDKTrackLookupResult
		select {
		case lookup = <-wyzieTracksResult:
		case <-ctx.Done():
			h.respondError(w, http.StatusGatewayTimeout, "subtitle source verification timed out")
			return
		}
		result := h.verifyAndCacheWyzieSubtitleTracks(ctx, r, baseURL, lookup)
		if result.failed {
			failedRequests++
		}
		currentSubtitles = append(currentSubtitles, result.subtitles...)
	}

	if failedRequests == len(providers)+2 {
		h.respondError(w, http.StatusBadGateway, "anime SDK subtitle lookup failed")
		return
	}
	respondReadyAnimeSubtitles(h, w, animeID, episode, currentSubtitles)
}

type animeSDKSubtitleCandidate struct {
	track    animeSDKSubtitle
	rawURL   string
	headers  map[string]string
	provider string
}

type animeSubtitleProviderResult struct {
	subtitles []readyAnimeSubtitle
	failed    bool
}

type animeSDKTrackLookupResult struct {
	tracks animeSDKTracks
	status int
	err    error
}

func respondReadyAnimeSubtitles(
	h *Handlers,
	w http.ResponseWriter,
	animeID, episode int,
	subtitles []readyAnimeSubtitle,
) {
	unique := make([]readyAnimeSubtitle, 0, len(subtitles))
	seen := make(map[string]struct{}, len(subtitles))
	for _, subtitle := range subtitles {
		if _, exists := seen[subtitle.URL]; exists {
			continue
		}
		seen[subtitle.URL] = struct{}{}
		unique = append(unique, subtitle)
	}
	sort.SliceStable(unique, func(i, j int) bool {
		return isArabicSubtitleLanguage(unique[i].Language) &&
			!isArabicSubtitleLanguage(unique[j].Language)
	})
	h.respondJSON(w, http.StatusOK, map[string]any{
		"animeId":   animeID,
		"episode":   episode,
		"subtitles": unique,
	})
}

func hasArabicAnimeSubtitle(subtitles []readyAnimeSubtitle) bool {
	for _, subtitle := range subtitles {
		if isArabicSubtitleLanguage(subtitle.Language) {
			return true
		}
	}
	return false
}

func (h *Handlers) fetchAndVerifyAnimeSubtitleProvider(
	ctx context.Context,
	r *http.Request,
	baseURL *url.URL,
	animeID, episode int,
	provider string,
) animeSubtitleProviderResult {
	tracks, status, fetchErr := h.requestAnimeSDKTracks(ctx, baseURL, animeID, episode, provider)
	if fetchErr != nil {
		h.log.Warn().Err(fetchErr).Str("provider", provider).Msg("anime SDK subtitle lookup failed")
		return animeSubtitleProviderResult{failed: true}
	}
	if status != http.StatusOK {
		failed := status >= http.StatusInternalServerError || status == http.StatusTooManyRequests
		h.log.Warn().Int("status", status).Str("provider", provider).Msg("anime SDK subtitle lookup rejected")
		return animeSubtitleProviderResult{failed: failed}
	}
	return h.verifyAndProxyAnimeSDKTracks(ctx, r, tracks, provider, false)
}

func (h *Handlers) fetchAndVerifySubDLSubtitleProvider(
	ctx context.Context,
	r *http.Request,
	baseURL *url.URL,
	animeID, episode int,
	season *int,
) animeSubtitleProviderResult {
	tracks, status, fetchErr := h.requestAnimeSDKSubDLTracks(
		ctx,
		baseURL,
		animeID,
		episode,
		season,
	)
	if fetchErr != nil {
		h.log.Warn().Err(fetchErr).Str("provider", "subdl").Msg("SubDL subtitle lookup failed")
		return animeSubtitleProviderResult{failed: true}
	}
	if status != http.StatusOK {
		failed := status == http.StatusUnauthorized || status == http.StatusForbidden ||
			status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
		h.log.Warn().Int("status", status).Str("provider", "subdl").Msg("SubDL subtitle lookup rejected")
		return animeSubtitleProviderResult{failed: failed}
	}
	return h.verifyAndProxyAnimeSDKTracks(ctx, r, tracks, "subdl", true)
}

func (h *Handlers) verifyAndProxyAnimeSDKTracks(
	ctx context.Context,
	r *http.Request,
	tracks animeSDKTracks,
	provider string,
	arabicOnly bool,
) animeSubtitleProviderResult {
	candidates := make([]animeSDKSubtitleCandidate, 0, len(tracks.Subtitles))
	for _, track := range tracks.Subtitles {
		rawURL, headers := unwrapAnimeSDKProxyURL(track.URL, tracks.Headers)
		candidates = append(candidates, animeSDKSubtitleCandidate{
			track:    track,
			rawURL:   rawURL,
			headers:  safeSubtitleHeaders(headers),
			provider: provider,
		})
	}

	verified := make([]*readyAnimeSubtitle, len(candidates))
	workers := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i := range candidates {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			select {
			case workers <- struct{}{}:
				defer func() { <-workers }()
			case <-ctx.Done():
				return
			}

			candidate := candidates[index]
			format, language, ok := h.verifyAnimeSubtitle(ctx, candidate)
			if !ok {
				return
			}
			if arabicOnly && language != "ar" {
				return
			}
			headersJSON, marshalErr := json.Marshal(candidate.headers)
			if marshalErr != nil {
				return
			}
			proxyURL := proxyMediaURL(
				requestPublicBaseURL(r),
				candidate.rawURL,
				url.QueryEscape(string(headersJSON)),
			)
			label := strings.TrimSpace(candidate.track.Label)
			if label == "" {
				label = language
			}
			verified[index] = &readyAnimeSubtitle{
				URL:      proxyURL,
				Label:    label,
				Language: language,
				Format:   format,
				Provider: provider,
			}
		}(i)
	}
	wg.Wait()

	subtitles := make([]readyAnimeSubtitle, 0, len(verified))
	for _, track := range verified {
		if track != nil {
			subtitles = append(subtitles, *track)
		}
	}
	return animeSubtitleProviderResult{subtitles: subtitles}
}

func animeSDKBaseURL() (*url.URL, error) {
	raw := strings.TrimRight(strings.TrimSpace(os.Getenv(animeSDKBaseURLEnv)), "/")
	if raw == "" {
		return nil, fmt.Errorf("%s is empty", animeSDKBaseURLEnv)
	}
	baseURL, err := url.Parse(raw)
	if err != nil || (baseURL.Scheme != "http" && baseURL.Scheme != "https") ||
		baseURL.Hostname() == "" || baseURL.User != nil || baseURL.RawQuery != "" ||
		baseURL.Fragment != "" {
		return nil, fmt.Errorf("%s must be an absolute HTTP(S) URL", animeSDKBaseURLEnv)
	}
	return baseURL, nil
}

func (h *Handlers) requestAnimeSDKTracks(
	ctx context.Context,
	baseURL *url.URL,
	animeID, episode int,
	provider string,
) (animeSDKTracks, int, error) {
	endpoint := *baseURL
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/meta/tracks"
	query := endpoint.Query()
	query.Set("provider", "anilist")
	query.Set("id", "anilist:"+strconv.Itoa(animeID))
	query.Set("episode", strconv.Itoa(episode))
	query.Set("contentProvider", provider)
	query.Set("language", "sub")
	endpoint.RawQuery = query.Encode()

	return h.requestAnimeSDKTrackEndpoint(ctx, baseURL, endpoint)
}

func (h *Handlers) requestAnimeSDKSubDLTracks(
	ctx context.Context,
	baseURL *url.URL,
	animeID, episode int,
	season *int,
) (animeSDKTracks, int, error) {
	endpoint := *baseURL
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/meta/subtitles"
	query := endpoint.Query()
	query.Set("provider", "anilist")
	query.Set("id", "anilist:"+strconv.Itoa(animeID))
	query.Set("episode", strconv.Itoa(episode))
	query.Set("subtitleProvider", "subdl")
	if season != nil {
		query.Set("season", strconv.Itoa(*season))
	}
	endpoint.RawQuery = query.Encode()
	return h.requestAnimeSDKTrackEndpoint(ctx, baseURL, endpoint)
}

func (h *Handlers) requestAnimeSDKWyzieTracks(
	ctx context.Context,
	baseURL *url.URL,
	animeID, episode int,
	season *int,
) (animeSDKTracks, int, error) {
	endpoint := *baseURL
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/meta/subtitles"
	query := endpoint.Query()
	query.Set("provider", "anilist")
	query.Set("id", "anilist:"+strconv.Itoa(animeID))
	query.Set("episode", strconv.Itoa(episode))
	query.Set("subtitleProvider", "wyzie")
	query.Set("language", "ar")
	if season != nil {
		query.Set("season", strconv.Itoa(*season))
	}
	endpoint.RawQuery = query.Encode()
	return h.requestAnimeSDKTrackEndpoint(ctx, baseURL, endpoint)
}

func (h *Handlers) requestAnimeSDKTrackEndpoint(
	ctx context.Context,
	baseURL *url.URL,
	endpoint url.URL,
) (animeSDKTracks, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return animeSDKTracks{}, 0, err
	}
	req.Header.Set("Accept", "application/json")
	client := h.httpClient
	if isLoopbackAnimeSDK(baseURL.Hostname()) {
		// The SDK URL is operator-configured and may intentionally be local.
		// Keep redirects disabled so that this exception cannot be redirected
		// to an unrelated private service.
		client = &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	if client == nil {
		return animeSDKTracks{}, 0, fmt.Errorf("anime SDK HTTP client is unavailable")
	}
	resp, err := client.Do(req)
	if err != nil {
		return animeSDKTracks{}, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.CopyN(io.Discard, resp.Body, 4096)
		return animeSDKTracks{}, resp.StatusCode, nil
	}

	var tracks animeSDKTracks
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tracks); err != nil {
		return animeSDKTracks{}, resp.StatusCode, fmt.Errorf("decode anime SDK tracks: %w", err)
	}
	return tracks, resp.StatusCode, nil
}

func isLoopbackAnimeSDK(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func unwrapAnimeSDKProxyURL(rawURL string, headers map[string]string) (string, map[string]string) {
	parsed, err := url.Parse(rawURL)
	if err != nil || !strings.HasSuffix(strings.TrimRight(parsed.Path, "/"), "/proxy") {
		return rawURL, headers
	}
	target := parsed.Query().Get("url")
	if target == "" {
		return rawURL, headers
	}
	if encodedHeaders := parsed.Query().Get("h"); encodedHeaders != "" {
		decoded, decodeErr := base64.StdEncoding.DecodeString(encodedHeaders)
		if decodeErr != nil {
			decoded, decodeErr = base64.RawStdEncoding.DecodeString(encodedHeaders)
		}
		if decodeErr == nil {
			var proxyHeaders map[string]string
			if json.Unmarshal(decoded, &proxyHeaders) == nil {
				for key, value := range proxyHeaders {
					if headers == nil {
						headers = make(map[string]string)
					}
					headers[key] = value
				}
			}
		}
	}
	return target, headers
}

func safeSubtitleHeaders(input map[string]string) map[string]string {
	allowed := map[string]struct{}{
		"accept":          {},
		"accept-language": {},
		"origin":          {},
		"referer":         {},
		"user-agent":      {},
	}
	headers := make(map[string]string)
	for key, value := range input {
		if _, ok := allowed[strings.ToLower(strings.TrimSpace(key))]; ok && strings.TrimSpace(value) != "" {
			headers[http.CanonicalHeaderKey(key)] = value
		}
	}
	if headers["Accept"] == "" {
		headers["Accept"] = defaultAnimeSubtitleAccept
	}
	if headers["User-Agent"] == "" {
		headers["User-Agent"] = defaultAnimeSubtitleUserAgent
	}
	return headers
}

func (h *Handlers) verifyAnimeSubtitle(
	ctx context.Context,
	candidate animeSDKSubtitleCandidate,
) (string, string, bool) {
	target, err := url.Parse(candidate.rawURL)
	if err != nil || (target.Scheme != "https" && target.Scheme != "http") ||
		target.Hostname() == "" || target.User != nil || h.httpClient == nil {
		h.log.Warn().Str("provider", candidate.provider).Msg("subtitle track has an invalid URL")
		return "", "", false
	}
	format := normalizeAnimeSubtitleFormat(candidate.track.Format, target.Path)
	if format == "" {
		h.log.Warn().Str("provider", candidate.provider).Str("host", target.Hostname()).Msg("subtitle format is unsupported")
		return "", "", false
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, candidate.rawURL, nil)
	if err != nil {
		h.log.Warn().Err(err).Str("provider", candidate.provider).Str("host", target.Hostname()).Msg("subtitle URL request could not be created")
		return "", "", false
	}
	req.Header.Set("Accept", defaultAnimeSubtitleAccept)
	req.Header.Set("Range", "bytes=0-65535")
	req.Header.Set("User-Agent", defaultAnimeSubtitleUserAgent)
	for key, value := range candidate.headers {
		req.Header.Set(key, value)
	}
	resp, err := h.httpClient.Do(req)
	if err != nil {
		h.log.Warn().Err(err).Str("provider", candidate.provider).Str("host", target.Hostname()).Msg("subtitle file is not reachable")
		return "", "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		h.log.Warn().Int("status", resp.StatusCode).Str("provider", candidate.provider).Str("host", target.Hostname()).Msg("subtitle file rejected")
		return "", "", false
	}
	content, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil || !subtitleContentHasCues(content) {
		h.log.Warn().Err(err).Str("provider", candidate.provider).Str("host", target.Hostname()).Msg("subtitle file has no valid cues")
		return "", "", false
	}

	language := normalizeAnimeSubtitleLanguage(candidate.track.Language, candidate.track.Label)
	if language == "" {
		h.log.Warn().Str("provider", candidate.provider).Str("host", target.Hostname()).Msg("subtitle language is missing")
		return "", "", false
	}
	if language == "ar" && !subtitleContentHasArabic(content) {
		h.log.Warn().Str("provider", candidate.provider).Str("host", target.Hostname()).Msg("Arabic subtitle contains no Arabic text")
		return "", "", false
	}
	return format, language, true
}

func normalizeAnimeSubtitleFormat(format, path string) string {
	format = strings.ToLower(strings.TrimSpace(format))
	if format == "" {
		lowerPath := strings.ToLower(path)
		switch {
		case strings.HasSuffix(lowerPath, ".vtt"):
			format = "vtt"
		case strings.HasSuffix(lowerPath, ".srt"):
			format = "srt"
		}
	}
	if format == "vtt" || format == "srt" {
		return format
	}
	return ""
}

func normalizeAnimeSubtitleLanguage(language, label string) string {
	if isArabicSubtitleLanguage(language) || isArabicSubtitleLanguage(label) {
		return "ar"
	}
	value := strings.ToLower(strings.TrimSpace(language))
	if value == "" {
		value = strings.ToLower(strings.TrimSpace(label))
	}
	return value
}

func isArabicSubtitleLanguage(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	for _, alias := range []string{"ar", "ara", "arabic", "العربية", "عربي"} {
		if value == alias || strings.HasPrefix(value, alias+" ") ||
			strings.HasPrefix(value, alias+"(") || strings.HasPrefix(value, alias+"-") {
			return true
		}
	}
	return strings.Contains(value, "العربية")
}

func isEnglishSubtitleLanguage(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	for _, alias := range []string{"en", "eng", "english"} {
		if value == alias || strings.HasPrefix(value, alias+" ") ||
			strings.HasPrefix(value, alias+"(") || strings.HasPrefix(value, alias+"-") {
			return true
		}
	}
	return false
}

func subtitleContentHasCues(content []byte) bool {
	return subtitleCuePattern.Match(content)
}

func subtitleContentHasArabic(content []byte) bool {
	for _, r := range string(content) {
		if unicode.IsLetter(r) &&
			((r >= 0x0600 && r <= 0x06ff) ||
				(r >= 0x0750 && r <= 0x077f) ||
				(r >= 0x08a0 && r <= 0x08ff)) {
			return true
		}
	}
	return false
}

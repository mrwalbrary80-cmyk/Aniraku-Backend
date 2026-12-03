package v1

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/transform"
)

const (
	wyzieSubtitleCacheTTL = 30 * time.Minute
	wyzieSubtitleMaxFile  = 4 << 20
	wyzieSubtitleCacheMax = 16 << 20
	wyzieSubtitleMaxItems = 64
	wyzieSubtitleMaxTry   = 5
	wyzieRejectedURLTTL   = 2 * time.Minute
)

var wyzieTimingLine = regexp.MustCompile(
	`^\s*(\d{1,2}:\d{2}(?::\d{2})?[.,]\d{3})[ \t]+-->[ \t]*(\d{1,2}:\d{2}(?::\d{2})?[.,]\d{3})(?:[ \t]+.*)?\s*$`,
)
var wyzieFileTokenPattern = regexp.MustCompile(`^[a-f0-9]{48}$`)

type cachedWyzieSubtitle struct {
	data      []byte
	format    string
	sourceURL string
	fetchedAt time.Time
}

type wyzieSubtitleFileCache struct {
	mu       sync.Mutex
	byID     map[string]cachedWyzieSubtitle
	byURL    map[string]string
	rejected map[string]time.Time
	size     int
}

func (c *wyzieSubtitleFileCache) isRejected(sourceURL string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initialize()
	now := time.Now()
	c.evictExpired(now)
	expiry, ok := c.rejected[sourceURL]
	if !ok {
		return false
	}
	if now.After(expiry) {
		delete(c.rejected, sourceURL)
		return false
	}
	return true
}

func (c *wyzieSubtitleFileCache) reject(sourceURL string) {
	if sourceURL == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initialize()
	now := time.Now()
	c.evictExpired(now)
	if len(c.rejected) >= wyzieSubtitleMaxItems*2 {
		var oldestURL string
		var oldestExpiry time.Time
		for value, expiry := range c.rejected {
			if oldestURL == "" || expiry.Before(oldestExpiry) {
				oldestURL, oldestExpiry = value, expiry
			}
		}
		delete(c.rejected, oldestURL)
	}
	c.rejected[sourceURL] = now.Add(wyzieRejectedURLTTL)
}

func (c *wyzieSubtitleFileCache) findByURL(sourceURL string) (string, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initialize()
	now := time.Now()
	c.evictExpired(now)
	id, ok := c.byURL[sourceURL]
	if !ok {
		return "", "", false
	}
	entry, ok := c.byID[id]
	if !ok {
		delete(c.byURL, sourceURL)
		return "", "", false
	}
	return id, entry.format, true
}

func (c *wyzieSubtitleFileCache) store(sourceURL, format string, data []byte) (string, bool) {
	if sourceURL == "" || len(data) == 0 || len(data) > wyzieSubtitleMaxFile {
		return "", false
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", false
	}
	id := hex.EncodeToString(token[:])

	c.mu.Lock()
	defer c.mu.Unlock()
	c.initialize()
	now := time.Now()
	c.evictExpired(now)
	if existing, ok := c.byURL[sourceURL]; ok {
		if _, found := c.byID[existing]; found {
			return existing, true
		}
		delete(c.byURL, sourceURL)
	}
	for c.size+len(data) > wyzieSubtitleCacheMax || len(c.byID) >= wyzieSubtitleMaxItems {
		if !c.evictOldest() {
			return "", false
		}
	}
	c.byID[id] = cachedWyzieSubtitle{
		data:      append([]byte(nil), data...),
		format:    format,
		sourceURL: sourceURL,
		fetchedAt: now,
	}
	c.byURL[sourceURL] = id
	c.size += len(data)
	return id, true
}

func (c *wyzieSubtitleFileCache) getByID(id string) ([]byte, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initialize()
	c.evictExpired(time.Now())
	entry, ok := c.byID[id]
	if !ok {
		return nil, "", false
	}
	return append([]byte(nil), entry.data...), entry.format, true
}

func (c *wyzieSubtitleFileCache) initialize() {
	if c.byID == nil {
		c.byID = make(map[string]cachedWyzieSubtitle)
		c.byURL = make(map[string]string)
		c.rejected = make(map[string]time.Time)
	}
}

func (c *wyzieSubtitleFileCache) evictExpired(now time.Time) {
	for id, entry := range c.byID {
		if now.Sub(entry.fetchedAt) >= wyzieSubtitleCacheTTL {
			c.remove(id, entry)
		}
	}
	for sourceURL, expiry := range c.rejected {
		if !now.Before(expiry) {
			delete(c.rejected, sourceURL)
		}
	}
}

func (c *wyzieSubtitleFileCache) evictOldest() bool {
	var oldestID string
	var oldest cachedWyzieSubtitle
	for id, entry := range c.byID {
		if oldestID == "" || entry.fetchedAt.Before(oldest.fetchedAt) {
			oldestID, oldest = id, entry
		}
	}
	if oldestID == "" {
		return false
	}
	c.remove(oldestID, oldest)
	return true
}

func (c *wyzieSubtitleFileCache) remove(id string, entry cachedWyzieSubtitle) {
	delete(c.byID, id)
	if c.byURL[entry.sourceURL] == id {
		delete(c.byURL, entry.sourceURL)
	}
	c.size -= len(entry.data)
}

func (h *Handlers) verifyAndCacheWyzieSubtitleTracks(
	ctx context.Context,
	r *http.Request,
	baseURL *url.URL,
	lookup animeSDKTrackLookupResult,
) animeSubtitleProviderResult {
	tracks, status, fetchErr := lookup.tracks, lookup.status, lookup.err
	if fetchErr != nil {
		h.log.Warn().Err(fetchErr).Str("provider", "wyzie").Msg("Wyzie subtitle lookup failed")
		return animeSubtitleProviderResult{failed: true}
	}
	if status != http.StatusOK {
		failed := status == http.StatusUnauthorized || status == http.StatusForbidden ||
			status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
		h.log.Warn().Int("status", status).Str("provider", "wyzie").Msg("Wyzie subtitle lookup rejected")
		return animeSubtitleProviderResult{failed: failed}
	}

	for _, language := range []string{"ar", "en"} {
		attempted := 0
		for _, track := range tracks.Subtitles {
			matchesLanguage := isArabicSubtitleLanguage(track.Language)
			if language == "en" {
				matchesLanguage = isEnglishSubtitleLanguage(track.Language)
			}
			if !matchesLanguage || attempted >= wyzieSubtitleMaxTry {
				continue
			}
			format := normalizeAnimeSubtitleFormat(track.Format, track.URL)
			if format == "" {
				continue
			}
			rawURL, headers := unwrapAnimeSDKProxyURL(track.URL, tracks.Headers)
			if !isWyzieSubtitleFileURL(rawURL, baseURL) {
				h.log.Warn().Str("provider", "wyzie").Msg("Wyzie subtitle URL was rejected")
				continue
			}
			attempted++

			if h.wyzieSubtitleFiles.isRejected(rawURL) {
				continue
			}
			cacheID, cachedFormat, cached := h.wyzieSubtitleFiles.findByURL(rawURL)
			if !cached {
				candidate := animeSDKSubtitleCandidate{
					track:    track,
					rawURL:   rawURL,
					headers:  safeSubtitleHeaders(headers),
					provider: "wyzie",
				}
				content, validatedFormat, ok, downloadErr := h.downloadAndValidateWyzieSubtitle(ctx, baseURL, candidate)
				if downloadErr != nil {
					h.log.Warn().Err(downloadErr).Str("provider", "wyzie").Msg("Wyzie subtitle file rejected")
				}
				if !ok {
					h.wyzieSubtitleFiles.reject(rawURL)
					continue
				}
				cacheID, cached = h.wyzieSubtitleFiles.store(rawURL, validatedFormat, content)
				cachedFormat = validatedFormat
				if !cached {
					h.log.Warn().Str("provider", "wyzie").Msg("Wyzie subtitle cache is full")
					continue
				}
			}

			label := strings.TrimSpace(track.Label)
			if label == "" {
				label = "Arabic"
				if language == "en" {
					label = "English"
				}
			}
			proxyURL := requestPublicBaseURL(r) + "/api/v1/proxy?subtitle=" + url.QueryEscape(cacheID)
			return animeSubtitleProviderResult{
				subtitles: []readyAnimeSubtitle{{
					URL:      proxyURL,
					Label:    label,
					Language: language,
					Format:   cachedFormat,
					Provider: "wyzie",
				}},
			}
		}
	}
	return animeSubtitleProviderResult{}
}

func (h *Handlers) downloadAndValidateWyzieSubtitle(
	ctx context.Context,
	baseURL *url.URL,
	candidate animeSDKSubtitleCandidate,
) ([]byte, string, bool, error) {
	if !isWyzieSubtitleFileURL(candidate.rawURL, baseURL) {
		return nil, "", false, fmt.Errorf("subtitle download URL is not the configured SDK file endpoint")
	}
	format := normalizeAnimeSubtitleFormat(candidate.track.Format, candidate.rawURL)
	if format == "" {
		return nil, "", false, fmt.Errorf("unsupported subtitle format")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, candidate.rawURL, nil)
	if err != nil {
		return nil, "", false, fmt.Errorf("create subtitle download request: %w", err)
	}
	req.Header.Set("Accept", defaultAnimeSubtitleAccept)
	req.Header.Set("User-Agent", defaultAnimeSubtitleUserAgent)
	for key, value := range candidate.headers {
		req.Header.Set(key, value)
	}
	client := h.downloadClient
	if isLoopbackAnimeSDK(baseURL.Hostname()) {
		client = &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	} else if client == nil {
		client = h.httpClient
	}
	if client == nil {
		return nil, "", false, fmt.Errorf("subtitle download client is unavailable")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", false, fmt.Errorf("download subtitle file: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", false, fmt.Errorf("subtitle download returned HTTP %d", resp.StatusCode)
	}
	content, err := io.ReadAll(io.LimitReader(resp.Body, wyzieSubtitleMaxFile+1))
	if err != nil {
		return nil, "", false, fmt.Errorf("read subtitle file: %w", err)
	}
	if len(content) == 0 || len(content) > wyzieSubtitleMaxFile {
		return nil, "", false, fmt.Errorf("subtitle file size is outside the accepted limit")
	}
	content, ok := decodeWyzieSubtitle(content, candidate.track.Encoding)
	if !ok || !validWyzieSubtitle(content, format) {
		return nil, "", false, fmt.Errorf("subtitle file has invalid encoding or timing cues")
	}
	if isArabicSubtitleLanguage(candidate.track.Language) {
		if !subtitleContentHasArabic(content) {
			return nil, "", false, fmt.Errorf("Arabic subtitle contains no Arabic text")
		}
	} else if isEnglishSubtitleLanguage(candidate.track.Language) {
		if !subtitleContentHasEnglish(content) {
			return nil, "", false, fmt.Errorf("English subtitle contains no Latin text")
		}
	} else {
		return nil, "", false, fmt.Errorf("subtitle language is unsupported")
	}
	return content, format, true, nil
}

func isWyzieSubtitleFileURL(rawURL string, baseURL *url.URL) bool {
	target, err := url.Parse(rawURL)
	if err != nil || target.User != nil || target.Fragment != "" ||
		!strings.EqualFold(target.Scheme, baseURL.Scheme) ||
		!strings.EqualFold(target.Host, baseURL.Host) ||
		target.Path != strings.TrimRight(baseURL.Path, "/")+"/meta/subtitle-file" {
		return false
	}
	query := target.Query()
	return query.Get("provider") == "wyzie" &&
		len(query.Get("id")) == 48 &&
		wyzieFileTokenPattern.MatchString(query.Get("id"))
}

func decodeWyzieSubtitle(content []byte, encoding string) ([]byte, bool) {
	encoding = strings.TrimSpace(encoding)
	if encoding == "" || strings.EqualFold(encoding, "utf-8") || strings.EqualFold(encoding, "utf8") {
		if !utf8.Valid(content) {
			return nil, false
		}
		return bytes.TrimPrefix(content, []byte{0xef, 0xbb, 0xbf}), true
	}
	decoder, err := htmlindex.Get(encoding)
	if err != nil {
		return nil, false
	}
	decoded, _, err := transform.Bytes(decoder.NewDecoder(), content)
	if err != nil || !utf8.Valid(decoded) {
		return nil, false
	}
	return bytes.TrimPrefix(decoded, []byte{0xef, 0xbb, 0xbf}), true
}

func validWyzieSubtitle(content []byte, format string) bool {
	text := strings.ReplaceAll(string(content), "\r\n", "\n")
	if format == "vtt" && !strings.HasPrefix(strings.TrimSpace(text), "WEBVTT") {
		return false
	}
	lastStart := int64(-1)
	cueCount := 0
	for _, line := range strings.Split(text, "\n") {
		if !strings.Contains(line, "-->") {
			continue
		}
		match := wyzieTimingLine.FindStringSubmatch(line)
		if len(match) != 3 {
			return false
		}
		start, startOK := subtitleTimestampMilliseconds(match[1])
		end, endOK := subtitleTimestampMilliseconds(match[2])
		if !startOK || !endOK || end <= start || start < lastStart {
			return false
		}
		lastStart = start
		cueCount++
	}
	return cueCount > 0
}

func subtitleTimestampMilliseconds(value string) (int64, bool) {
	value = strings.ReplaceAll(value, ",", ".")
	parts := strings.Split(value, ".")
	if len(parts) != 2 || len(parts[1]) != 3 {
		return 0, false
	}
	clock := strings.Split(parts[0], ":")
	if len(clock) != 2 && len(clock) != 3 {
		return 0, false
	}
	values := make([]int64, len(clock))
	for i, part := range clock {
		number, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return 0, false
		}
		values[i] = number
	}
	if values[len(values)-1] >= 60 || (len(values) == 3 && values[1] >= 60) {
		return 0, false
	}
	millis, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return 0, false
	}
	var total int64
	for _, part := range values {
		total = total*60 + part
	}
	return total*1000 + millis, true
}

func subtitleContentHasEnglish(content []byte) bool {
	for _, char := range string(content) {
		if unicode.IsLetter(char) && unicode.In(char, unicode.Latin) {
			return true
		}
	}
	return false
}

func wyzieSubtitleProxyContentType(format string) string {
	if format == "vtt" {
		return "text/vtt; charset=utf-8"
	}
	return "application/x-subrip; charset=utf-8"
}

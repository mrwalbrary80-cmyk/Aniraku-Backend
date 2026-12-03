
package v1

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog"
)

func TestGetAnimeSubtitlesFiltersBlockedAndNonArabicTracks(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/meta/tracks", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("provider") != "anilist" ||
			r.URL.Query().Get("id") != "anilist:21" ||
			r.URL.Query().Get("episode") != "3" ||
			r.URL.Query().Get("language") != "sub" {
			t.Errorf("unexpected anime SDK query: %s", r.URL.RawQuery)
		}
		if r.URL.Query().Get("contentProvider") == "anikoto" {
			http.Error(w, "provider unavailable", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(animeSDKTracks{
			Headers: map[string]string{"Referer": "https://megaplay.buzz/"},
			Subtitles: []animeSDKSubtitle{
				{URL: testServerURL(r, "/arabic.vtt"), Label: "Arabic", Language: "ar", Format: "vtt"},
				{URL: testServerURL(r, "/english.vtt"), Label: "English", Language: "en", Format: "vtt"},
				{URL: testServerURL(r, "/blocked.vtt"), Label: "Arabic", Language: "ar", Format: "vtt"},
				{URL: testServerURL(r, "/fake-arabic.vtt"), Label: "العربية", Language: "ara", Format: "vtt"},
			},
		})
	})
	mux.HandleFunc("/arabic.vtt", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nمرحبا\n"))
	})
	mux.HandleFunc("/english.vtt", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHello\n"))
	})
	mux.HandleFunc("/blocked.vtt", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	})
	mux.HandleFunc("/fake-arabic.vtt", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nEnglish text\n"))
	})
	sdkServer := httptest.NewServer(mux)
	defer sdkServer.Close()
	t.Setenv(animeSDKBaseURLEnv, sdkServer.URL)

	handler := &Handlers{httpClient: sdkServer.Client(), log: zerolog.Nop()}
	router := chi.NewRouter()
	router.Get("/api/v1/anime/{id}/subtitles", handler.GetAnimeSubtitles)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/anime/21/subtitles?episode=3", nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Subtitles []readyAnimeSubtitle `json:"subtitles"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.Subtitles) != 2 {
		t.Fatalf("got %d subtitles; want only the two verified tracks: %+v", len(response.Subtitles), response.Subtitles)
	}
	if response.Subtitles[0].Language != "ar" || response.Subtitles[1].Language != "en" {
		t.Fatalf("unexpected returned languages: %+v", response.Subtitles)
	}
	for _, subtitle := range response.Subtitles {
		if subtitle.Provider != "megaplay" || subtitle.Format != "vtt" {
			t.Errorf("unexpected subtitle metadata: %+v", subtitle)
		}
		proxyURL, err := url.Parse(subtitle.URL)
		if err != nil || proxyURL.Path != "/api/v1/proxy" {
			t.Errorf("subtitle URL is not wrapped by backend proxy: %q", subtitle.URL)
			continue
		}
		targetURL, err := url.Parse(proxyURL.Query().Get("url"))
		if err != nil || !strings.HasSuffix(strings.ToLower(targetURL.Path), ".vtt") {
			t.Errorf("proxy URL did not preserve the original VTT path: %q", proxyURL.Query().Get("url"))
		}
		var forwardedHeaders map[string]string
		if err := json.Unmarshal([]byte(proxyURL.Query().Get("headers")), &forwardedHeaders); err != nil {
			t.Fatalf("decode proxy headers: %v", err)
		}
		if got := forwardedHeaders["Referer"]; got != "https://megaplay.buzz/" {
			t.Errorf("forwarded Referer = %q, want MegaPlay referer", got)
		}
		if got := forwardedHeaders["User-Agent"]; got != defaultAnimeSubtitleUserAgent {
			t.Errorf("forwarded User-Agent = %q, want the subtitle fetch user-agent", got)
		}
		if got := forwardedHeaders["Accept"]; got != defaultAnimeSubtitleAccept {
			t.Errorf("forwarded Accept = %q, want VTT-compatible Accept", got)
		}
	}
}

func TestGetAnimeSubtitlesReturnsFastProviderWithoutWaitingForSlowProvider(t *testing.T) {
	requests := make(chan string, 2)
	slowProviderCanceled := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/meta/tracks", func(w http.ResponseWriter, r *http.Request) {
		provider := r.URL.Query().Get("contentProvider")
		requests <- provider
		if provider == "megaplay" {
			<-r.Context().Done()
			close(slowProviderCanceled)
			return
		}
		_ = json.NewEncoder(w).Encode(animeSDKTracks{
			Subtitles: []animeSDKSubtitle{
				{URL: testServerURL(r, "/anikoto.vtt"), Label: "Arabic", Language: "ar", Format: "vtt"},
			},
		})
	})
	mux.HandleFunc("/anikoto.vtt", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nمرحبا\n"))
	})
	sdkServer := httptest.NewServer(mux)
	defer sdkServer.Close()
	t.Setenv(animeSDKBaseURLEnv, sdkServer.URL)

	handler := &Handlers{httpClient: sdkServer.Client(), log: zerolog.Nop()}
	router := chi.NewRouter()
	router.Get("/api/v1/anime/{id}/subtitles", handler.GetAnimeSubtitles)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/anime/21/subtitles?episode=3", nil)
	ctx, cancel := context.WithTimeout(request.Context(), 3*time.Second)
	defer cancel()
	request = request.WithContext(ctx)

	done := make(chan struct{})
	go func() {
		router.ServeHTTP(recorder, request)
		close(done)
	}()

	seenProviders := make(map[string]bool)
	for range 2 {
		select {
		case provider := <-requests:
			seenProviders[provider] = true
		case <-time.After(time.Second):
			t.Fatal("both providers were not queried concurrently")
		}
	}
	if !seenProviders["megaplay"] || !seenProviders["anikoto"] {
		t.Fatalf("queried providers = %v", seenProviders)
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handler waited for the slow provider after receiving valid tracks")
	}
	select {
	case <-slowProviderCanceled:
	case <-time.After(time.Second):
		t.Fatal("slow provider request was not canceled after a valid result")
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Subtitles []readyAnimeSubtitle `json:"subtitles"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.Subtitles) != 1 || response.Subtitles[0].Provider != "anikoto" {
		t.Fatalf("unexpected fast-provider result: %+v", response.Subtitles)
	}
}

func TestSafeSubtitleHeadersAddsDefaultsWithoutReplacingSDKHeaders(t *testing.T) {
	headers := safeSubtitleHeaders(map[string]string{
		"Referer":    "https://megaplay.buzz/",
		"User-Agent": "provider-agent",
		"Cookie":     "must-not-be-forwarded",
	})
	if headers["Referer"] != "https://megaplay.buzz/" {
		t.Errorf("Referer = %q, want provider Referer", headers["Referer"])
	}
	if headers["User-Agent"] != "provider-agent" {
		t.Errorf("User-Agent = %q, want provider User-Agent", headers["User-Agent"])
	}
	if headers["Accept"] != defaultAnimeSubtitleAccept {
		t.Errorf("Accept = %q, want default VTT-compatible Accept", headers["Accept"])
	}
	if _, ok := headers["Cookie"]; ok {
		t.Error("unsafe Cookie header was forwarded")
	}

	defaults := safeSubtitleHeaders(map[string]string{"Referer": "https://megaplay.buzz/"})
	if defaults["User-Agent"] != defaultAnimeSubtitleUserAgent {
		t.Errorf("default User-Agent = %q, want %q", defaults["User-Agent"], defaultAnimeSubtitleUserAgent)
	}
}

func TestGetAnimeSubtitlesForwardsAnikotoHeaders(t *testing.T) {
	mux := http.NewServeMux()
	providersQueried := make(chan string, 2)
	mux.HandleFunc("/meta/tracks", func(w http.ResponseWriter, r *http.Request) {
		provider := r.URL.Query().Get("contentProvider")
		providersQueried <- provider
		if provider != "anikoto" {
			http.Error(w, "provider unavailable", http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(animeSDKTracks{
			Headers: map[string]string{
				"Referer":    "https://megaplay.buzz/",
				"User-Agent": "anikoto-provider-agent",
			},
			Subtitles: []animeSDKSubtitle{
				{URL: testServerURL(r, "/anikoto.vtt"), Label: "Arabic", Language: "ar", Format: "vtt"},
			},
		})
	})
	mux.HandleFunc("/anikoto.vtt", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Referer"); got != "https://megaplay.buzz/" {
			t.Errorf("Anikoto fetch Referer = %q", got)
		}
		if got := r.Header.Get("User-Agent"); got != "anikoto-provider-agent" {
			t.Errorf("Anikoto fetch User-Agent = %q", got)
		}
		if got := r.Header.Get("Accept"); got != defaultAnimeSubtitleAccept {
			t.Errorf("Anikoto fetch Accept = %q", got)
		}
		_, _ = w.Write([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nمرحبا\n"))
	})
	sdkServer := httptest.NewServer(mux)
	defer sdkServer.Close()
	t.Setenv(animeSDKBaseURLEnv, sdkServer.URL)

	handler := &Handlers{httpClient: sdkServer.Client(), log: zerolog.Nop()}
	router := chi.NewRouter()
	router.Get("/api/v1/anime/{id}/subtitles", handler.GetAnimeSubtitles)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/anime/21/subtitles?episode=3&excludeProvider=megaplay", nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if provider := <-providersQueried; provider != "anikoto" {
		t.Fatalf("fallback requested %q, want anikoto", provider)
	}
	select {
	case provider := <-providersQueried:
		t.Fatalf("fallback unexpectedly queried %q", provider)
	default:
	}
	var response struct {
		Subtitles []readyAnimeSubtitle `json:"subtitles"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.Subtitles) != 1 || response.Subtitles[0].Provider != "anikoto" {
		t.Fatalf("unexpected Anikoto subtitles: %+v", response.Subtitles)
	}
	proxyURL, err := url.Parse(response.Subtitles[0].URL)
	if err != nil {
		t.Fatal(err)
	}
	var forwardedHeaders map[string]string
	if err := json.Unmarshal([]byte(proxyURL.Query().Get("headers")), &forwardedHeaders); err != nil {
		t.Fatalf("decode forwarded headers: %v", err)
	}
	if forwardedHeaders["User-Agent"] != "anikoto-provider-agent" ||
		forwardedHeaders["Referer"] != "https://megaplay.buzz/" {
		t.Fatalf("Anikoto headers were not preserved: %+v", forwardedHeaders)
	}
}

func TestGetAnimeSubtitlesFallsBackToSubDLForArabicAfterExistingSources(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/meta/tracks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(animeSDKTracks{
			Subtitles: []animeSDKSubtitle{
				{URL: testServerURL(r, "/english.vtt"), Label: "English", Language: "en", Format: "vtt"},
			},
		})
	})
	mux.HandleFunc("/english.vtt", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHello\n"))
	})
	mux.HandleFunc("/meta/subtitles", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()

		// Wyzie is queried separately; it returns no tracks in this SubDL test.
		if query.Get("subtitleProvider") == "wyzie" {
			_ = json.NewEncoder(w).Encode(animeSDKTracks{})
			return
		}

		if query.Get("provider") != "anilist" ||
			query.Get("id") != "anilist:21" ||
			query.Get("episode") != "3" ||
			query.Get("season") != "2" ||
			query.Get("subtitleProvider") != "subdl" {
			t.Errorf("unexpected SubDL lookup query: %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(animeSDKTracks{
			Subtitles: []animeSDKSubtitle{
				{
					URL:      testServerURL(r, "/subdl.srt"),
					Label:    "Arabic release",
					Language: "ar",
					Format:   "srt",
				},
			},
		})
	})
	mux.HandleFunc("/subdl.srt", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Range"); got != "bytes=0-65535" {
			t.Errorf("SubDL verification Range = %q", got)
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:02,000\nمرحبا\n"))
	})
	sdkServer := httptest.NewServer(mux)
	defer sdkServer.Close()
	t.Setenv(animeSDKBaseURLEnv, sdkServer.URL)

	handler := &Handlers{httpClient: sdkServer.Client(), log: zerolog.Nop()}
	router := chi.NewRouter()
	router.Get("/api/v1/anime/{id}/subtitles", handler.GetAnimeSubtitles)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(
		http.MethodGet,
		"/api/v1/anime/21/subtitles?episode=3&season=2",
		nil,
	))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Subtitles []readyAnimeSubtitle `json:"subtitles"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.Subtitles) != 2 {
		t.Fatalf("got %d subtitles; want existing English plus SubDL Arabic: %+v", len(response.Subtitles), response.Subtitles)
	}
	if response.Subtitles[0].Provider != "subdl" || response.Subtitles[0].Language != "ar" {
		t.Fatalf("SubDL Arabic track was not prioritized: %+v", response.Subtitles)
	}
	if response.Subtitles[1].Language != "en" {
		t.Fatalf("existing provider track was not preserved: %+v", response.Subtitles)
	}
	proxyURL, err := url.Parse(response.Subtitles[0].URL)
	if err != nil || proxyURL.Path != "/api/v1/proxy" {
		t.Fatalf("SubDL track is not routed through Backend proxy: %q", response.Subtitles[0].URL)
	}
	if got := proxyURL.Query().Get("url"); !strings.HasSuffix(got, "/subdl.srt") {
		t.Fatalf("SubDL proxy target = %q", got)
	}
}

func TestNormalizeAnimeSubtitleLanguageArabicAliases(t *testing.T) {
	for _, value := range []string{"Arabic", "arabic", "العربية", "ar", "ara"} {
		if got := normalizeAnimeSubtitleLanguage(value, ""); got != "ar" {
			t.Errorf("normalizeAnimeSubtitleLanguage(%q) = %q, want ar", value, got)
		}
	}
}

func TestGetAnimeSubtitlesRequiresAnimeSDKConfiguration(t *testing.T) {
	t.Setenv(animeSDKBaseURLEnv, "")
	handler := &Handlers{log: zerolog.Nop()}
	router := chi.NewRouter()
	router.Get("/api/v1/anime/{id}/subtitles", handler.GetAnimeSubtitles)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/anime/21/subtitles?episode=3", nil))

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
	}
}

func testServerURL(r *http.Request, path string) string {
	return "http://" + r.Host + path
}

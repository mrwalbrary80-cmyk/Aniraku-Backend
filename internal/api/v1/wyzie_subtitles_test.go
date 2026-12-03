package v1

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog"
)

func TestWyzieSubtitleFallbackValidatesCachesAndServesPrivatelyThroughBackendProxy(t *testing.T) {
	mux := http.NewServeMux()
	var sdkServer *httptest.Server
	var downloadsMu sync.Mutex
	downloads := make(map[string]int)
	invalidID := strings.Repeat("a", 48)
	validID := strings.Repeat("b", 48)
	englishID := strings.Repeat("c", 48)
	countDownloads := func(id string) int {
		downloadsMu.Lock()
		defer downloadsMu.Unlock()
		return downloads[id]
	}
	mux.HandleFunc("/meta/tracks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(animeSDKTracks{})
	})
	mux.HandleFunc("/meta/subtitle-file", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("provider") != "wyzie" {
			http.Error(w, "unexpected provider", http.StatusBadRequest)
			return
		}
		id := r.URL.Query().Get("id")
		downloadsMu.Lock()
		downloads[id]++
		downloadsMu.Unlock()
		if id == invalidID {
			_, _ = w.Write([]byte("1\n00:00:02,000 --> 00:00:01,000\nترجمة غير صالحة\n"))
			return
		}
		if id == englishID {
			_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:02,000\nEnglish subtitle\n"))
			return
		}
		if id != validID {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:02,000\nترجمة عربية\n"))
	})
	mux.HandleFunc("/meta/subtitles", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("subtitleProvider") == "subdl" {
			_ = json.NewEncoder(w).Encode(animeSDKTracks{})
			return
		}
		if query.Get("provider") != "anilist" ||
			query.Get("id") != "anilist:21" ||
			query.Get("episode") != "3" ||
			query.Get("season") != "2" ||
			query.Get("subtitleProvider") != "wyzie" ||
			query.Get("language") != "ar" {
			t.Errorf("unexpected Wyzie lookup query: %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(animeSDKTracks{
			Subtitles: []animeSDKSubtitle{
				{
					URL:      sdkServer.URL + "/meta/subtitle-file?provider=wyzie&id=" + englishID,
					Label:    "English release",
					Language: "en",
					Format:   "srt",
				},
				{
					URL:      sdkServer.URL + "/meta/subtitle-file?provider=wyzie&id=" + invalidID,
					Label:    "Invalid release",
					Language: "ar",
					Format:   "srt",
				},
				{
					URL:      sdkServer.URL + "/meta/subtitle-file?provider=wyzie&id=" + validID,
					Label:    "Arabic release",
					Language: "ar",
					Format:   "srt",
				},
			},
		})
	})
	sdkServer = httptest.NewServer(mux)
	defer sdkServer.Close()
	t.Setenv(animeSDKBaseURLEnv, sdkServer.URL)

	handler := &Handlers{
		httpClient:     sdkServer.Client(),
		downloadClient: sdkServer.Client(),
		log:            zerolog.Nop(),
	}
	router := chi.NewRouter()
	router.Get("/api/v1/anime/{id}/subtitles", handler.GetAnimeSubtitles)
	router.Get("/api/v1/proxy", handler.Proxy)

	request := httptest.NewRequest(http.MethodGet, "https://nivora.example/api/v1/anime/21/subtitles?episode=3&season=2", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("subtitle status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Subtitles []readyAnimeSubtitle `json:"subtitles"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode subtitles: %v", err)
	}
	if len(response.Subtitles) != 1 || response.Subtitles[0].Provider != "wyzie" {
		t.Fatalf("unexpected Wyzie fallback result: %+v", response.Subtitles)
	}
	subtitleURL, err := url.Parse(response.Subtitles[0].URL)
	if err != nil {
		t.Fatal(err)
	}
	cacheID := subtitleURL.Query().Get("subtitle")
	if subtitleURL.Path != "/api/v1/proxy" || cacheID == "" ||
		strings.Contains(response.Subtitles[0].URL, "server-only-key") ||
		strings.Contains(response.Subtitles[0].URL, "sub.wyzie.io") {
		t.Fatalf("Wyzie URL exposed upstream credentials instead of a backend cache link: %q", response.Subtitles[0].URL)
	}
	if got := countDownloads(invalidID); got != 1 {
		t.Fatalf("invalid result download count = %d, want 1", got)
	}
	if got := countDownloads(validID); got != 1 {
		t.Fatalf("valid result download count = %d, want 1", got)
	}
	if got := countDownloads(englishID); got != 0 {
		t.Fatalf("English result download count = %d, want it to remain unused when Arabic is valid", got)
	}

	proxyRequest := httptest.NewRequest(
		http.MethodGet,
		"/api/v1/proxy?subtitle="+url.QueryEscape(cacheID),
		nil,
	)
	proxyRecorder := httptest.NewRecorder()
	router.ServeHTTP(proxyRecorder, proxyRequest)
	if proxyRecorder.Code != http.StatusOK ||
		!strings.Contains(proxyRecorder.Body.String(), "ترجمة عربية") {
		t.Fatalf("cached proxy response = %d, %q", proxyRecorder.Code, proxyRecorder.Body.String())
	}

	secondRecorder := httptest.NewRecorder()
	router.ServeHTTP(secondRecorder, httptest.NewRequest(
		http.MethodGet,
		"https://nivora.example/api/v1/anime/21/subtitles?episode=3&season=2",
		nil,
	))
	if secondRecorder.Code != http.StatusOK {
		t.Fatalf("second subtitle status = %d, body = %s", secondRecorder.Code, secondRecorder.Body.String())
	}
	if got := countDownloads(invalidID); got != 1 {
		t.Fatalf("rejected file was downloaded %d times, want one cached rejection", got)
	}
	if got := countDownloads(validID); got != 1 {
		t.Fatalf("valid file was downloaded %d times, want one cached download", got)
	}
}

func TestWyzieEnglishFallbackWhenArabicFileIsInvalid(t *testing.T) {
	mux := http.NewServeMux()
	var sdkServer *httptest.Server
	invalidArabicID := strings.Repeat("d", 48)
	englishID := strings.Repeat("e", 48)
	mux.HandleFunc("/meta/tracks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(animeSDKTracks{})
	})
	mux.HandleFunc("/meta/subtitle-file", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("id") {
		case invalidArabicID:
			_, _ = w.Write([]byte("1\n00:00:02,000 --> 00:00:01,000\nترجمة غير صالحة\n"))
		case englishID:
			_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:02,000\nEnglish subtitle\n"))
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/meta/subtitles", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("subtitleProvider") == "subdl" {
			_ = json.NewEncoder(w).Encode(animeSDKTracks{})
			return
		}
		if query.Get("provider") != "anilist" ||
			query.Get("id") != "anilist:21" ||
			query.Get("episode") != "3" ||
			query.Get("season") != "2" ||
			query.Get("subtitleProvider") != "wyzie" ||
			query.Get("language") != "ar" {
			t.Errorf("unexpected Wyzie lookup query: %s", query.Encode())
		}
		_ = json.NewEncoder(w).Encode(animeSDKTracks{
			Subtitles: []animeSDKSubtitle{
				{
					URL:      sdkServer.URL + "/meta/subtitle-file?provider=wyzie&id=" + invalidArabicID,
					Label:    "Invalid Arabic release",
					Language: "ar",
					Format:   "srt",
				},
				{
					URL:      sdkServer.URL + "/meta/subtitle-file?provider=wyzie&id=" + englishID,
					Label:    "English release",
					Language: "en",
					Format:   "srt",
				},
			},
		})
	})
	sdkServer = httptest.NewServer(mux)
	defer sdkServer.Close()
	t.Setenv(animeSDKBaseURLEnv, sdkServer.URL)

	handler := &Handlers{
		httpClient:     sdkServer.Client(),
		downloadClient: sdkServer.Client(),
		log:            zerolog.Nop(),
	}
	router := chi.NewRouter()
	router.Get("/api/v1/anime/{id}/subtitles", handler.GetAnimeSubtitles)
	router.Get("/api/v1/proxy", handler.Proxy)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(
		http.MethodGet,
		"https://nivora.example/api/v1/anime/21/subtitles?episode=3&season=2",
		nil,
	))
	if recorder.Code != http.StatusOK {
		t.Fatalf("subtitle status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Subtitles []readyAnimeSubtitle `json:"subtitles"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode subtitles: %v", err)
	}
	if len(response.Subtitles) != 1 ||
		response.Subtitles[0].Provider != "wyzie" ||
		response.Subtitles[0].Language != "en" {
		t.Fatalf("unexpected English fallback result: %+v", response.Subtitles)
	}
	subtitleURL, err := url.Parse(response.Subtitles[0].URL)
	if err != nil {
		t.Fatal(err)
	}
	proxyRecorder := httptest.NewRecorder()
	router.ServeHTTP(proxyRecorder, httptest.NewRequest(
		http.MethodGet,
		"/api/v1/proxy?subtitle="+url.QueryEscape(subtitleURL.Query().Get("subtitle")),
		nil,
	))
	if proxyRecorder.Code != http.StatusOK ||
		!strings.Contains(proxyRecorder.Body.String(), "English subtitle") {
		t.Fatalf("English proxy response = %d, %q", proxyRecorder.Code, proxyRecorder.Body.String())
	}
}

func TestValidWyzieSubtitleRejectsBadCueTimes(t *testing.T) {
	validSRT := []byte("1\n00:00:01,000 --> 00:00:02,000\nمرحبا\n")
	invalidSRT := []byte("1\n00:00:03,000 --> 00:00:02,000\nمرحبا\n")
	if !validWyzieSubtitle(validSRT, "srt") {
		t.Fatal("valid SRT cues were rejected")
	}
	if validWyzieSubtitle(invalidSRT, "srt") {
		t.Fatal("SRT with end time before start time was accepted")
	}
	if validWyzieSubtitle([]byte("no cues"), "vtt") {
		t.Fatal("VTT without a header and timing cues was accepted")
	}
}

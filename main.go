package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const merakiBaseURL = "https://api.meraki.com/api/v1"

type Config struct {
	MerakiAPIKey       string
	MerakiNetworkID    string
	MerakiSplashURL    string
	SSIDNumber         *int  // optional; if set, only consider that SSID entry
	CacheTTL           time.Duration
	HTTPTimeout        time.Duration
	ClientLookback     time.Duration // for fallback list
	MaxFallbackClients int
}

func mustEnv(key string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		log.Fatalf("missing required env var: %s", key)
	}
	return v
}

func getOptionalIntEnv(key string) *int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Fatalf("invalid int for %s: %v", key, err)
	}
	return &n
}

func getDurationEnv(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		log.Fatalf("invalid duration for %s: %v (examples: 8s, 500ms, 2m)", key, err)
	}
	return d
}

func getIntEnv(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Fatalf("invalid int for %s: %v", key, err)
	}
	return n
}

func loadConfig() Config {
	return Config{
		MerakiAPIKey:       mustEnv("MERAKI_API_KEY"),
		MerakiNetworkID:    mustEnv("MERAKI_NETWORK_ID"),
		MerakiSplashURL:    mustEnv("MERAKI_SPLASH_URL"),
		SSIDNumber:         getOptionalIntEnv("MERAKI_SSID_NUMBER"),
		CacheTTL:           getDurationEnv("CACHE_TTL", 8*time.Second),
		HTTPTimeout:        getDurationEnv("HTTP_TIMEOUT", 5*time.Second),
		ClientLookback:     getDurationEnv("FALLBACK_LOOKBACK", 15*time.Minute),
		MaxFallbackClients: getIntEnv("FALLBACK_MAX_CLIENTS", 1000),
	}
}

// RFC 8908-ish response. Minimal fields for your use case.
type CapportResponse struct {
	Captive         bool   `json:"captive"`
	UserPortalURL   string `json:"user-portal-url,omitempty"`
	SecondsRemaining *int   `json:"seconds-remaining,omitempty"`
}

// Meraki API models (only fields we need)
type MerakiClient struct {
	ID  string `json:"id"`
	MAC string `json:"mac"`
	IP  string `json:"ip"`
}

type SplashAuthEntry struct {
	SSIDNumber   *int    `json:"ssidNumber,omitempty"`
	IsAuthorized bool    `json:"isAuthorized"`
	AuthorizedAt string  `json:"authorizedAt,omitempty"`
	ExpiresAt    string  `json:"expiresAt,omitempty"`
}

// Simple TTL cache keyed by client IP
type cacheItem struct {
	Expires time.Time
	Value   CapportResponse
}

type TTLCache struct {
	mu    sync.Mutex
	items map[string]cacheItem
	ttl   time.Duration
}

func NewTTLCache(ttl time.Duration) *TTLCache {
	return &TTLCache{items: make(map[string]cacheItem), ttl: ttl}
}

func (c *TTLCache) Get(key string) (CapportResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.items[key]
	if !ok {
		return CapportResponse{}, false
	}
	if time.Now().After(it.Expires) {
		delete(c.items, key)
		return CapportResponse{}, false
	}
	return it.Value, true
}

func (c *TTLCache) Set(key string, val CapportResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items[key] = cacheItem{Expires: time.Now().Add(c.ttl), Value: val}
}

type MerakiAPI struct {
	cfg    Config
	client *http.Client
}

func NewMerakiAPI(cfg Config) *MerakiAPI {
	return &MerakiAPI{
		cfg: cfg,
		client: &http.Client{
			Timeout: cfg.HTTPTimeout,
		},
	}
}

func (m *MerakiAPI) doJSON(ctx context.Context, method, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Cisco-Meraki-API-Key", m.cfg.MerakiAPIKey)
	req.Header.Set("Accept", "application/json")

	res, err := m.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("meraki api error: %s (%d)", res.Status, res.StatusCode)
	}

	dec := json.NewDecoder(res.Body)
	dec.DisallowUnknownFields() // catches surprising schema changes in fields we model
	if err := dec.Decode(out); err != nil {
		// If Meraki adds fields, this could trip; remove DisallowUnknownFields if needed.
		return err
	}
	return nil
}

// Preferred: Get Network Client by identifier (works with IP when Track-by-IP is used) :contentReference[oaicite:4]{index=4}
func (m *MerakiAPI) GetNetworkClient(ctx context.Context, identifier string) (*MerakiClient, error) {
	url := fmt.Sprintf("%s/networks/%s/clients/%s", merakiBaseURL, m.cfg.MerakiNetworkID, identifier)
	var c MerakiClient
	if err := m.doJSON(ctx, http.MethodGet, url, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// Fallback: List recent clients in the network and match by IP (heavier) :contentReference[oaicite:5]{index=5}
func (m *MerakiAPI) FindClientByIPFallback(ctx context.Context, ip string) (*MerakiClient, error) {
	// timespan is seconds
	ts := int(m.cfg.ClientLookback.Seconds())
	url := fmt.Sprintf("%s/networks/%s/clients?timespan=%d&perPage=%d",
		merakiBaseURL, m.cfg.MerakiNetworkID, ts, m.cfg.MaxFallbackClients)

	var clients []MerakiClient
	if err := m.doJSON(ctx, http.MethodGet, url, &clients); err != nil {
		return nil, err
	}
	for _, c := range clients {
		if c.IP == ip {
			return &c, nil
		}
	}
	return nil, errors.New("client not found in fallback list")
}

// Splash authorization status :contentReference[oaicite:6]{index=6}
func (m *MerakiAPI) GetSplashAuthorizationStatus(ctx context.Context, clientIdentifier string) ([]SplashAuthEntry, error) {
	url := fmt.Sprintf("%s/networks/%s/clients/%s/splashAuthorizationStatus",
		merakiBaseURL, m.cfg.MerakiNetworkID, clientIdentifier)

	var entries []SplashAuthEntry
	// Some environments might return an object; docs show an array.
	if err := m.doJSON(ctx, http.MethodGet, url, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func parseSecondsRemaining(expiresAt string) *int {
	if strings.TrimSpace(expiresAt) == "" {
		return nil
	}
	// Meraki typically uses RFC3339 timestamps.
	t, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil {
		return nil
	}
	sec := int(time.Until(t).Seconds())
	if sec < 0 {
		sec = 0
	}
	return &sec
}

func pickAuthorized(entries []SplashAuthEntry, ssid *int) (authorized bool, secondsRemaining *int) {
	if len(entries) == 0 {
		return false, nil
	}
	if ssid != nil {
		for _, e := range entries {
			if e.SSIDNumber != nil && *e.SSIDNumber == *ssid {
				if e.IsAuthorized {
					return true, parseSecondsRemaining(e.ExpiresAt)
				}
				return false, nil
			}
		}
		// SSID filter was requested but no matching entry found => treat as not authorized.
		return false, nil
	}

	// If no SSID filter: treat as authorized if any entry isAuthorized.
	for _, e := range entries {
		if e.IsAuthorized {
			return true, parseSecondsRemaining(e.ExpiresAt)
		}
	}
	return false, nil
}

func getClientIPFromRequest(r *http.Request) (string, error) {
	// Cloud Run / LBs set X-Forwarded-For. First IP is original client.
	xff := r.Header.Get("X-Forwarded-For")
	if xff != "" {
		ip := strings.TrimSpace(strings.Split(xff, ",")[0])
		if parsed := net.ParseIP(ip); parsed != nil {
			return ip, nil
		}
	}

	// Fallback: RemoteAddr (might be proxy IP)
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return "", err
	}
	if parsed := net.ParseIP(host); parsed == nil {
		return "", fmt.Errorf("invalid ip: %s", host)
	}
	return host, nil
}

func writeCapportJSON(w http.ResponseWriter, resp CapportResponse) {
	// RFC 8908: return JSON status, avoid caching. :contentReference[oaicite:7]{index=7}
	w.Header().Set("Content-Type", "application/captive+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func main() {
	cfg := loadConfig()
	cache := NewTTLCache(cfg.CacheTTL)
	meraki := NewMerakiAPI(cfg)

	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	mux.HandleFunc("/capport", func(w http.ResponseWriter, r *http.Request) {
		// Always return 200 with a JSON payload; CAPPORT clients expect a status payload.
		ctx := r.Context()

		clientIP, err := getClientIPFromRequest(r)
		if err != nil {
			log.Printf("capport: could not determine client ip: %v", err)
			writeCapportJSON(w, CapportResponse{
				Captive:       true,
				UserPortalURL: cfg.MerakiSplashURL,
			})
			return
		}

		if v, ok := cache.Get(clientIP); ok {
			writeCapportJSON(w, v)
			return
		}

		// 1) Preferred: try direct Get Network Client by identifier=IP (Track-by-IP networks support this) :contentReference[oaicite:8]{index=8}
		client, err := meraki.GetNetworkClient(ctx, clientIP)
		if err != nil || client == nil || (client.ID == "" && client.MAC == "") {
			// 2) Fallback: list clients and match IP (heavier) :contentReference[oaicite:9]{index=9}
			client, err = meraki.FindClientByIPFallback(ctx, clientIP)
			if err != nil {
				log.Printf("capport: client not found for ip %s: %v", clientIP, err)
				resp := CapportResponse{Captive: true, UserPortalURL: cfg.MerakiSplashURL}
				cache.Set(clientIP, resp)
				writeCapportJSON(w, resp)
				return
			}
		}

		identifier := client.ID
		if identifier == "" {
			identifier = client.MAC
		}
		if identifier == "" {
			log.Printf("capport: missing client identifier for ip %s", clientIP)
			resp := CapportResponse{Captive: true, UserPortalURL: cfg.MerakiSplashURL}
			cache.Set(clientIP, resp)
			writeCapportJSON(w, resp)
			return
		}

		// 3) Query splash auth status :contentReference[oaicite:10]{index=10}
		entries, err := meraki.GetSplashAuthorizationStatus(ctx, identifier)
		if err != nil {
			log.Printf("capport: splashAuthorizationStatus error for ip %s id %s: %v", clientIP, identifier, err)
			// Fail "captive" so users can still reach login.
			resp := CapportResponse{Captive: true, UserPortalURL: cfg.MerakiSplashURL}
			cache.Set(clientIP, resp)
			writeCapportJSON(w, resp)
			return
		}

		authorized, secondsRemaining := pickAuthorized(entries, cfg.SSIDNumber)

		var resp CapportResponse
		if authorized {
			resp = CapportResponse{Captive: false, SecondsRemaining: secondsRemaining}
		} else {
			resp = CapportResponse{Captive: true, UserPortalURL: cfg.MerakiSplashURL}
		}

		cache.Set(clientIP, resp)
		writeCapportJSON(w, resp)
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      mux,
		ReadTimeout:  3 * time.Second,
		WriteTimeout: 3 * time.Second,
		IdleTimeout:  30 * time.Second,
	}

	log.Printf("capport shim listening on :%s", port)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
}

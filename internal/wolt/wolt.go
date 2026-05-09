// Package wolt fetches Wolt's public consumer-api discovery feed and persists
// snapshots into the local SQLite store.
//
// The Wolt consumer API exposes three useful unauthenticated endpoints:
//   - GET /v1/cities                            — global directory (975 cities)
//   - GET /v1/pages/restaurants?lat=X&lon=Y     — full city venue feed (~3.8MB BG)
//   - GET /v1/pages/front?lat=X&lon=Y           — curated front page
//
// We use the `restaurants` page as the snapshot source: one HTTP GET produces
// every venue in a city with the metadata we need (name, address, image,
// rating, delivery price, delivery estimate, distance, badges, category).
package wolt

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/acapl/wolt-pp-cli/internal/store"
)

// BaseURL is the Wolt consumer API host. Both consumer-api.wolt.com and
// restaurant-api.wolt.com mirror these paths interchangeably; we use the
// consumer-facing host by convention.
const BaseURL = "https://consumer-api.wolt.com"

// CitiesPath returns the global Wolt city directory.
const CitiesPath = "/v1/cities"

// RestaurantsPath returns the full discovery feed for a city by lat/lon.
const RestaurantsPath = "/v1/pages/restaurants"

// City is one row in the global directory.
type City struct {
	Slug             string  `json:"slug"`
	Name             string  `json:"name"`
	CountryCodeAlpha2 string `json:"country_code_alpha2"`
	CountryCodeAlpha3 string `json:"country_code_alpha3"`
	Lat              float64 `json:"lat"`
	Lon              float64 `json:"lon"`
	HasFrontpage     bool    `json:"has_frontpage"`
}

// Venue is one venue extracted from a /v1/pages/restaurants response. Only
// the fields we actually use are kept — the upstream payload has dozens
// more (telemetry, blurhashes, theming) we discard at parse time.
type Venue struct {
	ID                  string  `json:"id"`
	Slug                string  `json:"slug"`
	Title               string  `json:"title"`
	Address             string  `json:"address"`
	ImageURL            string  `json:"image_url,omitempty"`
	BrandImageURL       string  `json:"brand_image_url,omitempty"`
	Rating              float64 `json:"rating"`
	RatingCount         int     `json:"rating_count,omitempty"`
	DeliveryPriceCents  int     `json:"delivery_price_cents"`
	DeliveryEstimateMin int     `json:"delivery_estimate_min"`
	PreparationEstMin   int     `json:"preparation_estimate_min"`
	DistanceMeters      int     `json:"distance_meters"`
	OnlineStatus        string  `json:"online_status,omitempty"`
	Online              bool    `json:"online"`
	Badges              []string `json:"badges,omitempty"`
	PriceRange          string  `json:"price_range,omitempty"`
	Categories          []string `json:"categories,omitempty"`
}

// Category is a per-city cuisine category extracted from the same response.
type Category struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Slug  string `json:"slug"`
}

// Snapshot is the full per-city scrape result.
type Snapshot struct {
	City       string     `json:"city"`
	CityName   string     `json:"city_name"`
	Country    string     `json:"country"`
	SyncedAt   time.Time  `json:"synced_at"`
	ExpiresIn  int        `json:"expires_in_seconds,omitempty"`
	Venues     []Venue    `json:"venues"`
	Categories []Category `json:"categories"`
}

// FetchCities fetches the global city directory and decodes it.
func FetchCities(ctx context.Context, client *http.Client) ([]City, error) {
	body, err := getJSON(ctx, client, BaseURL+CitiesPath, nil)
	if err != nil {
		return nil, fmt.Errorf("fetch cities: %w", err)
	}
	var resp struct {
		Results []City `json:"results"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("decode cities: %w", err)
	}
	return resp.Results, nil
}

// FetchRestaurants fetches the discovery feed for one city by lat/lon and
// decodes the response into a Snapshot.
func FetchRestaurants(ctx context.Context, client *http.Client, lat, lon float64, syncedAt time.Time) (*Snapshot, error) {
	q := map[string]string{
		"lat": strconv.FormatFloat(lat, 'f', -1, 64),
		"lon": strconv.FormatFloat(lon, 'f', -1, 64),
	}
	body, err := getJSON(ctx, client, BaseURL+RestaurantsPath, q)
	if err != nil {
		return nil, fmt.Errorf("fetch restaurants: %w", err)
	}
	return ParseRestaurants(body, syncedAt)
}

// ParseRestaurants extracts a Snapshot from a /v1/pages/restaurants response.
//
// The response is a Wolt "page" with a top-level `city`, `city_data`, and a
// list of `sections`. We scan every section's items for entries that look
// like venues (template starts with "venue") and category cards (template
// "square-title-bottom" inside the Categories section).
func ParseRestaurants(body []byte, syncedAt time.Time) (*Snapshot, error) {
	if len(body) == 0 {
		return nil, fmt.Errorf("empty response body")
	}
	var page struct {
		City      string `json:"city"`
		CityData  struct {
			Name             string `json:"name"`
			Slug             string `json:"slug"`
			CountryCodeAlpha2 string `json:"country_code_alpha2"`
			CountryCodeAlpha3 string `json:"country_code_alpha3"`
		} `json:"city_data"`
		ExpiresIn int `json:"expires_in_seconds"`
		Sections []struct {
			Title string          `json:"title"`
			ID    string          `json:"id"`
			Items []json.RawMessage `json:"items"`
		} `json:"sections"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, fmt.Errorf("decode page: %w", err)
	}

	snap := &Snapshot{
		City:      page.CityData.Slug,
		CityName:  page.CityData.Name,
		Country:   page.CityData.CountryCodeAlpha2,
		SyncedAt:  syncedAt,
		ExpiresIn: page.ExpiresIn,
		Venues:     make([]Venue, 0),
		Categories: make([]Category, 0),
	}
	if snap.City == "" {
		snap.City = page.City
	}

	for _, sec := range page.Sections {
		for _, raw := range sec.Items {
			// Peek at the template to dispatch.
			var probe struct {
				Template string `json:"template"`
				Title    string `json:"title"`
				TrackID  string `json:"track_id"`
				Link     struct {
					Target string `json:"target"`
					Type   string `json:"type"`
				} `json:"link"`
			}
			if err := json.Unmarshal(raw, &probe); err != nil {
				continue
			}
			switch {
			case strings.HasPrefix(probe.Template, "venue"):
				if v, ok := parseVenue(raw); ok {
					snap.Venues = append(snap.Venues, v)
				}
			case probe.Template == "square-title-bottom" && strings.HasPrefix(probe.Link.Target, "category-"):
				cat := Category{
					ID:    probe.Link.Target,
					Title: probe.Title,
					Slug:  strings.TrimPrefix(strings.SplitN(probe.Link.Target, ":", 2)[0], "category-"),
				}
				snap.Categories = append(snap.Categories, cat)
			}
		}
	}

	if len(snap.Venues) == 0 {
		return nil, fmt.Errorf("no venues found in response (page format may have changed)")
	}
	return snap, nil
}

// parseVenue extracts the Venue fields from one item's raw JSON.
func parseVenue(raw json.RawMessage) (Venue, bool) {
	var item struct {
		Template string `json:"template"`
		Title    string `json:"title"`
		TrackID  string `json:"track_id"`
		Image    struct {
			URL string `json:"url"`
		} `json:"image"`
		Link struct {
			Target string `json:"target"`
		} `json:"link"`
		Sorting struct {
			Sortables []struct {
				ID    string  `json:"id"`
				Value float64 `json:"value"`
			} `json:"sortables"`
		} `json:"sorting"`
		Filtering struct {
			Filters []struct {
				ID     string   `json:"id"`
				Values []string `json:"values"`
			} `json:"filters"`
		} `json:"filtering"`
		Venue struct {
			Address    string `json:"address"`
			BrandImage struct {
				URL string `json:"url"`
			} `json:"brand_image"`
			Badges []struct {
				Variant string `json:"variant"`
				Title   string `json:"title"`
			} `json:"badges"`
			RatingObj struct {
				Score float64 `json:"score"`
				Count int     `json:"rating"`
			} `json:"rating"`
			// `venue.online` is a top-level boolean in the live response;
			// `online_status` (nested object) is only present in some test
			// fixtures. Accept either. `delivers` independently indicates
			// whether delivery (vs takeaway-only) is currently offered.
			Online   bool `json:"online"`
			Delivers bool `json:"delivers"`
			OnlineStatus struct {
				IsOnline bool   `json:"is_online"`
				HumanStr string `json:"human_string"`
			} `json:"online_status"`
		} `json:"venue"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return Venue{}, false
	}

	online := item.Venue.Online || item.Venue.OnlineStatus.IsOnline
	v := Venue{
		ID:            item.Link.Target,
		Slug:          strings.TrimPrefix(item.TrackID, "venue-"),
		Title:         item.Title,
		Address:       item.Venue.Address,
		ImageURL:      item.Image.URL,
		BrandImageURL: item.Venue.BrandImage.URL,
		OnlineStatus:  item.Venue.OnlineStatus.HumanStr,
		Online:        online,
		RatingCount:   item.Venue.RatingObj.Count,
	}

	for _, s := range item.Sorting.Sortables {
		switch s.ID {
		case "rating":
			v.Rating = s.Value
		case "delivery-price":
			v.DeliveryPriceCents = int(s.Value)
		case "delivery-estimate":
			v.DeliveryEstimateMin = int(s.Value)
		case "preparation-estimate":
			v.PreparationEstMin = int(s.Value)
		case "distance":
			v.DistanceMeters = int(s.Value)
		}
	}

	for _, f := range item.Filtering.Filters {
		switch f.ID {
		case "primary":
			v.Categories = append([]string(nil), f.Values...)
		case "price-range":
			if len(f.Values) > 0 {
				v.PriceRange = f.Values[0]
			}
		case "wolt-plus":
			if len(f.Values) > 0 {
				v.Badges = append(v.Badges, "wolt-plus")
			}
		}
	}
	for _, b := range item.Venue.Badges {
		if b.Variant != "" {
			v.Badges = append(v.Badges, b.Variant)
		}
	}

	if v.ID == "" || v.Title == "" {
		return Venue{}, false
	}
	return v, true
}

// EnsureSchema creates the wolt-specific tables (cities, venues, categories,
// availability snapshots, FTS index, tracked favorites). Idempotent.
func EnsureSchema(ctx context.Context, db *sql.DB) error {
	stmts := []string{
		// Global city directory; updated whenever `cities sync` runs (rare).
		`CREATE TABLE IF NOT EXISTS w_cities (
			slug TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			country_alpha2 TEXT NOT NULL DEFAULT '',
			country_alpha3 TEXT NOT NULL DEFAULT '',
			lat REAL NOT NULL DEFAULT 0,
			lon REAL NOT NULL DEFAULT 0,
			has_frontpage INTEGER NOT NULL DEFAULT 0,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_w_cities_country ON w_cities(country_alpha2)`,

		// Venue catalog: one row per venue ID, refreshed on every sync.
		`CREATE TABLE IF NOT EXISTS w_venues (
			id TEXT PRIMARY KEY,
			slug TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL,
			title_fold TEXT NOT NULL DEFAULT '',
			address TEXT NOT NULL DEFAULT '',
			image_url TEXT NOT NULL DEFAULT '',
			brand_image_url TEXT NOT NULL DEFAULT '',
			price_range TEXT NOT NULL DEFAULT '',
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_w_venues_slug ON w_venues(slug)`,
		`CREATE INDEX IF NOT EXISTS idx_w_venues_fold ON w_venues(title_fold)`,

		// Categories per city (e.g., Belgrade has 24).
		`CREATE TABLE IF NOT EXISTS w_categories (
			city_slug TEXT NOT NULL,
			category_slug TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (city_slug, category_slug)
		)`,

		// Per-(snapshot, city, venue) row with the dynamic fields.
		`CREATE TABLE IF NOT EXISTS w_availability (
			snapshot_at DATETIME NOT NULL,
			city_slug TEXT NOT NULL,
			venue_id TEXT NOT NULL,
			online INTEGER NOT NULL DEFAULT 0,
			online_status TEXT NOT NULL DEFAULT '',
			rating REAL NOT NULL DEFAULT 0,
			rating_count INTEGER NOT NULL DEFAULT 0,
			delivery_price_cents INTEGER NOT NULL DEFAULT 0,
			delivery_estimate_min INTEGER NOT NULL DEFAULT 0,
			preparation_estimate_min INTEGER NOT NULL DEFAULT 0,
			distance_meters INTEGER NOT NULL DEFAULT 0,
			badges_csv TEXT NOT NULL DEFAULT '',
			categories_csv TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (snapshot_at, city_slug, venue_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_w_avail_city ON w_availability(city_slug, snapshot_at)`,
		`CREATE INDEX IF NOT EXISTS idx_w_avail_venue ON w_availability(venue_id, snapshot_at)`,
		`CREATE INDEX IF NOT EXISTS idx_w_avail_snapshot ON w_availability(snapshot_at)`,

		// Tracked favorites — local-only, never sent to Wolt.
		`CREATE TABLE IF NOT EXISTS w_tracked (
			venue_id TEXT PRIMARY KEY,
			slug TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			added_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,

		// FTS5 over folded venue titles for Latin-fold search.
		`CREATE VIRTUAL TABLE IF NOT EXISTS w_search USING fts5(
			id UNINDEXED,
			title,
			title_fold,
			tokenize='unicode61 remove_diacritics 2'
		)`,
	}
	for _, q := range stmts {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("wolt schema migration failed (%q): %w", firstWords(q, 6), err)
		}
	}
	return nil
}

func firstWords(s string, n int) string {
	fields := strings.Fields(s)
	if len(fields) > n {
		fields = fields[:n]
	}
	return strings.Join(fields, " ")
}

// SaveSnapshot persists one city's snapshot to the local store. Catalog-side
// (w_venues, w_categories) is upserted; w_availability is INSERT-or-IGNORE
// per snapshot_at so calling twice with the same timestamp is a no-op.
func SaveSnapshot(ctx context.Context, st *store.Store, snap *Snapshot) error {
	if err := EnsureSchema(ctx, st.DB()); err != nil {
		return err
	}

	tx, err := st.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, v := range snap.Venues {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO w_venues(id, slug, title, title_fold, address, image_url, brand_image_url, price_range, updated_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(id) DO UPDATE SET
				slug = excluded.slug,
				title = excluded.title,
				title_fold = excluded.title_fold,
				address = excluded.address,
				image_url = excluded.image_url,
				brand_image_url = excluded.brand_image_url,
				price_range = excluded.price_range,
				updated_at = CURRENT_TIMESTAMP
		`, v.ID, v.Slug, v.Title, Fold(v.Title), v.Address, v.ImageURL, v.BrandImageURL, v.PriceRange); err != nil {
			return fmt.Errorf("upsert venue %s: %w", v.ID, err)
		}

		badgesCSV := strings.Join(v.Badges, ",")
		categoriesCSV := strings.Join(v.Categories, ",")
		online := 0
		if v.Online {
			online = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO w_availability(snapshot_at, city_slug, venue_id,
				online, online_status, rating, rating_count,
				delivery_price_cents, delivery_estimate_min, preparation_estimate_min,
				distance_meters, badges_csv, categories_csv)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, snap.SyncedAt, snap.City, v.ID,
			online, v.OnlineStatus, v.Rating, v.RatingCount,
			v.DeliveryPriceCents, v.DeliveryEstimateMin, v.PreparationEstMin,
			v.DistanceMeters, badgesCSV, categoriesCSV); err != nil {
			return fmt.Errorf("insert availability %s/%s: %w", snap.City, v.ID, err)
		}
	}

	for _, c := range snap.Categories {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO w_categories(city_slug, category_slug, title, updated_at)
			VALUES(?, ?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(city_slug, category_slug) DO UPDATE SET
				title = excluded.title,
				updated_at = CURRENT_TIMESTAMP
		`, snap.City, c.Slug, c.Title); err != nil {
			return fmt.Errorf("upsert category %s/%s: %w", snap.City, c.Slug, err)
		}
	}

	// Rebuild the FTS index from the venues table — cheap (a few thousand rows
	// per city max) and ensures fold tokens stay in sync with title updates.
	if _, err := tx.ExecContext(ctx, `DELETE FROM w_search`); err != nil {
		return fmt.Errorf("clearing fts: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO w_search(id, title, title_fold)
		SELECT id, title, title_fold FROM w_venues
	`); err != nil {
		return fmt.Errorf("populating fts: %w", err)
	}

	return tx.Commit()
}

// SaveCities upserts the global city directory.
func SaveCities(ctx context.Context, st *store.Store, cities []City) error {
	if err := EnsureSchema(ctx, st.DB()); err != nil {
		return err
	}
	tx, err := st.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, c := range cities {
		hf := 0
		if c.HasFrontpage {
			hf = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO w_cities(slug, name, country_alpha2, country_alpha3, lat, lon, has_frontpage, updated_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(slug) DO UPDATE SET
				name = excluded.name,
				country_alpha2 = excluded.country_alpha2,
				country_alpha3 = excluded.country_alpha3,
				lat = excluded.lat,
				lon = excluded.lon,
				has_frontpage = excluded.has_frontpage,
				updated_at = CURRENT_TIMESTAMP
		`, c.Slug, c.Name, c.CountryCodeAlpha2, c.CountryCodeAlpha3, c.Lat, c.Lon, hf); err != nil {
			return fmt.Errorf("upsert city %s: %w", c.Slug, err)
		}
	}
	return tx.Commit()
}

// CityCoords returns lat/lon for a city slug from the local store. Returns
// (0, 0, sql.ErrNoRows) if the city is unknown — caller can fall back to
// a sane default like Belgrade or prompt for explicit lat/lon.
func CityCoords(ctx context.Context, st *store.Store, slug string) (float64, float64, error) {
	row := st.DB().QueryRowContext(ctx, `
		SELECT lat, lon FROM w_cities WHERE slug = ?
	`, slug)
	var lat, lon float64
	if err := row.Scan(&lat, &lon); err != nil {
		return 0, 0, err
	}
	return lat, lon, nil
}

// getJSON does an authenticated-or-not GET and returns the body, capping at 8 MiB.
func getJSON(ctx context.Context, client *http.Client, url string, q map[string]string) ([]byte, error) {
	if Limiter != nil {
		Limiter.Wait()
	}

	if len(q) > 0 {
		var pairs []string
		for k, v := range q {
			pairs = append(pairs, k+"="+v)
		}
		url = url + "?" + strings.Join(pairs, "&")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "wolt-pp-cli/0.1 (+https://github.com/acapl/wolt-pp-cli)")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Language", "en,sr;q=0.5")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		if Limiter != nil {
			Limiter.OnRateLimit()
		}
		retry := resp.Header.Get("Retry-After")
		if retry != "" {
			return nil, fmt.Errorf("HTTP 429 rate limited (retry after %s)", retry)
		}
		return nil, fmt.Errorf("HTTP 429 rate limited")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if Limiter != nil {
		Limiter.OnSuccess()
	}

	const maxBody = 8 << 20 // 8 MiB cap
	body := make([]byte, 0, 256<<10)
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			body = append(body, buf[:n]...)
			if len(body) > maxBody {
				return nil, fmt.Errorf("response exceeded %d bytes", maxBody)
			}
		}
		if err != nil {
			break
		}
	}
	return body, nil
}

// Limiter is the optional rate limiter wired in by sync.go from --rate-limit.
// Methods on AdaptiveLimiter no-op safely on nil receiver.
var Limiter interface {
	Wait()
	OnSuccess()
	OnRateLimit()
}

// Fold normalizes a Latin-extended title to ASCII-folded lowercase.
//
// Mapping covers Serbian Latin (č, ć, š, ž, đ) — Wolt's Belgrade venue titles
// use these (Burger Bar, Polet, Šljiva, etc.). Pan-European diacritics
// (à, é, ñ, ø) also fold via NFD-style stripping for non-Serbian markets.
// Cyrillic, Greek, Hebrew, and CJK scripts pass through unchanged; FTS5's
// unicode61 tokenizer with `remove_diacritics 2` handles those at index time.
func Fold(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case 'č', 'Č', 'ć', 'Ć':
			b.WriteByte('c')
		case 'š', 'Š':
			b.WriteByte('s')
		case 'ž', 'Ž':
			b.WriteByte('z')
		case 'đ', 'Đ':
			b.WriteString("dj")
		case 'á', 'à', 'â', 'ä', 'ã', 'å', 'Á', 'À', 'Â', 'Ä', 'Ã', 'Å':
			b.WriteByte('a')
		case 'é', 'è', 'ê', 'ë', 'É', 'È', 'Ê', 'Ë':
			b.WriteByte('e')
		case 'í', 'ì', 'î', 'ï', 'Í', 'Ì', 'Î', 'Ï':
			b.WriteByte('i')
		case 'ó', 'ò', 'ô', 'ö', 'õ', 'ø', 'Ó', 'Ò', 'Ô', 'Ö', 'Õ', 'Ø':
			b.WriteByte('o')
		case 'ú', 'ù', 'û', 'ü', 'Ú', 'Ù', 'Û', 'Ü':
			b.WriteByte('u')
		case 'ý', 'ÿ', 'Ý':
			b.WriteByte('y')
		case 'ñ', 'Ñ':
			b.WriteByte('n')
		default:
			if r < 128 {
				if r >= 'A' && r <= 'Z' {
					r += 32
				}
				b.WriteRune(r)
			} else {
				if r >= 'A' && r <= 'Z' {
					b.WriteRune(r + 32)
				} else {
					b.WriteRune(r)
				}
			}
		}
	}
	return b.String()
}

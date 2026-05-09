// Hand-authored: replaces the generated sync. The Wolt CLI syncs by city via
// one HTTP GET to /v1/pages/restaurants?lat=X&lon=Y and persists the parsed
// snapshot. Multiple cities are fetched serially with the rate limiter on.

package cli

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/acapl/wolt-pp-cli/internal/cliutil"
	"github.com/acapl/wolt-pp-cli/internal/store"
	"github.com/acapl/wolt-pp-cli/internal/wolt"
	"github.com/spf13/cobra"
)

// Belgrade default coords; used when --lat/--lon are omitted and the city
// is unknown to the local cities table.
const defaultBelgradeLat = 44.81
const defaultBelgradeLon = 20.46

func newSyncCmd(flags *rootFlags) *cobra.Command {
	var dbPath, cityFlag string
	var lat, lon float64
	var watchInterval time.Duration
	var includeCities bool

	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync a Wolt city: fetch the discovery feed and persist a venue snapshot",
		Long: `Fetch Wolt's public discovery feed for a city and persist a snapshot of
every venue. One HTTP GET to /v1/pages/restaurants?lat=X&lon=Y returns the
full city venue list (1818 venues for Belgrade) which the CLI then writes to
local SQLite for offline querying.

Provide --city <slug> to look up coordinates from the global cities table
(run 'cities sync' once to populate it), or pass --lat/--lon directly.

Use --watch to repeatedly sync on an interval (default rate-limit is 1
req/s by community convention).`,
		Example: `  wolt-pp-cli sync --city belgrade
  wolt-pp-cli sync --lat 44.81 --lon 20.46
  wolt-pp-cli sync --city belgrade --watch 6h`,
		Annotations: map[string]string{"mcp:read-only": "false"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if dbPath == "" {
				dbPath = defaultDBPath("wolt-pp-cli")
			}
			if flags.dryRun {
				return printJSONFiltered(cmd.OutOrStdout(), map[string]any{
					"would_fetch": wolt.BaseURL + wolt.RestaurantsPath,
					"city":        cityFlag,
					"lat":         lat,
					"lon":         lon,
					"db":          dbPath,
					"dry_run":     true,
				}, flags)
			}

			wolt.Limiter = cliutil.NewAdaptiveLimiter(flags.rateLimit)

			runOnce := func(ctx context.Context) (map[string]any, error) {
				return doSync(ctx, dbPath, cityFlag, lat, lon, includeCities)
			}

			if watchInterval == 0 {
				ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
				defer cancel()
				result, err := runOnce(ctx)
				if err != nil {
					return err
				}
				return printJSONFiltered(cmd.OutOrStdout(), result, flags)
			}

			for {
				ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
				result, err := runOnce(ctx)
				cancel()
				if err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "sync error: %v\n", err)
				} else {
					if perr := printJSONFiltered(cmd.OutOrStdout(), result, flags); perr != nil {
						return perr
					}
				}
				select {
				case <-cmd.Context().Done():
					return cmd.Context().Err()
				case <-time.After(watchInterval):
				}
			}
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path (default: ~/.local/share/wolt-pp-cli/data.db)")
	cmd.Flags().StringVar(&cityFlag, "city", "", "City slug (e.g., belgrade, helsinki) — looks up lat/lon from local cities table")
	cmd.Flags().Float64Var(&lat, "lat", 0, "Latitude in decimal degrees (overrides --city)")
	cmd.Flags().Float64Var(&lon, "lon", 0, "Longitude in decimal degrees (overrides --city)")
	cmd.Flags().DurationVar(&watchInterval, "watch", 0, "Repeatedly sync on this interval (e.g., 6h, 1h); 0 disables")
	cmd.Flags().BoolVar(&includeCities, "with-cities", false, "Also refresh the global cities directory (~975 cities)")
	return cmd
}

func doSync(ctx context.Context, dbPath, cityFlag string, lat, lon float64, includeCities bool) (map[string]any, error) {
	httpClient := &http.Client{Timeout: 30 * time.Second}

	st, err := store.OpenWithContext(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}
	defer st.Close()
	if err := wolt.EnsureSchema(ctx, st.DB()); err != nil {
		return nil, err
	}

	if includeCities {
		cities, err := wolt.FetchCities(ctx, httpClient)
		if err != nil {
			return nil, err
		}
		if err := wolt.SaveCities(ctx, st, cities); err != nil {
			return nil, err
		}
	}

	// Resolve coordinates: explicit > cities table > Belgrade default.
	if lat == 0 && lon == 0 {
		if cityFlag != "" {
			cl, cn, err := wolt.CityCoords(ctx, st, strings.ToLower(cityFlag))
			if err == nil && (cl != 0 || cn != 0) {
				lat, lon = cl, cn
			}
		}
		if lat == 0 && lon == 0 {
			lat, lon = defaultBelgradeLat, defaultBelgradeLon
			if cityFlag == "" {
				cityFlag = "belgrade"
			}
		}
	}

	syncedAt := time.Now().UTC()
	t0 := time.Now()
	snap, err := wolt.FetchRestaurants(ctx, httpClient, lat, lon, syncedAt)
	if err != nil {
		return nil, err
	}
	fetchMS := time.Since(t0).Milliseconds()

	if cityFlag != "" && snap.City == "" {
		snap.City = cityFlag
	}

	if err := wolt.SaveSnapshot(ctx, st, snap); err != nil {
		return nil, err
	}

	online := 0
	for _, v := range snap.Venues {
		if v.Online {
			online++
		}
	}

	return map[string]any{
		"event":             "sync_complete",
		"snapshot_at":       syncedAt.Format(time.RFC3339),
		"city":              snap.City,
		"city_name":         snap.CityName,
		"country":           snap.Country,
		"lat":               lat,
		"lon":               lon,
		"venues_total":      len(snap.Venues),
		"venues_online":     online,
		"categories":        len(snap.Categories),
		"fetch_ms":          fetchMS,
		"expires_in_seconds": snap.ExpiresIn,
		"db":                dbPath,
	}, nil
}

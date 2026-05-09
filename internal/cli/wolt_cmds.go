// Hand-authored Wolt CLI commands. Reads the local SQLite snapshot store
// populated by `sync` and the global cities table populated by `cities sync`.
//
// All commands are read-only against external Wolt APIs (track add/remove
// mutates the local tracked-favorites table only — no external write surface).

package cli

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/acapl/wolt-pp-cli/internal/store"
	"github.com/acapl/wolt-pp-cli/internal/wolt"
	"github.com/spf13/cobra"
)

// ---- shared helpers ----

func openLocal(ctx context.Context, dbPath string) (*store.Store, error) {
	if dbPath == "" {
		dbPath = defaultDBPath("wolt-pp-cli")
	}
	st, err := store.OpenWithContext(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("opening local store at %s: %w", dbPath, err)
	}
	if err := wolt.EnsureSchema(ctx, st.DB()); err != nil {
		_ = st.Close()
		return nil, err
	}
	return st, nil
}

func latestSnapshotAt(ctx context.Context, db *sql.DB, citySlug string) (time.Time, error) {
	q := `SELECT MAX(snapshot_at) FROM w_availability`
	var args []any
	if citySlug != "" {
		q += " WHERE city_slug = ?"
		args = append(args, citySlug)
	}
	var s sql.NullString
	if err := db.QueryRowContext(ctx, q, args...).Scan(&s); err != nil {
		return time.Time{}, err
	}
	if !s.Valid || s.String == "" {
		return time.Time{}, nil
	}
	return parseSnapshotTime(s.String)
}

func parseSnapshotTime(s string) (time.Time, error) {
	formats := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05.999999 -0700 MST",
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	for _, f := range formats {
		if t, err := time.Parse(f, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized timestamp %q", s)
}

func formatTime(s string) string {
	if t, err := parseSnapshotTime(s); err == nil {
		return t.Format(time.RFC3339)
	}
	return s
}

func requireSnapshot(ts time.Time) error {
	if ts.IsZero() {
		return fmt.Errorf("no snapshot found in local database; run 'wolt-pp-cli sync --city <slug>' first")
	}
	return nil
}

func sanitizeQuery(s string) string {
	s = strings.TrimSpace(s)
	for {
		if len(s) >= 2 && (s[0] == '\'' && s[len(s)-1] == '\'' || s[0] == '"' && s[len(s)-1] == '"') {
			s = s[1 : len(s)-1]
			continue
		}
		break
	}
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\'', '"', '(', ')', ':', '*', '^':
			continue
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

func resolveCitySlug(ctx context.Context, st *store.Store, raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return ""
	}
	// Already a known slug?
	var n string
	if err := st.DB().QueryRowContext(ctx, `SELECT slug FROM w_cities WHERE slug = ? LIMIT 1`, raw).Scan(&n); err == nil {
		return n
	}
	return raw
}

// ---- venueRow: a unified row shape for ls/now/where outputs ----

type venueRow struct {
	VenueID             string  `json:"venue_id"`
	Slug                string  `json:"slug"`
	Title               string  `json:"title"`
	Address             string  `json:"address,omitempty"`
	City                string  `json:"city"`
	Online              bool    `json:"online"`
	OnlineStatus        string  `json:"online_status,omitempty"`
	Rating              float64 `json:"rating"`
	DeliveryEstimateMin int     `json:"delivery_estimate_min"`
	DeliveryPriceCents  int     `json:"delivery_price_cents"`
	DistanceMeters      int     `json:"distance_meters"`
	PriceRange          string  `json:"price_range,omitempty"`
	Categories          []string `json:"categories,omitempty"`
	Badges              []string `json:"badges,omitempty"`
	SnapshotAt          string  `json:"snapshot_at"`
}

func scanVenueRow(rows *sql.Rows) (venueRow, error) {
	var r venueRow
	var badges, cats, ts string
	var online int
	if err := rows.Scan(&r.VenueID, &r.Slug, &r.Title, &r.Address, &r.City,
		&online, &r.OnlineStatus, &r.Rating,
		&r.DeliveryEstimateMin, &r.DeliveryPriceCents, &r.DistanceMeters,
		&r.PriceRange, &badges, &cats, &ts); err != nil {
		return r, err
	}
	r.Online = online != 0
	if badges != "" {
		r.Badges = strings.Split(badges, ",")
	}
	if cats != "" {
		r.Categories = strings.Split(cats, ",")
	}
	r.SnapshotAt = formatTime(ts)
	return r, nil
}

const venueSelectClause = `
	v.id, v.slug, v.title, v.address, a.city_slug,
	a.online, a.online_status, a.rating,
	a.delivery_estimate_min, a.delivery_price_cents, a.distance_meters,
	v.price_range, a.badges_csv, a.categories_csv, a.snapshot_at
`

// ---- now / ls ----

func newNowCmd(flags *rootFlags) *cobra.Command {
	return buildListCmd(flags, "now",
		"Live filter+sort fusion: --max-delivery, --min-rating, --category, --badge, --max-distance",
		`The headline transcendence command. Single-shot listing of every venue in a
city that meets your delivery-time, rating, category, and price-range
thresholds, sorted by speed by default. Combines what the Wolt web/app
forces you to do across multiple taps + sort menus.`)
}

func newLsCmd(flags *rootFlags) *cobra.Command {
	return buildListCmd(flags, "ls",
		"List venues with filter+sort (alias of 'now' that also accepts --query)",
		`List venues from the latest snapshot. Equivalent to 'now' but with --query
for substring filter against venue titles.`)
}

func buildListCmd(flags *rootFlags, name, short, long string) *cobra.Command {
	var dbPath, citySlug, category, query, sortBy, badge string
	var maxDelivery, maxDistance, minDelivery, limit int
	var minRating float64
	var openOnly bool

	cmd := &cobra.Command{
		Use:     name,
		Short:   short,
		Long:    long,
		Example: fmt.Sprintf("  wolt-pp-cli %s --city belgrade --max-delivery 25 --min-rating 9.0 --category pizza --json\n  wolt-pp-cli %s --city belgrade --sort rating --limit 5", name, name),
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if dryRunOK(flags) {
				return nil
			}
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()

			citySlug = resolveCitySlug(ctx, st, citySlug)
			snapAt, err := latestSnapshotAt(ctx, st.DB(), citySlug)
			if err != nil {
				return err
			}
			if err := requireSnapshot(snapAt); err != nil {
				return err
			}

			q := `SELECT ` + venueSelectClause + `
				FROM w_availability a
				JOIN w_venues v ON v.id = a.venue_id
				WHERE a.snapshot_at = ?`
			argsList := []any{snapAt}
			if citySlug != "" {
				q += ` AND a.city_slug = ?`
				argsList = append(argsList, citySlug)
			}
			if openOnly {
				q += ` AND a.online = 1`
			}
			if maxDelivery > 0 {
				q += ` AND a.delivery_estimate_min <= ? AND a.delivery_estimate_min > 0`
				argsList = append(argsList, maxDelivery)
			}
			if minDelivery > 0 {
				q += ` AND a.delivery_estimate_min >= ?`
				argsList = append(argsList, minDelivery)
			}
			if minRating > 0 {
				q += ` AND a.rating >= ?`
				argsList = append(argsList, minRating)
			}
			if maxDistance > 0 {
				q += ` AND a.distance_meters <= ? AND a.distance_meters > 0`
				argsList = append(argsList, maxDistance)
			}
			if category != "" {
				q += ` AND lower(a.categories_csv) LIKE ?`
				argsList = append(argsList, "%"+strings.ToLower(category)+"%")
			}
			if badge != "" {
				q += ` AND lower(a.badges_csv) LIKE ?`
				argsList = append(argsList, "%"+strings.ToLower(badge)+"%")
			}
			if query != "" {
				q += ` AND (v.title_fold LIKE ? OR lower(v.title) LIKE ?)`
				ql := "%" + strings.ToLower(sanitizeQuery(query)) + "%"
				qf := "%" + wolt.Fold(sanitizeQuery(query)) + "%"
				argsList = append(argsList, qf, ql)
			}

			orderClause := " ORDER BY a.delivery_estimate_min ASC"
			switch sortBy {
			case "rating":
				orderClause = " ORDER BY a.rating DESC, a.delivery_estimate_min ASC"
			case "delivery-price", "price":
				orderClause = " ORDER BY a.delivery_price_cents ASC"
			case "distance":
				orderClause = " ORDER BY a.distance_meters ASC"
			case "preparation":
				orderClause = " ORDER BY a.preparation_estimate_min ASC"
			case "title":
				orderClause = " ORDER BY v.title COLLATE NOCASE ASC"
			}
			q += orderClause

			if limit > 0 {
				q += fmt.Sprintf(" LIMIT %d", limit)
			}

			rows, err := st.DB().QueryContext(ctx, q, argsList...)
			if err != nil {
				return err
			}
			defer rows.Close()

			out := []venueRow{}
			for rows.Next() {
				r, err := scanVenueRow(rows)
				if err != nil {
					return err
				}
				out = append(out, r)
			}
			if len(out) == 0 {
				return fmt.Errorf("no venues match the given filters in the latest snapshot of %q", citySlug)
			}
			return printJSONFiltered(cmd.OutOrStdout(), out, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	cmd.Flags().StringVar(&citySlug, "city", "", "City slug (e.g., belgrade); see 'cities list'")
	cmd.Flags().StringVar(&category, "category", "", "Cuisine filter (e.g., pizza, sushi, burger)")
	cmd.Flags().StringVar(&badge, "badge", "", "Filter by badge (e.g., wolt-plus)")
	cmd.Flags().IntVar(&maxDelivery, "max-delivery", 0, "Maximum delivery estimate in minutes")
	cmd.Flags().IntVar(&minDelivery, "min-delivery", 0, "Minimum delivery estimate in minutes")
	cmd.Flags().Float64Var(&minRating, "min-rating", 0, "Minimum rating (e.g., 9.0)")
	cmd.Flags().IntVar(&maxDistance, "max-distance", 0, "Maximum distance in meters")
	cmd.Flags().StringVar(&sortBy, "sort", "delivery-estimate", "Sort: delivery-estimate (default), rating, delivery-price, distance, preparation, title")
	cmd.Flags().IntVar(&limit, "limit", 0, "Maximum number of results (0 = unlimited)")
	cmd.Flags().BoolVar(&openOnly, "open-now", true, "Only include venues currently online")
	if name == "ls" {
		cmd.Flags().StringVar(&query, "query", "", "Substring filter against venue titles (Latin-fold matched)")
	}
	return cmd
}

// ---- changes ----

func newChangesCmd(flags *rootFlags) *cobra.Command {
	var dbPath, citySlug, since string
	var deltaMin int

	cmd := &cobra.Command{
		Use:   "changes",
		Short: "Daily snapshot diff: new-online, new-offline, delivery-time movers",
		Long: `Show the difference between the most recent snapshot and an earlier one.

--since accepts: 'last' (the prior snapshot, even minutes ago), 'yesterday'
(most recent snapshot at least 8 hours older), or an RFC3339 timestamp.

Requires at least 2 snapshots. Run 'sync' twice to populate.`,
		Example:     "  wolt-pp-cli changes --city belgrade --since yesterday\n  wolt-pp-cli changes --city belgrade --since last --delta-min 5",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if dryRunOK(flags) {
				return nil
			}
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			citySlug = resolveCitySlug(ctx, st, citySlug)

			currentTs, err := latestSnapshotAt(ctx, st.DB(), citySlug)
			if err != nil {
				return err
			}
			if err := requireSnapshot(currentTs); err != nil {
				return err
			}

			priorTs, err := resolvePrior(ctx, st.DB(), citySlug, currentTs, since)
			if err != nil {
				return err
			}

			result := map[string]any{
				"city":         citySlug,
				"to_snapshot":  currentTs.Format(time.RFC3339),
				"appeared":     []any{},
				"disappeared":  []any{},
				"slower":       []any{},
				"faster":       []any{},
			}
			if priorTs.IsZero() {
				result["from_snapshot"] = ""
				result["note"] = "no prior snapshot found; run 'sync' again later to enable diffs"
				return printJSONFiltered(cmd.OutOrStdout(), result, flags)
			}
			result["from_snapshot"] = priorTs.Format(time.RFC3339)

			cur, err := loadVenueState(ctx, st.DB(), currentTs, citySlug)
			if err != nil {
				return err
			}
			prev, err := loadVenueState(ctx, st.DB(), priorTs, citySlug)
			if err != nil {
				return err
			}

			titles, err := loadVenueTitles(ctx, st.DB())
			if err != nil {
				return err
			}

			appeared := []map[string]any{}
			disappeared := []map[string]any{}
			slower := []map[string]any{}
			faster := []map[string]any{}

			for id, c := range cur {
				p, hadPrior := prev[id]
				if !hadPrior {
					if c.online {
						appeared = append(appeared, map[string]any{
							"venue_id": id, "title": titles[id], "delivery_estimate_min": c.dt,
						})
					}
					continue
				}
				if c.online && !p.online {
					appeared = append(appeared, map[string]any{
						"venue_id": id, "title": titles[id], "delivery_estimate_min": c.dt,
					})
				}
				if !c.online && p.online {
					disappeared = append(disappeared, map[string]any{
						"venue_id": id, "title": titles[id], "previous_delivery_estimate_min": p.dt,
					})
				}
				if c.online && p.online && c.dt > 0 && p.dt > 0 {
					delta := c.dt - p.dt
					if deltaMin > 0 && abs(delta) < deltaMin {
						continue
					}
					if delta > 0 {
						slower = append(slower, map[string]any{
							"venue_id": id, "title": titles[id], "previous": p.dt, "current": c.dt, "delta": delta,
						})
					} else if delta < 0 {
						faster = append(faster, map[string]any{
							"venue_id": id, "title": titles[id], "previous": p.dt, "current": c.dt, "delta": delta,
						})
					}
				}
			}
			for id, p := range prev {
				if _, ok := cur[id]; !ok && p.online {
					disappeared = append(disappeared, map[string]any{
						"venue_id": id, "title": titles[id], "previous_delivery_estimate_min": p.dt,
					})
				}
			}

			result["appeared"] = appeared
			result["disappeared"] = disappeared
			result["slower"] = slower
			result["faster"] = faster
			return printJSONFiltered(cmd.OutOrStdout(), result, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	cmd.Flags().StringVar(&citySlug, "city", "", "City slug")
	cmd.Flags().StringVar(&since, "since", "yesterday", "Compare against: 'last', 'yesterday', or RFC3339")
	cmd.Flags().IntVar(&deltaMin, "delta-min", 0, "Minimum minute change to flag a venue as slower/faster")
	return cmd
}

func resolvePrior(ctx context.Context, db *sql.DB, citySlug string, current time.Time, since string) (time.Time, error) {
	since = strings.ToLower(strings.TrimSpace(since))
	if since == "" {
		since = "yesterday"
	}
	var raw sql.NullString
	q := `SELECT MAX(snapshot_at) FROM w_availability WHERE snapshot_at < ?`
	argsList := []any{current}
	switch since {
	case "last", "previous":
		// no extra cutoff
	case "yesterday":
		argsList[0] = current.Add(-8 * time.Hour)
	default:
		t, err := time.Parse(time.RFC3339, since)
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid --since %q", since)
		}
		q = `SELECT MAX(snapshot_at) FROM w_availability WHERE snapshot_at <= ?`
		argsList = []any{t}
	}
	if citySlug != "" {
		q += " AND city_slug = ?"
		argsList = append(argsList, citySlug)
	}
	if err := db.QueryRowContext(ctx, q, argsList...).Scan(&raw); err != nil {
		return time.Time{}, err
	}
	if !raw.Valid || raw.String == "" {
		return time.Time{}, nil
	}
	return parseSnapshotTime(raw.String)
}

type venueState struct {
	online bool
	dt     int
	rating float64
}

func loadVenueState(ctx context.Context, db *sql.DB, ts time.Time, citySlug string) (map[string]venueState, error) {
	q := `SELECT venue_id, online, delivery_estimate_min, rating FROM w_availability WHERE snapshot_at = ?`
	argsList := []any{ts}
	if citySlug != "" {
		q += " AND city_slug = ?"
		argsList = append(argsList, citySlug)
	}
	rows, err := db.QueryContext(ctx, q, argsList...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]venueState{}
	for rows.Next() {
		var id string
		var online, dt int
		var rating float64
		if err := rows.Scan(&id, &online, &dt, &rating); err != nil {
			return nil, err
		}
		out[id] = venueState{online: online != 0, dt: dt, rating: rating}
	}
	return out, nil
}

func loadVenueTitles(ctx context.Context, db *sql.DB) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, title FROM w_venues`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, t string
		if err := rows.Scan(&id, &t); err != nil {
			return nil, err
		}
		out[id] = t
	}
	return out, nil
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// ---- drift / quietest-time ----

func newDriftCmd(flags *rootFlags) *cobra.Command {
	var dbPath string
	var days int
	cmd := &cobra.Command{
		Use:   "drift [venue]",
		Short: "Per-venue trajectory: median+p90 delivery time, online-rate per day, sparkline",
		Long: `For one venue (matched by title substring against the synced venues),
aggregate the last --days days of availability snapshots and emit median/p90
delivery_estimate, daily online-rate, and an ASCII sparkline.

Empty result on first run is honest: drift requires multiple snapshots.`,
		Example:     "  wolt-pp-cli drift 'Thai Indochine' --days 14 --agent",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return cmd.Help()
			}
			if dryRunOK(flags) {
				return nil
			}
			query := sanitizeQuery(strings.Join(args, " "))
			if query == "" {
				return fmt.Errorf("empty venue query")
			}
			if days < 1 {
				days = 14
			}
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()

			venueID, title, err := resolveVenueByQuery(ctx, st.DB(), query)
			if err != nil {
				return err
			}

			cutoff := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour)
			rows, err := st.DB().QueryContext(ctx, `
				SELECT snapshot_at, online, delivery_estimate_min
				FROM w_availability WHERE venue_id = ? AND snapshot_at >= ?
				ORDER BY snapshot_at ASC
			`, venueID, cutoff)
			if err != nil {
				return err
			}
			defer rows.Close()

			var online, total int
			var dts []int
			perDay := map[string][2]int{} // day -> [online_count, total_count]
			for rows.Next() {
				var ts string
				var on, dt int
				if err := rows.Scan(&ts, &on, &dt); err != nil {
					return err
				}
				total++
				if on != 0 {
					online++
				}
				if dt > 0 && on != 0 {
					dts = append(dts, dt)
				}
				if t, err := parseSnapshotTime(ts); err == nil {
					day := t.Format("2006-01-02")
					arr := perDay[day]
					arr[1]++
					if on != 0 {
						arr[0]++
					}
					perDay[day] = arr
				}
			}

			out := map[string]any{
				"venue_id":           venueID,
				"venue_title":        title,
				"days_window":        days,
				"snapshots_observed": total,
				"online_rate":        nil,
				"median_delivery":    nil,
				"p90_delivery":       nil,
				"sparkline":          "",
				"per_day":            perDay,
			}
			if total == 0 {
				return printJSONFiltered(cmd.OutOrStdout(), out, flags)
			}
			out["online_rate"] = float64(online) / float64(total)
			if len(dts) > 0 {
				sort.Ints(dts)
				out["median_delivery"] = dts[len(dts)/2]
				p90 := dts[int(math.Floor(float64(len(dts)-1)*0.9))]
				out["p90_delivery"] = p90
				out["sparkline"] = sparkline(dts)
			}
			return printJSONFiltered(cmd.OutOrStdout(), out, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	cmd.Flags().IntVar(&days, "days", 14, "Lookback window in days")
	return cmd
}

func sparkline(values []int) string {
	if len(values) == 0 {
		return ""
	}
	chars := []rune("▁▂▃▄▅▆▇█")
	min, max := values[0], values[0]
	for _, v := range values {
		if v < min {
			min = v
		}
		if v > max {
			max = v
		}
	}
	rng := max - min
	if rng == 0 {
		rng = 1
	}
	var b strings.Builder
	for _, v := range values {
		idx := (v - min) * (len(chars) - 1) / rng
		if idx < 0 {
			idx = 0
		}
		if idx >= len(chars) {
			idx = len(chars) - 1
		}
		b.WriteRune(chars[idx])
	}
	return b.String()
}

func resolveVenueByQuery(ctx context.Context, db *sql.DB, q string) (string, string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, title FROM w_venues
		WHERE title_fold LIKE ? OR lower(title) LIKE ?
		ORDER BY length(title) ASC
		LIMIT 5
	`, "%"+wolt.Fold(q)+"%", "%"+strings.ToLower(q)+"%")
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	type hit struct{ id, title string }
	var hits []hit
	for rows.Next() {
		var h hit
		if err := rows.Scan(&h.id, &h.title); err != nil {
			return "", "", err
		}
		hits = append(hits, h)
	}
	if len(hits) == 0 {
		return "", "", fmt.Errorf("no venue matches %q (try 'ls --query' to list candidates)", q)
	}
	return hits[0].id, hits[0].title, nil
}

func newQuietestTimeCmd(flags *rootFlags) *cobra.Command {
	var dbPath string
	var days int
	cmd := &cobra.Command{
		Use:   "quietest-time [venue]",
		Short: "Hour-of-day with historically lowest delivery_estimate for one venue",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return cmd.Help()
			}
			if dryRunOK(flags) {
				return nil
			}
			query := sanitizeQuery(strings.Join(args, " "))
			if query == "" {
				return fmt.Errorf("empty venue query")
			}
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			venueID, title, err := resolveVenueByQuery(ctx, st.DB(), query)
			if err != nil {
				return err
			}
			cutoff := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour)
			rows, err := st.DB().QueryContext(ctx, `
				SELECT snapshot_at, delivery_estimate_min
				FROM w_availability WHERE venue_id = ? AND snapshot_at >= ? AND online = 1 AND delivery_estimate_min > 0
			`, venueID, cutoff)
			if err != nil {
				return err
			}
			defer rows.Close()
			perHour := map[int][]int{}
			for rows.Next() {
				var ts string
				var dt int
				if err := rows.Scan(&ts, &dt); err != nil {
					return err
				}
				if t, err := parseSnapshotTime(ts); err == nil {
					perHour[t.Hour()] = append(perHour[t.Hour()], dt)
				}
			}
			type hourMed struct {
				Hour              int     `json:"hour"`
				Samples           int     `json:"samples"`
				MedianDeliveryMin int     `json:"median_delivery_min"`
			}
			summary := []hourMed{}
			for h := 0; h < 24; h++ {
				vs := perHour[h]
				if len(vs) == 0 {
					continue
				}
				sort.Ints(vs)
				summary = append(summary, hourMed{Hour: h, Samples: len(vs), MedianDeliveryMin: vs[len(vs)/2]})
			}
			sort.Slice(summary, func(i, j int) bool { return summary[i].MedianDeliveryMin < summary[j].MedianDeliveryMin })
			return printJSONFiltered(cmd.OutOrStdout(), map[string]any{
				"venue_id":     venueID,
				"venue_title":  title,
				"days_window":  days,
				"hours_ranked": summary,
			}, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	cmd.Flags().IntVar(&days, "days", 14, "Lookback window in days")
	return cmd
}

// ---- rare ----

func newRareCmd(flags *rootFlags) *cobra.Command {
	var dbPath, citySlug string
	var maxVenues int
	cmd := &cobra.Command{
		Use:   "rare",
		Short: "Cuisines that few venues in the city carry today",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if dryRunOK(flags) {
				return nil
			}
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			citySlug = resolveCitySlug(ctx, st, citySlug)
			snapAt, err := latestSnapshotAt(ctx, st.DB(), citySlug)
			if err != nil {
				return err
			}
			if err := requireSnapshot(snapAt); err != nil {
				return err
			}

			rows, err := st.DB().QueryContext(ctx, `
				SELECT venue_id, categories_csv FROM w_availability
				WHERE snapshot_at = ? AND city_slug = ? AND categories_csv != ''
			`, snapAt, citySlug)
			if err != nil {
				return err
			}
			defer rows.Close()
			catCount := map[string]map[string]bool{} // category -> set of venue_ids
			for rows.Next() {
				var vid, csv string
				if err := rows.Scan(&vid, &csv); err != nil {
					return err
				}
				for _, c := range strings.Split(csv, ",") {
					if c == "" {
						continue
					}
					if catCount[c] == nil {
						catCount[c] = map[string]bool{}
					}
					catCount[c][vid] = true
				}
			}
			type rareRow struct {
				Category   string   `json:"category"`
				VenueCount int      `json:"venue_count"`
				VenueIDs   []string `json:"venue_ids"`
			}
			out := []rareRow{}
			for c, vids := range catCount {
				if len(vids) <= maxVenues {
					ids := make([]string, 0, len(vids))
					for id := range vids {
						ids = append(ids, id)
					}
					sort.Strings(ids)
					out = append(out, rareRow{Category: c, VenueCount: len(vids), VenueIDs: ids})
				}
			}
			sort.Slice(out, func(i, j int) bool { return out[i].VenueCount < out[j].VenueCount })
			if len(out) == 0 {
				return fmt.Errorf("no cuisines with %d or fewer venues in %q today", maxVenues, citySlug)
			}
			return printJSONFiltered(cmd.OutOrStdout(), out, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	cmd.Flags().StringVar(&citySlug, "city", "", "City slug")
	cmd.Flags().IntVar(&maxVenues, "max-venues", 3, "Maximum venues for a cuisine to be considered rare")
	return cmd
}

// ---- presence ----

func newPresenceCmd(flags *rootFlags) *cobra.Command {
	var dbPath, country string
	cmd := &cobra.Command{
		Use:   "presence [name]",
		Short: "Find a venue or chain across every synced city",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return cmd.Help()
			}
			if dryRunOK(flags) {
				return nil
			}
			query := sanitizeQuery(strings.Join(args, " "))
			if query == "" {
				return fmt.Errorf("empty query")
			}
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()

			// Take latest snapshot per city; FTS over folded titles.
			q := `
				SELECT a.city_slug, a.venue_id, v.title, v.address, a.online, a.rating, a.delivery_estimate_min, a.snapshot_at
				FROM w_availability a
				JOIN w_venues v ON v.id = a.venue_id
				LEFT JOIN w_cities c ON c.slug = a.city_slug
				WHERE (v.title_fold LIKE ? OR lower(v.title) LIKE ?)
				  AND a.snapshot_at = (
					SELECT MAX(snapshot_at) FROM w_availability b WHERE b.city_slug = a.city_slug
				)
			`
			argsList := []any{"%" + wolt.Fold(query) + "%", "%" + strings.ToLower(query) + "%"}
			if country != "" {
				q += " AND c.country_alpha2 = ?"
				argsList = append(argsList, strings.ToUpper(country))
			}
			q += " ORDER BY a.city_slug, v.title COLLATE NOCASE"
			rows, err := st.DB().QueryContext(ctx, q, argsList...)
			if err != nil {
				return err
			}
			defer rows.Close()
			type presRow struct {
				City                string  `json:"city"`
				VenueID             string  `json:"venue_id"`
				Title               string  `json:"title"`
				Address             string  `json:"address,omitempty"`
				Online              bool    `json:"online"`
				Rating              float64 `json:"rating"`
				DeliveryEstimateMin int     `json:"delivery_estimate_min"`
				SnapshotAt          string  `json:"snapshot_at"`
			}
			out := []presRow{}
			for rows.Next() {
				var r presRow
				var online int
				var ts string
				if err := rows.Scan(&r.City, &r.VenueID, &r.Title, &r.Address, &online, &r.Rating, &r.DeliveryEstimateMin, &ts); err != nil {
					return err
				}
				r.Online = online != 0
				r.SnapshotAt = formatTime(ts)
				out = append(out, r)
			}
			if len(out) == 0 {
				return fmt.Errorf("no venue matches %q across synced cities (try 'cities list' or sync more cities)", query)
			}
			return printJSONFiltered(cmd.OutOrStdout(), out, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	cmd.Flags().StringVar(&country, "country", "", "ISO alpha-2 country code filter (e.g., RS)")
	return cmd
}

// ---- worth-it ----

func newWorthItCmd(flags *rootFlags) *cobra.Command {
	var dbPath, citySlug string
	var maxDelivery int
	cmd := &cobra.Command{
		Use:   "worth-it",
		Short: "Filter to venues whose live delivery time is within 10% of their 7-day median",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if dryRunOK(flags) {
				return nil
			}
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			citySlug = resolveCitySlug(ctx, st, citySlug)
			snapAt, err := latestSnapshotAt(ctx, st.DB(), citySlug)
			if err != nil {
				return err
			}
			if err := requireSnapshot(snapAt); err != nil {
				return err
			}
			cutoff := time.Now().UTC().Add(-7 * 24 * time.Hour)
			// Pull every venue's current dt + collect 7-day samples per venue
			rows, err := st.DB().QueryContext(ctx, `
				SELECT venue_id, delivery_estimate_min FROM w_availability
				WHERE city_slug = ? AND snapshot_at >= ? AND online = 1 AND delivery_estimate_min > 0
			`, citySlug, cutoff)
			if err != nil {
				return err
			}
			defer rows.Close()
			samples := map[string][]int{}
			for rows.Next() {
				var id string
				var dt int
				if err := rows.Scan(&id, &dt); err != nil {
					return err
				}
				samples[id] = append(samples[id], dt)
			}
			// Latest snapshot for each venue
			cur, err := loadVenueState(ctx, st.DB(), snapAt, citySlug)
			if err != nil {
				return err
			}
			titles, err := loadVenueTitles(ctx, st.DB())
			if err != nil {
				return err
			}
			type worthRow struct {
				VenueID         string  `json:"venue_id"`
				Title           string  `json:"title"`
				CurrentDelivery int     `json:"current_delivery_min"`
				MedianDelivery  int     `json:"median_delivery_min"`
				Samples         int     `json:"samples"`
				Ratio           float64 `json:"ratio_to_median"`
			}
			out := []worthRow{}
			for id, st := range cur {
				if !st.online || st.dt <= 0 {
					continue
				}
				if maxDelivery > 0 && st.dt > maxDelivery {
					continue
				}
				vs := samples[id]
				if len(vs) < 3 {
					continue // need at least 3 samples to call something a baseline
				}
				sort.Ints(vs)
				med := vs[len(vs)/2]
				if med <= 0 {
					continue
				}
				ratio := float64(st.dt) / float64(med)
				if ratio > 1.10 || ratio < 0.90 {
					continue
				}
				out = append(out, worthRow{
					VenueID:         id,
					Title:           titles[id],
					CurrentDelivery: st.dt,
					MedianDelivery:  med,
					Samples:         len(vs),
					Ratio:           ratio,
				})
			}
			sort.Slice(out, func(i, j int) bool { return out[i].CurrentDelivery < out[j].CurrentDelivery })
			if len(out) == 0 {
				return fmt.Errorf("no venues meet the worth-it criteria (need at least 3 historical samples and current within 10%% of median)")
			}
			return printJSONFiltered(cmd.OutOrStdout(), out, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	cmd.Flags().StringVar(&citySlug, "city", "", "City slug (required)")
	cmd.Flags().IntVar(&maxDelivery, "max-delivery", 30, "Maximum delivery estimate (minutes)")
	return cmd
}

// ---- track ----

func newTrackCmd(flags *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "track",
		Short: "Manage tracked favorite venues (add, remove, list, status)",
	}
	cmd.AddCommand(newTrackAddCmd(flags))
	cmd.AddCommand(newTrackRemoveCmd(flags))
	cmd.AddCommand(newTrackListCmd(flags))
	cmd.AddCommand(newTrackStatusCmd(flags))
	return cmd
}

func newTrackAddCmd(flags *rootFlags) *cobra.Command {
	var dbPath string
	cmd := &cobra.Command{
		Use:     "add [venue]",
		Short:   "Add a venue to your tracked favorites (matched by title substring)",
		Annotations: map[string]string{"mcp:read-only": "false"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return cmd.Help()
			}
			if dryRunOK(flags) {
				return nil
			}
			query := sanitizeQuery(strings.Join(args, " "))
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			id, title, err := resolveVenueByQuery(ctx, st.DB(), query)
			if err != nil {
				return err
			}
			if _, err := st.DB().ExecContext(ctx, `
				INSERT INTO w_tracked(venue_id, title, added_at) VALUES(?, ?, CURRENT_TIMESTAMP)
				ON CONFLICT(venue_id) DO UPDATE SET title = excluded.title
			`, id, title); err != nil {
				return err
			}
			return printJSONFiltered(cmd.OutOrStdout(), map[string]any{"event": "track_added", "venue_id": id, "title": title}, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	return cmd
}

func newTrackRemoveCmd(flags *rootFlags) *cobra.Command {
	var dbPath string
	cmd := &cobra.Command{
		Use:     "remove [venue]",
		Short:   "Remove a venue from your tracked favorites",
		Annotations: map[string]string{"mcp:read-only": "false"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return cmd.Help()
			}
			if dryRunOK(flags) {
				return nil
			}
			query := sanitizeQuery(strings.Join(args, " "))
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			id, title, err := resolveVenueByQuery(ctx, st.DB(), query)
			if err != nil {
				return err
			}
			if _, err := st.DB().ExecContext(ctx, `DELETE FROM w_tracked WHERE venue_id = ?`, id); err != nil {
				return err
			}
			return printJSONFiltered(cmd.OutOrStdout(), map[string]any{"event": "track_removed", "venue_id": id, "title": title}, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	return cmd
}

func newTrackListCmd(flags *rootFlags) *cobra.Command {
	var dbPath string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List tracked favorites",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if dryRunOK(flags) {
				return nil
			}
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			rows, err := st.DB().QueryContext(ctx, `SELECT venue_id, title, added_at FROM w_tracked ORDER BY added_at DESC`)
			if err != nil {
				return err
			}
			defer rows.Close()
			type tRow struct {
				VenueID string `json:"venue_id"`
				Title   string `json:"title"`
				AddedAt string `json:"added_at"`
			}
			out := []tRow{}
			for rows.Next() {
				var r tRow
				if err := rows.Scan(&r.VenueID, &r.Title, &r.AddedAt); err != nil {
					return err
				}
				r.AddedAt = formatTime(r.AddedAt)
				out = append(out, r)
			}
			if len(out) == 0 {
				return fmt.Errorf("no tracked venues yet (use 'track add <name>' to add one)")
			}
			return printJSONFiltered(cmd.OutOrStdout(), out, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	return cmd
}

func newTrackStatusCmd(flags *rootFlags) *cobra.Command {
	var dbPath string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show current online status + 7-day median delivery for each tracked venue",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if dryRunOK(flags) {
				return nil
			}
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			cutoff := time.Now().UTC().Add(-7 * 24 * time.Hour)
			rows, err := st.DB().QueryContext(ctx, `
				SELECT t.venue_id, t.title,
				       (SELECT online FROM w_availability a WHERE a.venue_id = t.venue_id ORDER BY snapshot_at DESC LIMIT 1) AS cur_online,
				       (SELECT delivery_estimate_min FROM w_availability a WHERE a.venue_id = t.venue_id ORDER BY snapshot_at DESC LIMIT 1) AS cur_dt
				FROM w_tracked t
			`)
			if err != nil {
				return err
			}
			defer rows.Close()
			type sRow struct {
				VenueID         string  `json:"venue_id"`
				Title           string  `json:"title"`
				Online          bool    `json:"online"`
				CurrentDelivery int     `json:"current_delivery_min,omitempty"`
				MedianDelivery  int     `json:"median_delivery_min,omitempty"`
				Ratio           float64 `json:"ratio_to_median,omitempty"`
			}
			out := []sRow{}
			for rows.Next() {
				var r sRow
				var online sql.NullInt64
				var curDt sql.NullInt64
				if err := rows.Scan(&r.VenueID, &r.Title, &online, &curDt); err != nil {
					return err
				}
				r.Online = online.Valid && online.Int64 != 0
				if curDt.Valid {
					r.CurrentDelivery = int(curDt.Int64)
				}
				// 7-day median
				medRows, err := st.DB().QueryContext(ctx, `
					SELECT delivery_estimate_min FROM w_availability
					WHERE venue_id = ? AND snapshot_at >= ? AND online = 1 AND delivery_estimate_min > 0
				`, r.VenueID, cutoff)
				if err == nil {
					var samples []int
					for medRows.Next() {
						var v int
						if err := medRows.Scan(&v); err == nil {
							samples = append(samples, v)
						}
					}
					medRows.Close()
					if len(samples) > 0 {
						sort.Ints(samples)
						r.MedianDelivery = samples[len(samples)/2]
						if r.MedianDelivery > 0 && r.CurrentDelivery > 0 {
							r.Ratio = float64(r.CurrentDelivery) / float64(r.MedianDelivery)
						}
					}
				}
				out = append(out, r)
			}
			if len(out) == 0 {
				return fmt.Errorf("no tracked venues (use 'track add <name>' first)")
			}
			return printJSONFiltered(cmd.OutOrStdout(), out, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	return cmd
}

// ---- agent brief ----

func newAgentCmd(flags *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Agent-shaped helpers: 'agent brief' for one-shot LLM consumption",
	}
	cmd.AddCommand(newAgentBriefCmd(flags))
	return cmd
}

func newAgentBriefCmd(flags *rootFlags) *cobra.Command {
	var dbPath, citySlug string
	cmd := &cobra.Command{
		Use:   "brief",
		Short: "One JSON object: top-10 by blended score, open count, snapshot age, mix picks",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if dryRunOK(flags) {
				return nil
			}
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			citySlug = resolveCitySlug(ctx, st, citySlug)
			snapAt, err := latestSnapshotAt(ctx, st.DB(), citySlug)
			if err != nil {
				return err
			}
			if err := requireSnapshot(snapAt); err != nil {
				return err
			}
			// Top 10 by blended (rating * 1.0) - (delivery_estimate / 60)
			top, err := st.DB().QueryContext(ctx, `
				SELECT `+venueSelectClause+`
				FROM w_availability a JOIN w_venues v ON v.id = a.venue_id
				WHERE a.snapshot_at = ? AND a.city_slug = ? AND a.online = 1 AND a.delivery_estimate_min > 0
				ORDER BY (a.rating - a.delivery_estimate_min / 60.0) DESC
				LIMIT 10
			`, snapAt, citySlug)
			if err != nil {
				return err
			}
			defer top.Close()
			topPicks := []venueRow{}
			for top.Next() {
				r, err := scanVenueRow(top)
				if err != nil {
					return err
				}
				topPicks = append(topPicks, r)
			}
			// Counts
			var openCount, totalCount int
			st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM w_availability WHERE snapshot_at = ? AND city_slug = ? AND online = 1`, snapAt, citySlug).Scan(&openCount)
			st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM w_availability WHERE snapshot_at = ? AND city_slug = ?`, snapAt, citySlug).Scan(&totalCount)

			ageSec := time.Since(snapAt).Seconds()
			out := map[string]any{
				"city":                  citySlug,
				"snapshot_at":           snapAt.Format(time.RFC3339),
				"snapshot_age_seconds":  int(ageSec),
				"venues_total":          totalCount,
				"venues_online":         openCount,
				"top_picks":             topPicks,
			}
			return printJSONFiltered(cmd.OutOrStdout(), out, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	cmd.Flags().StringVar(&citySlug, "city", "belgrade", "City slug")
	return cmd
}

// ---- cities / categories ----

func newCitiesCmd(flags *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cities",
		Short: "Browse Wolt's global city directory",
	}
	cmd.AddCommand(newCitiesSyncCmd(flags))
	cmd.AddCommand(newCitiesListCmd(flags))
	return cmd
}

func newCitiesSyncCmd(flags *rootFlags) *cobra.Command {
	var dbPath string
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Fetch the global Wolt city directory (~975 cities) and persist locally",
		Annotations: map[string]string{"mcp:read-only": "false"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if dryRunOK(flags) {
				return nil
			}
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			cities, err := wolt.FetchCities(ctx, defaultHTTPClient())
			if err != nil {
				return err
			}
			if err := wolt.SaveCities(ctx, st, cities); err != nil {
				return err
			}
			return printJSONFiltered(cmd.OutOrStdout(), map[string]any{
				"event":         "cities_synced",
				"cities_total":  len(cities),
			}, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	return cmd
}

func newCitiesListCmd(flags *rootFlags) *cobra.Command {
	var dbPath, country string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List Wolt cities (optionally filtered by ISO country code)",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if dryRunOK(flags) {
				return nil
			}
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			q := `SELECT slug, name, country_alpha2, country_alpha3, lat, lon, has_frontpage FROM w_cities`
			argsList := []any{}
			if country != "" {
				q += " WHERE country_alpha2 = ?"
				argsList = append(argsList, strings.ToUpper(country))
			}
			q += " ORDER BY country_alpha2, name COLLATE NOCASE"
			rows, err := st.DB().QueryContext(ctx, q, argsList...)
			if err != nil {
				return err
			}
			defer rows.Close()
			type cRow struct {
				Slug          string  `json:"slug"`
				Name          string  `json:"name"`
				Country2      string  `json:"country_alpha2"`
				Country3      string  `json:"country_alpha3"`
				Lat           float64 `json:"lat"`
				Lon           float64 `json:"lon"`
				HasFrontpage  bool    `json:"has_frontpage"`
			}
			out := []cRow{}
			for rows.Next() {
				var r cRow
				var hf int
				if err := rows.Scan(&r.Slug, &r.Name, &r.Country2, &r.Country3, &r.Lat, &r.Lon, &hf); err != nil {
					return err
				}
				r.HasFrontpage = hf != 0
				out = append(out, r)
			}
			if len(out) == 0 {
				return fmt.Errorf("no cities in local database (run 'cities sync' first)")
			}
			return printJSONFiltered(cmd.OutOrStdout(), out, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	cmd.Flags().StringVar(&country, "country", "", "ISO alpha-2 country code filter (e.g., RS)")
	return cmd
}

func newCategoriesCmd(flags *rootFlags) *cobra.Command {
	var dbPath, citySlug string
	cmd := &cobra.Command{
		Use:   "categories",
		Short: "List cuisine categories for a city (Belgrade has 24)",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if dryRunOK(flags) {
				return nil
			}
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			citySlug = resolveCitySlug(ctx, st, citySlug)
			rows, err := st.DB().QueryContext(ctx, `
				SELECT category_slug, title FROM w_categories WHERE city_slug = ? ORDER BY title COLLATE NOCASE
			`, citySlug)
			if err != nil {
				return err
			}
			defer rows.Close()
			type cRow struct {
				Slug  string `json:"slug"`
				Title string `json:"title"`
			}
			out := []cRow{}
			for rows.Next() {
				var r cRow
				if err := rows.Scan(&r.Slug, &r.Title); err != nil {
					return err
				}
				out = append(out, r)
			}
			if len(out) == 0 {
				return fmt.Errorf("no categories for %q (run 'sync --city %s' first)", citySlug, citySlug)
			}
			return printJSONFiltered(cmd.OutOrStdout(), out, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	cmd.Flags().StringVar(&citySlug, "city", "belgrade", "City slug")
	return cmd
}

// ---- search / pick / venues show ----

func newWoltSearchCmd(flags *rootFlags) *cobra.Command {
	var dbPath string
	var limit int
	cmd := &cobra.Command{
		Use:   "search [term]",
		Short: "FTS5 search across synced venues with Latin-fold",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return cmd.Help()
			}
			if dryRunOK(flags) {
				return nil
			}
			term := sanitizeQuery(strings.Join(args, " "))
			if term == "" {
				return fmt.Errorf("empty search term")
			}
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			fold := wolt.Fold(term)
			parts := strings.Fields(fold)
			ftsParts := make([]string, 0, len(parts))
			for _, p := range parts {
				ftsParts = append(ftsParts, p+"*")
			}
			ftsQ := "title_fold:" + strings.Join(ftsParts, " ")
			var catalogSize int
			if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM w_venues`).Scan(&catalogSize); err == nil && catalogSize == 0 {
				return fmt.Errorf("cannot search for %q: catalog is empty; run 'sync --city <slug>' first", term)
			}
			rows, err := st.DB().QueryContext(ctx, `
				SELECT id, title FROM w_search WHERE w_search MATCH ? ORDER BY rank LIMIT ?
			`, ftsQ, limit)
			if err != nil {
				return fmt.Errorf("FTS query: %w", err)
			}
			defer rows.Close()
			type hit struct {
				VenueID string `json:"venue_id"`
				Title   string `json:"title"`
			}
			out := []hit{}
			for rows.Next() {
				var h hit
				if err := rows.Scan(&h.VenueID, &h.Title); err != nil {
					return err
				}
				out = append(out, h)
			}
			if len(out) == 0 {
				return fmt.Errorf("no venue matches %q", term)
			}
			return printJSONFiltered(cmd.OutOrStdout(), out, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	cmd.Flags().IntVar(&limit, "limit", 25, "Maximum number of results")
	return cmd
}

func newPickCmd(flags *rootFlags) *cobra.Command {
	var dbPath, citySlug, technique string
	cmd := &cobra.Command{
		Use:   "pick",
		Short: "Random venue suggester — --technique mix/rating/delivery_time/random",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if dryRunOK(flags) {
				return nil
			}
			ctx := cmd.Context()
			st, err := openLocal(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			citySlug = resolveCitySlug(ctx, st, citySlug)
			snapAt, err := latestSnapshotAt(ctx, st.DB(), citySlug)
			if err != nil {
				return err
			}
			if err := requireSnapshot(snapAt); err != nil {
				return err
			}
			order := "ORDER BY (a.rating - a.delivery_estimate_min / 60.0) DESC"
			switch technique {
			case "rating":
				order = "ORDER BY a.rating DESC"
			case "delivery_time", "delivery-time":
				order = "ORDER BY a.delivery_estimate_min ASC"
			case "random":
				order = "ORDER BY RANDOM()"
			}
			rows, err := st.DB().QueryContext(ctx, `
				SELECT `+venueSelectClause+`
				FROM w_availability a JOIN w_venues v ON v.id = a.venue_id
				WHERE a.snapshot_at = ? AND a.city_slug = ? AND a.online = 1 AND a.delivery_estimate_min > 0
				`+order+` LIMIT 5
			`, snapAt, citySlug)
			if err != nil {
				return err
			}
			defer rows.Close()
			out := []venueRow{}
			for rows.Next() {
				r, err := scanVenueRow(rows)
				if err != nil {
					return err
				}
				out = append(out, r)
			}
			if len(out) == 0 {
				return fmt.Errorf("no online venues in %q to pick from", citySlug)
			}
			return printJSONFiltered(cmd.OutOrStdout(), out, flags)
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Database path")
	cmd.Flags().StringVar(&citySlug, "city", "belgrade", "City slug")
	cmd.Flags().StringVar(&technique, "technique", "mix", "mix | rating | delivery_time | random")
	return cmd
}

// ---- tiny http helper ----

func defaultHTTPClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second}
}

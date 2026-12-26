package gextto

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// uiweb_v2_dashboard_recent.go builds "Aggiunti di recente": the posters of the
// last titles that really arrived. It reads the history of the completed
// downloads, not the library: a library scan also records files that have been
// on the disk for years.

const (
	v2DashRecentLimit = 10
	// v2DashRecentRows is how many downloads are read to fill the strip: the
	// episodes of one series share a card.
	v2DashRecentRows  = 80
	v2DashRecentCodes = 2
)

// LibraryArrival is one completed download that reached the library.
type LibraryArrival struct {
	Kind    string
	Name    string
	Season  *int64
	Episode *int64
	Year    int64
	At      time.Time
}

// LibraryArrivals returns the last downloads that reached the library, the
// newest first.
func (d *Database) LibraryArrivals(limit int) ([]LibraryArrival, error) {
	rows, err := d.db.Query(`SELECT kind,CASE WHEN kind='series' THEN COALESCE(series_name,'') ELSE COALESCE(title,'') END,season,episode,COALESCE(year,0),completed_at
		FROM torrent_meta
		WHERE status='completed' AND kind IN ('series','movie') AND COALESCE(completed_at,'')<>'' AND COALESCE(processed_path,'')<>''
		ORDER BY completed_at DESC LIMIT ?1`, clampInt(limit, 1, 500))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LibraryArrival{}
	for rows.Next() {
		var item LibraryArrival
		var season, episode sql.NullInt64
		var at string
		if err := rows.Scan(&item.Kind, &item.Name, &season, &episode, &item.Year, &at); err != nil {
			return nil, err
		}
		item.Name = strings.TrimSpace(item.Name)
		if item.Name == "" {
			continue
		}
		item.Season, item.Episode = nullInt64Ptr(season), nullInt64Ptr(episode)
		if item.At, err = time.Parse("2006-01-02 15:04:05", at); err != nil {
			continue
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

type v2DashRecentItem struct {
	Title   string
	Sub     string
	When    string
	Link    string
	Poster  string
	Initial string
	key     string
}

// v2DashRecentCards groups the arrivals by title, newest first: the episodes of
// one series are one card that names the last ones.
func v2DashRecentCards(cfg *Config, arrivals []LibraryArrival, now time.Time, tr func(string, ...any) string) []v2DashRecentItem {
	type card struct {
		item  v2DashRecentItem
		codes []string
	}
	cards := []*card{}
	byKey := map[string]*card{}
	for _, arrival := range arrivals {
		title, link := v2DashRecentTitle(cfg, arrival)
		key := arrival.Kind + "\x00" + strings.ToLower(title)
		if arrival.Kind == "movie" {
			key += "\x00" + strconv.FormatInt(arrival.Year, 10)
		}
		current := byKey[key]
		if current == nil {
			if len(cards) == v2DashRecentLimit {
				continue
			}
			current = &card{item: v2DashRecentItem{Title: title, Link: link, Initial: v2Initial(title), When: v2DaysAgo(arrival.At, now, tr), key: key}}
			if arrival.Kind == "movie" && arrival.Year > 0 {
				current.item.Sub = strconv.FormatInt(arrival.Year, 10)
			}
			byKey[key] = current
			cards = append(cards, current)
		}
		if arrival.Kind != "series" || arrival.Season == nil {
			continue
		}
		code := "S" + v2TwoDigits(*arrival.Season)
		if arrival.Episode != nil && *arrival.Episode > 0 {
			code += "E" + v2TwoDigits(*arrival.Episode)
		}
		if !listHasFold(current.codes, code) {
			current.codes = append(current.codes, code)
		}
	}
	out := make([]v2DashRecentItem, 0, len(cards))
	for _, current := range cards {
		if count := len(current.codes); count > v2DashRecentCodes {
			current.item.Sub = strings.Join(current.codes[:v2DashRecentCodes], ", ") + fmt.Sprintf(" +%d", count-v2DashRecentCodes)
		} else if count > 0 {
			current.item.Sub = strings.Join(current.codes, ", ")
		}
		out = append(out, current.item)
	}
	return out
}

// v2DashRecentTitle returns the name in the library and its page; a title no
// longer followed keeps the name of the download and has no page.
func v2DashRecentTitle(cfg *Config, arrival LibraryArrival) (title, link string) {
	if cfg == nil {
		return arrival.Name, ""
	}
	if arrival.Kind == "series" {
		for index := range cfg.Series {
			series := &cfg.Series[index]
			if strings.EqualFold(series.Name, arrival.Name) || seriesNameMatchesAny(series.Name, series.MatchAliases(), arrival.Name) {
				return series.Name, "/?view=series&series=" + url.QueryEscape(series.Name)
			}
		}
		return arrival.Name, ""
	}
	if movie := v2DashRecentMovie(cfg, arrival.Name, arrival.Year); movie != nil {
		return movie.Name, "/?view=movies&movie=" + strconv.FormatInt(movie.ID, 10)
	}
	return arrival.Name, ""
}

func v2DashRecentMovie(cfg *Config, name string, year int64) *MovieConfig {
	for index := range cfg.Movies {
		movie := &cfg.Movies[index]
		wanted := strings.TrimSpace(movie.Year)
		if strings.EqualFold(movie.Name, name) && (year == 0 || wanted == "" || wanted == strconv.FormatInt(year, 10)) {
			return movie
		}
	}
	return nil
}

// v2DaysAgo says when something happened in days of the local calendar.
func v2DaysAgo(at, now time.Time, tr func(string, ...any) string) string {
	day := func(value time.Time) time.Time {
		year, month, date := value.In(now.Location()).Date()
		return time.Date(year, month, date, 0, 0, 0, 0, time.UTC)
	}
	switch days := int(day(now).Sub(day(at)).Hours() / 24); {
	case days <= 0:
		return tr("oggi")
	case days == 1:
		return tr("ieri")
	default:
		return tr("%d giorni fa", days)
	}
}

func v2DashRecentFrom(ctx context.Context, s *AppState) []v2DashRecentItem {
	arrivals, err := s.db.LibraryArrivals(v2DashRecentRows)
	if err != nil || len(arrivals) == 0 {
		return nil
	}
	cfg := latestConfig(s)
	items := v2DashRecentCards(cfg, arrivals, time.Now(), func(text string, args ...any) string {
		if len(args) == 0 {
			return uiText(s, text)
		}
		return uiTextf(s, text, args...)
	})
	if cfg == nil {
		return items
	}
	seriesTitles := []string{}
	movies := []map[string]any{}
	for index := range items {
		item := &items[index]
		if strings.HasPrefix(item.key, "series\x00") {
			seriesTitles = append(seriesTitles, item.Title)
			continue
		}
		year, _ := strconv.ParseInt(item.Sub, 10, 64)
		wanted := map[string]any{"id": item.key, "name": item.Title, "year": item.Sub}
		if movie := v2DashRecentMovie(cfg, item.Title, year); movie != nil {
			if item.Poster = v2SafeHref(metadataImageURL(movie.PosterPath, "w342")); item.Poster != "" {
				continue
			}
			wanted["tmdb_id"] = movie.TmdbID
		}
		movies = append(movies, wanted)
	}
	seriesPosters := v2SeriesPosters(ctx, cfg, seriesTitles)
	moviePosters := v2MoviePosters(ctx, cfg, movies)
	for index := range items {
		item := &items[index]
		if item.Poster == "" {
			item.Poster = v2SafeHref(moviePosters[strings.ToLower(item.key)])
		}
		if item.Poster == "" && strings.HasPrefix(item.key, "series\x00") {
			item.Poster = v2SafeHref(seriesPosters[strings.ToLower(item.Title)])
		}
	}
	return items
}

// V2DashboardRecentPartial draws "Aggiunti di recente". The Dashboard asks for
// it after the page is shown: a poster never seen before is looked up online.
func V2DashboardRecentPartial(w http.ResponseWriter, r *http.Request, s *AppState) {
	v2Render(w, http.StatusOK, "v2_dash_recent", v2DashRecentFrom(r.Context(), s), s)
}

package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	Version         = "0.3.1"
	defaultTraktURL = "https://api.trakt.tv"
	maxAttempts     = 5
	traktPageLimit  = 250
	writeDelay      = time.Second
)

type statusError struct {
	method     string
	url        string
	status     int
	retryAfter time.Duration
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d", e.method, e.url, e.status)
}

func (e *statusError) retryable() bool {
	switch e.status {
	case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return true
	}
	return e.status >= 500
}

func since(start time.Time) time.Duration {
	return time.Since(start).Round(time.Millisecond)
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Only GETs are retried. A write that failed after reaching Trakt may still
// have been applied, and repeating a history write adds a duplicate play.
func fetch(req *http.Request, timeout time.Duration) ([]byte, http.Header, error) {
	for attempt := 1; ; attempt++ {
		start := time.Now()
		body, header, status, err := fetchOnce(req, timeout)
		slog.Debug("http request",
			"method", req.Method,
			"url", req.URL.Redacted(),
			"attempt", attempt,
			"status", status,
			"bytes", len(body),
			"duration", since(start),
		)
		if err == nil {
			return body, header, nil
		}
		var se *statusError
		isStatus := errors.As(err, &se)
		if req.Method != http.MethodGet || (isStatus && !se.retryable()) || attempt == maxAttempts || req.Context().Err() != nil {
			return nil, nil, err
		}
		delay := time.Second << (attempt - 1)
		if isStatus && se.retryAfter > 0 {
			delay = se.retryAfter
		}
		slog.Warn("retrying http request",
			"method", req.Method,
			"url", req.URL.Redacted(),
			"attempt", attempt,
			"delay", delay,
			"err", err,
		)
		if err := sleep(req.Context(), delay); err != nil {
			return nil, nil, err
		}
	}
}

func fetchOnce(req *http.Request, timeout time.Duration) ([]byte, http.Header, int, error) {
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	defer cancel()
	resp, err := http.DefaultClient.Do(req.Clone(ctx))
	if err != nil {
		return nil, nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		se := &statusError{method: req.Method, url: req.URL.Redacted(), status: resp.StatusCode}
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
			se.retryAfter = time.Duration(secs) * time.Second
		}
		return body, resp.Header, resp.StatusCode, se
	}
	return body, resp.Header, resp.StatusCode, nil
}

func readSource(ctx context.Context, source string) ([]byte, error) {
	u, err := url.Parse(source)
	if err == nil && (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "imdb-trakt-sync/"+Version)
		body, _, err := fetch(req, 30*time.Second)
		return body, err
	}
	slog.Debug("reading local file", "path", source)
	return os.ReadFile(source)
}

const (
	movie = "movie"
	show  = "show"
)

var titleTypes = map[string]string{
	"Movie":          movie,
	"Short":          movie,
	"TV Movie":       movie,
	"TV Special":     movie,
	"Video":          movie,
	"TV Series":      show,
	"TV Mini Series": show,
}

type imdbTitle struct {
	id      string
	title   string
	kind    string
	rating  int
	ratedOn time.Time
}

// parseIMDbCSV reads an IMDb list export, requiring the rating columns only
// when rated is set.
func parseIMDbCSV(data []byte, rated bool) ([]imdbTitle, error) {
	records, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, errors.New("empty file")
	}
	columns := []string{"Const", "Title", "Title Type"}
	if rated {
		columns = append(columns, "Your Rating", "Date Rated")
	}
	index := make(map[string]int, len(columns))
	for _, name := range columns {
		i := slices.Index(records[0], name)
		if i < 0 {
			return nil, fmt.Errorf("no %q column", name)
		}
		index[name] = i
	}

	titles := make([]imdbTitle, 0, len(records)-1)
	for _, record := range records[1:] {
		t := imdbTitle{id: record[index["Const"]], title: record[index["Title"]]}
		if !strings.HasPrefix(t.id, "tt") {
			return nil, fmt.Errorf("invalid IMDb ID %q", t.id)
		}
		titleType := record[index["Title Type"]]
		if t.kind = titleTypes[titleType]; t.kind == "" {
			return nil, fmt.Errorf("%s: unknown title type %q", t.id, titleType)
		}
		if rated {
			if t.rating, err = strconv.Atoi(record[index["Your Rating"]]); err != nil {
				return nil, fmt.Errorf("%s: invalid rating: %w", t.id, err)
			}
			if t.ratedOn, err = time.Parse(time.DateOnly, record[index["Date Rated"]]); err != nil {
				return nil, fmt.Errorf("%s: invalid rating date: %w", t.id, err)
			}
		}
		titles = append(titles, t)
	}
	return titles, nil
}

func fetchIMDb(ctx context.Context, source string, rated bool) ([]imdbTitle, error) {
	start := time.Now()
	data, err := readSource(ctx, source)
	if err != nil {
		return nil, err
	}
	titles, err := parseIMDbCSV(data, rated)
	if err != nil {
		return nil, fmt.Errorf("parse IMDb CSV %s: %w", source, err)
	}
	slog.Info("fetched IMDb titles", "source", source, "titles", len(titles), "duration", since(start))
	return titles, nil
}

type trakt struct {
	baseURL     string
	clientID    string
	accessToken string
}

type traktIDs struct {
	IMDb string `json:"imdb"`
}

type traktMedia struct {
	Title string   `json:"title"`
	IDs   traktIDs `json:"ids"`
}

// traktItem is an entry of the watchlist, ratings, history and watching
// endpoints. Type names the field that holds the media.
type traktItem struct {
	Type    string     `json:"type"`
	Rating  int        `json:"rating"`
	RatedAt string     `json:"rated_at"`
	Movie   traktMedia `json:"movie"`
	Show    traktMedia `json:"show"`
	Season  traktMedia `json:"season"`
	Episode traktMedia `json:"episode"`
}

// media returns zero IDs when Trakt has no IMDb ID for the item.
func (i traktItem) media() traktMedia {
	switch i.Type {
	case movie:
		return i.Movie
	case show:
		return i.Show
	case "season":
		return i.Season
	case "episode":
		return i.Episode
	}
	return traktMedia{}
}

// change is one item of a Trakt write.
type change struct {
	IDs       traktIDs `json:"ids"`
	RatedAt   string   `json:"rated_at,omitempty"`
	Rating    int      `json:"rating,omitempty"`
	WatchedAt string   `json:"watched_at,omitempty"`

	kind           string
	title          string
	previousRating int
}

func (c change) attrs() []any {
	attrs := []any{"type", c.kind, "imdb_id", c.IDs.IMDb, "title", c.title}
	if c.Rating != 0 {
		attrs = append(attrs, "rating", c.Rating, "rated_at", c.RatedAt)
	}
	if c.previousRating != 0 {
		attrs = append(attrs, "previous_rating", c.previousRating)
	}
	if c.WatchedAt != "" {
		attrs = append(attrs, "watched_at", c.WatchedAt)
	}
	return attrs
}

func (t trakt) do(ctx context.Context, method, path string, query url.Values, payload any) ([]byte, http.Header, error) {
	u := strings.TrimRight(t.baseURL, "/") + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var body io.Reader
	timeout := 30 * time.Second
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, nil, err
		}
		body = bytes.NewReader(data)
		timeout = 2 * time.Minute
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "imdb-trakt-sync/"+Version)
	req.Header.Set("trakt-api-version", "2")
	if t.clientID != "" {
		req.Header.Set("trakt-api-key", t.clientID)
	}
	if t.accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+t.accessToken)
	}
	return fetch(req, timeout)
}

func (t trakt) items(ctx context.Context, path string) ([]traktItem, error) {
	start := time.Now()
	var items []traktItem
	var header http.Header
	pageCount := 1
	for page := 1; page <= pageCount; page++ {
		query := url.Values{"page": {strconv.Itoa(page)}, "limit": {strconv.Itoa(traktPageLimit)}}
		body, h, err := t.do(ctx, http.MethodGet, path, query, nil)
		if err != nil {
			return nil, err
		}
		var batch []traktItem
		if err := json.Unmarshal(body, &batch); err != nil {
			return nil, fmt.Errorf("parse Trakt %s: %w", path, err)
		}
		items = append(items, batch...)
		header = h
		if n, err := strconv.Atoi(header.Get("X-Pagination-Page-Count")); err == nil {
			pageCount = n
		}
	}
	slog.Info("fetched Trakt items", "path", path, "items", len(items), "pages", pageCount, "duration", since(start))
	// Trakt over-reports X-Pagination-Item-Count by one on some endpoints
	if n, err := strconv.Atoi(header.Get("X-Pagination-Item-Count")); err == nil && len(items) < n-1 {
		slog.Warn("Trakt results may be incomplete", "path", path, "items", len(items), "expected", n)
	}
	return items, nil
}

// watching returns the IMDb ID of the movie or episode being watched, if any.
func (t trakt) watching(ctx context.Context) (string, error) {
	body, _, err := t.do(ctx, http.MethodGet, "/users/me/watching", nil, nil)
	if err != nil || len(body) == 0 {
		return "", err
	}
	var item traktItem
	if err := json.Unmarshal(body, &item); err != nil {
		return "", fmt.Errorf("parse Trakt watching: %w", err)
	}
	return item.media().IDs.IMDb, nil
}

// known drops changes whose IMDb ID Trakt can't find.
func (t trakt) known(ctx context.Context, changes []change) ([]change, error) {
	var found []change
	for _, c := range changes {
		path := "/search/imdb/" + url.PathEscape(c.IDs.IMDb)
		body, _, err := t.do(ctx, http.MethodGet, path, url.Values{"type": {c.kind}}, nil)
		if err != nil {
			return nil, err
		}
		var results []json.RawMessage
		if err := json.Unmarshal(body, &results); err != nil {
			return nil, fmt.Errorf("parse Trakt %s: %w", path, err)
		}
		if len(results) == 0 {
			slog.Warn("skipping title not found on Trakt", c.attrs()...)
			continue
		}
		found = append(found, c)
	}
	return found, nil
}

type writeResult struct {
	Added    map[string]int `json:"added"`
	Existing map[string]int `json:"existing"`
	Deleted  map[string]int `json:"deleted"`
	NotFound map[string][]struct {
		IDs traktIDs `json:"ids"`
	} `json:"not_found"`
}

func payload(changes []change) map[string][]change {
	p := map[string][]change{"movies": {}, "shows": {}, "seasons": {}, "episodes": {}}
	for _, c := range changes {
		p[c.kind+"s"] = append(p[c.kind+"s"], c)
	}
	return p
}

func (t trakt) write(ctx context.Context, action, path string, changes []change, dryRun bool) error {
	if len(changes) == 0 {
		slog.Info("nothing to "+action, "dry_run", dryRun)
		return nil
	}
	for _, c := range changes {
		if dryRun {
			slog.Info("would "+action, c.attrs()...)
		} else {
			slog.Info(action, c.attrs()...)
		}
	}
	if dryRun {
		return nil
	}
	body, _, err := t.do(ctx, http.MethodPost, path, nil, payload(changes))
	if err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	var result writeResult
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("parse Trakt %s: %w", path, err)
	}
	for _, kind := range []string{"movies", "shows"} {
		slog.Info("finished "+action,
			"type", kind,
			"added", result.Added[kind],
			"existing", result.Existing[kind],
			"deleted", result.Deleted[kind],
			"not_found", len(result.NotFound[kind]),
		)
		for _, item := range result.NotFound[kind] {
			slog.Warn("title not found on Trakt", "type", kind, "imdb_id", item.IDs.IMDb)
		}
	}
	// Trakt allows one write per second
	return sleep(ctx, writeDelay)
}

func traktTime(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05.000Z")
}

type titleKey struct {
	kind string
	id   string
}

func sortChanges(changes []change) {
	slices.SortFunc(changes, func(a, b change) int {
		return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(a.IDs.IMDb, b.IDs.IMDb))
	})
}

func planWatchlist(titles []imdbTitle, items []traktItem) (add, remove []change) {
	onTrakt := make(map[titleKey]bool)
	for _, item := range items {
		onTrakt[titleKey{item.Type, item.media().IDs.IMDb}] = true
	}
	wanted := make(map[titleKey]bool)
	for _, t := range titles {
		key := titleKey{t.kind, t.id}
		if !wanted[key] && !onTrakt[key] {
			add = append(add, change{IDs: traktIDs{t.id}, kind: t.kind, title: t.title})
		}
		wanted[key] = true
	}
	removed := make(map[titleKey]bool)
	for _, item := range items {
		media := item.media()
		key := titleKey{item.Type, media.IDs.IMDb}
		if (key.kind != movie && key.kind != show) || key.id == "" || wanted[key] || removed[key] {
			continue
		}
		removed[key] = true
		remove = append(remove, change{IDs: media.IDs, kind: key.kind, title: media.Title})
	}
	sortChanges(add)
	sortChanges(remove)
	return add, remove
}

// planRatings rates titles whose rating is missing or different on Trakt. IMDb
// always wins, and rating dates are never compared. Titles rated only on Trakt
// are returned for logging and left alone.
func planRatings(titles []imdbTitle, items []traktItem, now time.Time) (rate []change, traktOnly []traktItem) {
	ratings := make(map[string]int)
	for _, item := range items {
		if id := item.media().IDs.IMDb; id != "" {
			ratings[id] = item.Rating
		}
	}
	onIMDb := make(map[string]bool)
	for _, t := range titles {
		onIMDb[t.id] = true
		previous, rated := ratings[t.id]
		if rated && previous == t.rating {
			continue
		}
		ratedAt := t.ratedOn.Add(24*time.Hour - time.Second)
		if ratedAt.After(now) {
			ratedAt = now
		}
		rate = append(rate, change{
			IDs:            traktIDs{t.id},
			RatedAt:        traktTime(ratedAt),
			Rating:         t.rating,
			kind:           t.kind,
			title:          t.title,
			previousRating: previous,
		})
	}
	for _, item := range items {
		if id := item.media().IDs.IMDb; id != "" && !onIMDb[id] {
			traktOnly = append(traktOnly, item)
		}
	}
	sortChanges(rate)
	return rate, traktOnly
}

// planHistory marks rated movies watched on their rating date when Trakt has
// no play of them at all.
func planHistory(titles []imdbTitle, items []traktItem) []change {
	watched := make(map[string]bool)
	for _, item := range items {
		if item.Type == movie {
			watched[item.Movie.IDs.IMDb] = true
		}
	}
	var add []change
	for _, t := range titles {
		if t.kind != movie || watched[t.id] {
			continue
		}
		watched[t.id] = true
		add = append(add, change{
			IDs:       traktIDs{t.id},
			WatchedAt: traktTime(t.ratedOn),
			kind:      t.kind,
			title:     t.title,
		})
	}
	sortChanges(add)
	return add
}

func blockWatching(changes []change, imdbID string) []change {
	return slices.DeleteFunc(changes, func(c change) bool {
		if imdbID == "" || c.IDs.IMDb != imdbID {
			return false
		}
		slog.Warn("skipping title being watched", c.attrs()...)
		return true
	})
}

func syncWatchlist(ctx context.Context, cfg config) error {
	titles, err := fetchIMDb(ctx, cfg.imdbWatchlistURL, false)
	if err != nil {
		return err
	}
	tr := cfg.trakt()
	items, err := tr.items(ctx, "/sync/watchlist")
	if err != nil {
		return err
	}
	add, remove := planWatchlist(titles, items)
	watching, err := tr.watching(ctx)
	if err != nil {
		return err
	}
	remove = blockWatching(remove, watching)
	add, err = tr.known(ctx, blockWatching(add, watching))
	if err != nil {
		return err
	}
	if err := tr.write(ctx, "add to Trakt watchlist", "/sync/watchlist", add, cfg.dryRun); err != nil {
		return err
	}
	return tr.write(ctx, "remove from Trakt watchlist", "/sync/watchlist/remove", remove, cfg.dryRun)
}

func syncRatings(ctx context.Context, cfg config) error {
	titles, err := fetchIMDb(ctx, cfg.imdbRatingsURL, true)
	if err != nil {
		return err
	}
	tr := cfg.trakt()
	items, err := tr.items(ctx, "/sync/ratings/all")
	if err != nil {
		return err
	}
	rate, traktOnly := planRatings(titles, items, time.Now())
	for _, item := range traktOnly {
		media := item.media()
		slog.Info("rated on Trakt but not IMDb",
			"type", item.Type,
			"imdb_id", media.IDs.IMDb,
			"title", media.Title,
			"rating", item.Rating,
			"rated_at", item.RatedAt,
		)
	}
	rate, err = tr.known(ctx, rate)
	if err != nil {
		return err
	}
	return tr.write(ctx, "rate on Trakt", "/sync/ratings", rate, cfg.dryRun)
}

func syncHistory(ctx context.Context, cfg config) error {
	titles, err := fetchIMDb(ctx, cfg.imdbRatingsURL, true)
	if err != nil {
		return err
	}
	tr := cfg.trakt()
	items, err := tr.items(ctx, "/sync/history")
	if err != nil {
		return err
	}
	watching, err := tr.watching(ctx)
	if err != nil {
		return err
	}
	add, err := tr.known(ctx, blockWatching(planHistory(titles, items), watching))
	if err != nil {
		return err
	}
	return tr.write(ctx, "add to Trakt history", "/sync/history", add, cfg.dryRun)
}

type command struct {
	name string
	run  func(context.Context, config) error
}

var allCommands = []command{
	{"sync-watchlist", syncWatchlist},
	{"sync-ratings", syncRatings},
	{"sync-history", syncHistory},
}

// runCommands runs every command even when an earlier one fails.
func runCommands(ctx context.Context, commands []command, cfg config) error {
	failed := 0
	for _, c := range commands {
		start := time.Now()
		slog.Info("starting "+c.name, "dry_run", cfg.dryRun)
		err := c.run(ctx, cfg)
		if ctx.Err() != nil {
			return fmt.Errorf("%s: %w", c.name, ctx.Err())
		}
		if err != nil {
			slog.Error("failed "+c.name, "err", err)
			failed++
			continue
		}
		slog.Info("finished "+c.name, "dry_run", cfg.dryRun, "duration", since(start))
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d commands failed", failed, len(commands))
	}
	return nil
}

const usage = `Usage: imdb-trakt-sync [flags] [command] [flags]

Runs every command in order when none is given.

Commands:
  sync-watchlist  make the Trakt watchlist match the IMDb watchlist
  sync-ratings    copy IMDb ratings to Trakt
  sync-history    mark movies rated on IMDb as watched on Trakt

Flags:
`

type config struct {
	command          string
	traktURL         string
	traktClientID    string
	traktAccessToken string
	imdbWatchlistURL string
	imdbRatingsURL   string
	dryRun           bool
	verbose          bool
	showVersion      bool
}

func (c config) trakt() trakt {
	return trakt{baseURL: c.traktURL, clientID: c.traktClientID, accessToken: c.traktAccessToken}
}

// commands returns every command when none was named, or nil for an unknown one.
func (c config) commands() []command {
	if c.command == "" {
		return allCommands
	}
	i := slices.IndexFunc(allCommands, func(cmd command) bool { return cmd.name == c.command })
	if i < 0 {
		return nil
	}
	return allCommands[i : i+1]
}

func (c config) validate() error {
	if c.commands() == nil {
		return fmt.Errorf("unknown command %q, want sync-watchlist, sync-ratings or sync-history", c.command)
	}
	if strings.TrimRight(c.traktURL, "/") == defaultTraktURL && (c.traktClientID == "" || c.traktAccessToken == "") {
		return errors.New("TRAKT_CLIENT_ID and TRAKT_ACCESS_TOKEN (-trakt-client-id, -trakt-access-token) are required unless TRAKT_API_URL (-trakt-api-url) points at an authenticating proxy")
	}
	if (c.command == "" || c.command == "sync-watchlist") && c.imdbWatchlistURL == "" {
		return errors.New("IMDB_WATCHLIST_URL (-imdb-watchlist-url) is required")
	}
	if c.command != "sync-watchlist" && c.imdbRatingsURL == "" {
		return errors.New("IMDB_RATINGS_URL (-imdb-ratings-url) is required")
	}
	return nil
}

// envFlags is a flag.FlagSet where flags can also be set by an environment
// variable. Flags take precedence over the environment, and env values are
// applied after parsing so -h never prints them as defaults.
type envFlags struct {
	*flag.FlagSet
	env []envFlag
}

type envFlag struct {
	names []string
	env   string
}

func (f *envFlags) string(p *string, name, env, value, usage string) {
	f.StringVar(p, name, value, fmt.Sprintf("%s (env %s)", usage, env))
	f.env = append(f.env, envFlag{names: []string{name}, env: env})
}

func (f *envFlags) bool(p *bool, name, short, env, usage string) {
	if env != "" {
		usage = fmt.Sprintf("%s (env %s)", usage, env)
		f.env = append(f.env, envFlag{names: []string{name, short}, env: env})
	}
	f.BoolVar(p, name, false, usage)
	f.BoolVar(p, short, false, "shorthand for -"+name)
}

// parse accepts flags on either side of an optional command argument.
func (f *envFlags) parse(args []string, getenv func(string) string) (command string, err error) {
	if err := f.Parse(args); err != nil {
		return "", err
	}
	if f.NArg() > 0 {
		command = f.Arg(0)
		if err := f.Parse(f.Args()[1:]); err != nil {
			return "", err
		}
	}
	if f.NArg() > 0 {
		return "", fmt.Errorf("unexpected arguments: %s", strings.Join(f.Args(), " "))
	}
	set := make(map[string]bool)
	f.Visit(func(fl *flag.Flag) { set[fl.Name] = true })
	for _, e := range f.env {
		v := getenv(e.env)
		if v == "" || slices.ContainsFunc(e.names, func(n string) bool { return set[n] }) {
			continue
		}
		if err := f.Set(e.names[0], v); err != nil {
			return "", fmt.Errorf("invalid %s %q: %w", e.env, v, err)
		}
	}
	return command, nil
}

func parseConfig(args []string, getenv func(string) string, output io.Writer) (config, error) {
	var cfg config
	f := &envFlags{FlagSet: flag.NewFlagSet("imdb-trakt-sync", flag.ContinueOnError)}
	f.SetOutput(output)
	f.Usage = func() {
		fmt.Fprint(output, usage)
		f.PrintDefaults()
	}
	f.string(&cfg.traktURL, "trakt-api-url", "TRAKT_API_URL", defaultTraktURL, "Trakt API base URL")
	f.string(&cfg.traktClientID, "trakt-client-id", "TRAKT_CLIENT_ID", "", "Trakt OAuth client ID")
	f.string(&cfg.traktAccessToken, "trakt-access-token", "TRAKT_ACCESS_TOKEN", "", "Trakt API access token")
	f.string(&cfg.imdbWatchlistURL, "imdb-watchlist-url", "IMDB_WATCHLIST_URL", "", "IMDb watchlist CSV URL or path, for sync-watchlist")
	f.string(&cfg.imdbRatingsURL, "imdb-ratings-url", "IMDB_RATINGS_URL", "", "IMDb ratings CSV URL or path, for sync-ratings and sync-history")
	f.bool(&cfg.dryRun, "dry-run", "n", "DRY_RUN", "show what would be done without making changes")
	f.bool(&cfg.verbose, "verbose", "v", "VERBOSE", "enable verbose logging")
	f.bool(&cfg.showVersion, "version", "V", "", "print version information")
	command, err := f.parse(args, getenv)
	if err != nil {
		return config{}, err
	}
	cfg.command = command
	if cfg.showVersion {
		return cfg, nil
	}
	return cfg, cfg.validate()
}

func run(ctx context.Context, level *slog.LevelVar) error {
	cfg, err := parseConfig(os.Args[1:], os.Getenv, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if cfg.showVersion {
		fmt.Println(Version)
		return nil
	}
	if cfg.verbose {
		level.Set(slog.LevelDebug)
	}

	slog.Info("starting imdb-trakt-sync",
		"version", Version,
		"trakt_api_url", cfg.traktURL,
		"trakt_client_id", cfg.traktClientID != "",
		"trakt_access_token", cfg.traktAccessToken != "",
		"dry_run", cfg.dryRun,
	)
	return runCommands(ctx, cfg.commands(), cfg)
}

func main() {
	level := new(slog.LevelVar)
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, level)
	stop()
	if err != nil {
		slog.Error("sync failed", "err", err)
		os.Exit(1)
	}
}

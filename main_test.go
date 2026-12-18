package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

const ratingsCSV = `Const,Your Rating,Date Rated,Title,Original Title,URL,Title Type
tt0111161,10,2024-03-01,The Shawshank Redemption,,,Movie
tt0903747,9,2024-03-02,Breaking Bad,,,TV Series
tt0000003,7,2024-03-03,"Comma, The Movie",,,TV Special
tt0000004,6,2024-03-04,Limited,,,TV Mini Series
`

func parseRatings(t *testing.T) []imdbTitle {
	t.Helper()
	titles, err := parseIMDbCSV([]byte(ratingsCSV), true)
	if err != nil {
		t.Fatal(err)
	}
	return titles
}

func parseItems(t *testing.T, data string) []traktItem {
	t.Helper()
	var items []traktItem
	if err := json.Unmarshal([]byte(data), &items); err != nil {
		t.Fatal(err)
	}
	return items
}

func toJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestParseIMDbCSV(t *testing.T) {
	titles := parseRatings(t)
	if len(titles) != 4 {
		t.Fatalf("got %d titles, want 4", len(titles))
	}
	want := imdbTitle{id: "tt0000003", title: "Comma, The Movie", kind: movie, rating: 7, ratedOn: time.Date(2024, 3, 3, 0, 0, 0, 0, time.UTC)}
	if titles[2] != want {
		t.Errorf("got %+v, want %+v", titles[2], want)
	}
	if titles[1].kind != show || titles[3].kind != show {
		t.Errorf("series should be shows: %+v", titles)
	}

	if _, err := parseIMDbCSV([]byte("Const,Title,Title Type\ntt1,One,Movie\n"), false); err != nil {
		t.Errorf("watchlist without rating columns: %v", err)
	}

	invalid := map[string]string{
		"empty file":         "",
		"not a CSV export":   "<html></html>\n",
		"no rating columns":  "Const,Title,Title Type\ntt1,One,Movie\n",
		"invalid IMDb ID":    "Const,Title,Title Type,Your Rating,Date Rated\nnm1,One,Movie,5,2024-01-01\n",
		"unknown title type": "Const,Title,Title Type,Your Rating,Date Rated\ntt1,One,TV Episode,5,2024-01-01\n",
		"invalid rating":     "Const,Title,Title Type,Your Rating,Date Rated\ntt1,One,Movie,,2024-01-01\n",
		"invalid date":       "Const,Title,Title Type,Your Rating,Date Rated\ntt1,One,Movie,5,yesterday\n",
	}
	for name, data := range invalid {
		if _, err := parseIMDbCSV([]byte(data), true); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestPlanWatchlist(t *testing.T) {
	titles := []imdbTitle{
		{id: "tt4", kind: show},
		{id: "tt2", kind: movie},
		{id: "tt1", kind: movie},
		{id: "tt2", kind: movie},
		{id: "tt3", kind: show},
	}
	items := parseItems(t, `[
		{"type": "movie", "movie": {"title": "Kept", "ids": {"trakt": 1, "imdb": "tt1"}}},
		{"type": "movie", "movie": {"title": "Wrong type", "ids": {"trakt": 3, "imdb": "tt3"}}},
		{"type": "show", "show": {"title": "Gone", "ids": {"trakt": 9, "imdb": "tt9"}}},
		{"type": "show", "show": {"title": "Gone too", "ids": {"trakt": 10, "imdb": "tt9"}}},
		{"type": "movie", "movie": {"title": "No IMDb ID", "ids": {"trakt": 8, "imdb": null}}},
		{"type": "episode", "episode": {"title": "Episode", "ids": {"trakt": 7, "imdb": "tt7"}}}
	]`)
	add, remove := planWatchlist(titles, items)
	if got, want := toJSON(t, payload(add)), `{"episodes":[],"movies":[{"ids":{"imdb":"tt2"}}],"seasons":[],"shows":[{"ids":{"imdb":"tt3"}},{"ids":{"imdb":"tt4"}}]}`; got != want {
		t.Errorf("add:\n got %s\nwant %s", got, want)
	}
	if got, want := toJSON(t, payload(remove)), `{"episodes":[],"movies":[{"ids":{"imdb":"tt3"}}],"seasons":[],"shows":[{"ids":{"imdb":"tt9"}}]}`; got != want {
		t.Errorf("remove:\n got %s\nwant %s", got, want)
	}
}

func TestPlanRatings(t *testing.T) {
	items := parseItems(t, `[
		{"type": "movie", "rating": 10, "rated_at": "2020-01-01T00:00:00.000Z", "movie": {"ids": {"imdb": "tt0111161"}}},
		{"type": "show", "rating": 5, "rated_at": "2030-01-01T00:00:00.000Z", "show": {"ids": {"imdb": "tt0903747"}}},
		{"type": "movie", "rating": 8, "rated_at": "2020-01-01T00:00:00.000Z", "movie": {"title": "Trakt only", "ids": {"imdb": "tt9"}}},
		{"type": "show", "rating": 8, "rated_at": "2020-01-01T00:00:00.000Z", "show": {"ids": {"imdb": null}}}
	]`)
	// A local time zone or fraction of a second must not leak into the timestamps sent to Trakt.
	now := time.Date(2024, 3, 4, 8, 1, 35, 999_000_000, time.FixedZone("PST", -8*60*60))
	rate, traktOnly := planRatings(parseRatings(t), items, now)
	want := `[` +
		`{"ids":{"imdb":"tt0000003"},"rated_at":"2024-03-03T23:59:59.000Z","rating":7},` +
		`{"ids":{"imdb":"tt0000004"},"rated_at":"2024-03-04T16:01:35.000Z","rating":6},` +
		`{"ids":{"imdb":"tt0903747"},"rated_at":"2024-03-02T23:59:59.000Z","rating":9}]`
	if got := toJSON(t, rate); got != want {
		t.Errorf("rate:\n got %s\nwant %s", got, want)
	}
	if len(traktOnly) != 1 || traktOnly[0].media().IDs.IMDb != "tt9" {
		t.Errorf("trakt only: got %+v", traktOnly)
	}
}

// Trakt holding different dates for the same ratings must not cause writes.
func TestPlanRatingsIgnoresDates(t *testing.T) {
	var items []traktItem
	for _, title := range parseRatings(t) {
		media := traktMedia{IDs: traktIDs{title.id}}
		items = append(items, traktItem{Type: title.kind, Rating: title.rating, RatedAt: "1999-01-01T00:00:00.000Z", Movie: media, Show: media})
	}
	if rate, _ := planRatings(parseRatings(t), items, time.Now()); len(rate) != 0 {
		t.Errorf("got %+v, want no changes", rate)
	}
}

func TestPlanHistory(t *testing.T) {
	items := parseItems(t, `[
		{"type": "movie", "movie": {"ids": {"imdb": "tt0111161"}}},
		{"type": "movie", "movie": {"ids": {"imdb": "tt0111161"}}},
		{"type": "movie", "movie": {"ids": {"imdb": null}}},
		{"type": "episode", "episode": {"ids": {"imdb": "tt0000003"}}, "show": {"ids": {"imdb": "tt0000004"}}}
	]`)
	want := `[{"ids":{"imdb":"tt0000003"},"watched_at":"2024-03-03T00:00:00.000Z"}]`
	if got := toJSON(t, planHistory(parseRatings(t), items)); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestBlockWatching(t *testing.T) {
	changes := func() []change {
		return []change{{IDs: traktIDs{"tt1"}, kind: movie}, {IDs: traktIDs{"tt2"}, kind: movie}}
	}
	if got := blockWatching(changes(), ""); len(got) != 2 {
		t.Errorf("not watching: got %+v", got)
	}
	if got := blockWatching(changes(), "tt1"); len(got) != 1 || got[0].IDs.IMDb != "tt2" {
		t.Errorf("watching tt1: got %+v", got)
	}
}

func TestStatusRetryable(t *testing.T) {
	for status, want := range map[int]bool{401: false, 404: false, 420: false, 429: true, 500: true, 503: true, 520: true} {
		if got := (&statusError{status: status}).retryable(); got != want {
			t.Errorf("%d: got %v, want %v", status, got, want)
		}
	}
}

func mapEnv(env map[string]string) func(string) string {
	return func(k string) string { return env[k] }
}

func TestParseConfig(t *testing.T) {
	env := map[string]string{
		"TRAKT_CLIENT_ID":    "env-id",
		"TRAKT_ACCESS_TOKEN": "env-token",
		"IMDB_WATCHLIST_URL": "env-watchlist",
		"IMDB_RATINGS_URL":   "env-ratings",
		"DRY_RUN":            "true",
	}

	cfg, err := parseConfig([]string{"sync-watchlist"}, mapEnv(env), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.command != "sync-watchlist" || cfg.traktClientID != "env-id" || cfg.traktURL != defaultTraktURL || !cfg.dryRun || cfg.verbose {
		t.Errorf("env only: got %+v", cfg)
	}

	cfg, err = parseConfig(nil, mapEnv(env), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range cfg.commands() {
		names = append(names, c.name)
	}
	if want := []string{"sync-watchlist", "sync-ratings", "sync-history"}; !slices.Equal(names, want) {
		t.Errorf("no command: got %v, want %v", names, want)
	}

	cfg, err = parseConfig([]string{"--trakt-client-id", "flag-id", "-v", "sync-ratings", "-n=false", "--imdb-ratings-url=flag-ratings"}, mapEnv(env), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.command != "sync-ratings" || cfg.traktClientID != "flag-id" || cfg.imdbRatingsURL != "flag-ratings" || cfg.dryRun || !cfg.verbose {
		t.Errorf("flags should override env: got %+v", cfg)
	}
	if cfg.traktAccessToken != "env-token" {
		t.Errorf("env should fill unset flags: got %+v", cfg)
	}

	if _, err := parseConfig([]string{"sync-history"}, mapEnv(map[string]string{"DRY_RUN": "maybe"}), io.Discard); err == nil || !strings.Contains(err.Error(), "DRY_RUN") {
		t.Errorf("invalid DRY_RUN: got %v", err)
	}
	if cfg, err := parseConfig([]string{"-V"}, mapEnv(nil), io.Discard); err != nil || !cfg.showVersion {
		t.Errorf("-V without config: got %+v, %v", cfg, err)
	}
	for _, args := range [][]string{{"sync-everything"}, {"sync-history", "extra"}} {
		if _, err := parseConfig(args, mapEnv(env), io.Discard); err == nil {
			t.Errorf("%q: expected an error", args)
		}
	}
}

func TestConfigValidate(t *testing.T) {
	const proxy = "http://trakt-proxy"
	tests := []struct {
		name string
		cfg  config
		ok   bool
	}{
		{"tokens", config{command: "sync-ratings", traktURL: defaultTraktURL, traktClientID: "id", traktAccessToken: "tok", imdbRatingsURL: "r"}, true},
		{"proxy", config{command: "sync-history", traktURL: proxy, imdbRatingsURL: "r"}, true},
		{"no command", config{traktURL: proxy, imdbWatchlistURL: "w", imdbRatingsURL: "r"}, true},
		{"no command missing watchlist", config{traktURL: proxy, imdbRatingsURL: "r"}, false},
		{"no command missing ratings", config{traktURL: proxy, imdbWatchlistURL: "w"}, false},
		{"missing token", config{command: "sync-ratings", traktURL: defaultTraktURL + "/", traktClientID: "id", imdbRatingsURL: "r"}, false},
		{"missing watchlist", config{command: "sync-watchlist", traktURL: proxy, imdbRatingsURL: "r"}, false},
		{"missing ratings", config{command: "sync-history", traktURL: proxy, imdbWatchlistURL: "w"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.cfg.validate(); (err == nil) != tt.ok {
				t.Errorf("validate() = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

func TestRunCommands(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var ran []string
	step := func(name string, run func() error) command {
		return command{name, func(context.Context, config) error {
			ran = append(ran, name)
			return run()
		}}
	}
	ok := func() error { return nil }
	fail := func() error { return errors.New("failed") }
	interrupt := func() error { cancel(); return ctx.Err() }

	if err := runCommands(ctx, []command{step("a", ok), step("b", ok)}, config{}); err != nil {
		t.Errorf("all ok: got %v", err)
	}
	ran = nil
	err := runCommands(ctx, []command{step("a", fail), step("b", ok), step("c", fail)}, config{})
	if err == nil || err.Error() != "2 of 3 commands failed" {
		t.Errorf("failures: got %v", err)
	}
	if want := []string{"a", "b", "c"}; !slices.Equal(ran, want) {
		t.Errorf("failures: ran %v, want %v", ran, want)
	}
	ran = nil
	err = runCommands(ctx, []command{step("a", interrupt), step("b", ok)}, config{})
	if !errors.Is(err, context.Canceled) || !slices.Equal(ran, []string{"a"}) {
		t.Errorf("interrupted: ran %v, got %v", ran, err)
	}
}

func TestParseConfigHelpHidesEnv(t *testing.T) {
	var out bytes.Buffer
	_, err := parseConfig([]string{"-h"}, mapEnv(map[string]string{"TRAKT_ACCESS_TOKEN": "secret-value"}), &out)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("got %v, want flag.ErrHelp", err)
	}
	if strings.Contains(out.String(), "secret-value") {
		t.Errorf("help output leaks env value:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "env TRAKT_ACCESS_TOKEN") || !strings.Contains(out.String(), "sync-history") {
		t.Errorf("help output missing env names or commands:\n%s", out.String())
	}
}

func TestFetchIMDb(t *testing.T) {
	for env, rated := range map[string]bool{"IMDB_WATCHLIST_URL": false, "IMDB_RATINGS_URL": true} {
		t.Run(env, func(t *testing.T) {
			source := os.Getenv(env)
			if source == "" {
				t.Skip(env + " not set")
			}
			titles, err := fetchIMDb(t.Context(), source, rated)
			if err != nil {
				t.Fatal(err)
			}
			if len(titles) == 0 {
				t.Fatal("got no titles")
			}
		})
	}
}

func TestTrakt(t *testing.T) {
	tr := trakt{
		baseURL:     cmp.Or(os.Getenv("TRAKT_API_URL"), defaultTraktURL),
		clientID:    os.Getenv("TRAKT_CLIENT_ID"),
		accessToken: os.Getenv("TRAKT_ACCESS_TOKEN"),
	}
	if tr.baseURL == defaultTraktURL && (tr.clientID == "" || tr.accessToken == "") {
		t.Skip("TRAKT_CLIENT_ID and TRAKT_ACCESS_TOKEN, or TRAKT_API_URL, not set")
	}

	items, err := tr.items(t.Context(), "/sync/ratings/all")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(items, func(i traktItem) bool { return i.Rating > 0 && i.media().IDs.IMDb != "" }) {
		t.Error("no ratings with an IMDb ID")
	}
	if _, err := tr.watching(t.Context()); err != nil {
		t.Error(err)
	}
	known, err := tr.known(t.Context(), []change{{IDs: traktIDs{"tt0111161"}, kind: movie}, {IDs: traktIDs{"tt9999999999"}, kind: movie}})
	if err != nil {
		t.Fatal(err)
	}
	if len(known) != 1 || known[0].IDs.IMDb != "tt0111161" {
		t.Errorf("known: got %+v", known)
	}
}

package jackett

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lborruto/jackstream/internal/config"
	"github.com/lborruto/jackstream/internal/tmdb"
)

func TestJackettResponseAcceptsNumericOrStringIMDbID(t *testing.T) {
	var response jackettResponse
	err := json.Unmarshal([]byte(`{"Results":[{"Imdb":1234567},{"Imdb":"tt7654321"},{"Imdb":null}]}`), &response)
	if err != nil {
		t.Fatalf("unmarshal Jackett response: %v", err)
	}
	want := []string{"1234567", "tt7654321", ""}
	for index, expected := range want {
		if got := string(response.Results[index].IMDB); got != expected {
			t.Errorf("IMDb ID %d = %q, want %q", index, got, expected)
		}
	}
}

func TestBuildQuerySeriesUsesShowNameOnly(t *testing.T) {
	meta := tmdb.Meta{Season: 2, Episode: 5}
	if got := buildQuery("Example Show", meta, "series"); got != "Example Show" {
		t.Fatalf("buildQuery() = %q, want show name only", got)
	}
}

func TestSearchUsesIMDbIDWhenAvailable(t *testing.T) {
	queries := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries <- r.URL.Query().Get("Query")
		_, _ = w.Write([]byte(`{"Results":[]}`))
	}))
	defer server.Close()

	originalClient := httpClient
	httpClient = server.Client()
	defer func() { httpClient = originalClient }()

	cfg := config.Config{JackettURL: server.URL}
	tests := []struct {
		name   string
		titles []string
		meta   tmdb.Meta
		kind   string
		want   string
	}{
		{
			name: "series IMDb ID", titles: []string{"Example Show", "Original Show"},
			meta: tmdb.Meta{IMDB: "tt1234567", Season: 2, Episode: 5}, kind: "series", want: "tt1234567",
		},
		{
			name: "movie IMDb ID", titles: []string{"Example Movie"},
			meta: tmdb.Meta{IMDB: "tt7654321", Year: 2024}, kind: "movie", want: "tt7654321",
		},
		{
			name: "movie without IMDb ID", titles: []string{"Example Movie"},
			meta: tmdb.Meta{Year: 2024}, kind: "movie", want: "Example Movie 2024",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			Search(context.Background(), tt.titles, tt.meta, tt.kind, cfg)
			if len(queries) != 1 {
				t.Fatalf("made %d requests, want exactly one", len(queries))
			}
			if got := <-queries; got != tt.want {
				t.Fatalf("query = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMatchesSeriesRelease(t *testing.T) {
	tests := []struct {
		name    string
		title   string
		want    bool
	}{
		{name: "matching episode", title: "Example.Show.S02E05.1080p", want: true},
		{name: "case insensitive", title: "Example_Show_s02e05.mkv", want: true},
		{name: "different episode", title: "Example.Show.S02E06", want: false},
		{name: "different season", title: "Example.Show.S01E05", want: false},
		{name: "whole season match", title: "Example.Show.S02.1080p", want: true},
		{name: "whole season mismatch", title: "Example.Show.S01.Complete", want: false},
		{name: "season range includes episode", title: "Example.Show.S01-S03.Pack", want: true},
		{name: "abbreviated season range includes episode", title: "Example.Show.S01-35.Pack", want: true},
		{name: "season range excludes episode", title: "Example.Show.S03-S04.Pack", want: false},
		{name: "unmarked release retained", title: "Example.Show.1080p", want: true},
		{name: "different longer episode number", title: "Example.Show.S02E050", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := matchesSeriesRelease(tt.title, 2, 5); got != tt.want {
				t.Errorf("matchesSeriesRelease(%q, 2, 5) = %t, want %t", tt.title, got, tt.want)
			}
		})
	}
}

func TestResultTorrentIDIncludesEpisodeForSeries(t *testing.T) {
	src := "http://example.test/torrent?id=one"
	episodeTwo := resultTorrentID(src, tmdb.Meta{Season: 2, Episode: 2}, "series")
	episodeThree := resultTorrentID(src, tmdb.Meta{Season: 2, Episode: 3}, "series")
	if episodeTwo == episodeThree {
		t.Fatal("series episodes should have distinct torrent IDs")
	}
	if got, want := resultTorrentID(src, tmdb.Meta{Season: 2, Episode: 2}, "movie"), torrentIDOf(src); got != want {
		t.Fatalf("movie torrent ID = %q, want %q", got, want)
	}
}

func TestMatchesSeriesReleaseNumberPadding(t *testing.T) {
	for _, title := range []string{
		"Example.Show.S1E1",
		"Example.Show.S01e1",
		"Example.Show.S1E01",
	} {
		t.Run(title, func(t *testing.T) {
			if !matchesSeriesRelease(title, 1, 1) {
				t.Errorf("matchesSeriesRelease(%q, 1, 1) = false, want true", title)
			}
		})
	}
}
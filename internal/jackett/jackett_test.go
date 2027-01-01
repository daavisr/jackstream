package jackett

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestClassifyCategoriesDistinguishesDubbedFromSubtitleOnly(t *testing.T) {
	tests := []struct {
		name         string
		categories   []int
		kind         string
		dubbed       bool
		subtitleOnly bool
	}{
		{name: "movie parent", categories: []int{2000}, kind: "movie", dubbed: true},
		{name: "movie parent with child category", categories: []int{2000, 2040}, kind: "movie", dubbed: true},
		{name: "movie child categories", categories: []int{2040, 100037}, kind: "movie", subtitleOnly: true},
		{name: "Latvian movie category", categories: []int{100024}, kind: "movie", dubbed: true},
		{name: "series parent", categories: []int{5000}, kind: "series", dubbed: true},
		{name: "series anime", categories: []int{5000, 5070}, kind: "series", dubbed: true},
		{name: "series parent with child category", categories: []int{5000, 5040}, kind: "series", dubbed: true},
		{name: "series child category", categories: []int{5040, 100035}, kind: "series", subtitleOnly: true},
		{name: "Latvian series category", categories: []int{100025}, kind: "series", dubbed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dubbed, subtitleOnly := classifyCategories(tt.categories, tt.kind)
			if dubbed != tt.dubbed || subtitleOnly != tt.subtitleOnly {
				t.Fatalf("classifyCategories(%v, %q) = (%t, %t), want (%t, %t)", tt.categories, tt.kind, dubbed, subtitleOnly, tt.dubbed, tt.subtitleOnly)
			}
		})
	}
}

func TestSearchMarksLanguageFromAllReturnedCategories(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"Results":[
			{"Title":"Dubbed","Link":"http://jackett.test/1","Category":[2000]},
			{"Title":"Dubbed with extra category","Link":"http://jackett.test/2","Category":[2000,2040]},
			{"Title":"Subtitles only","Link":"http://jackett.test/3","Category":[2040,100037]}
		]}`))
	}))
	defer server.Close()

	originalClient := httpClient
	httpClient = server.Client()
	defer func() { httpClient = originalClient }()

	results := Search(context.Background(), []string{"Example Movie"}, tmdb.Meta{}, "movie", config.Config{JackettURL: server.URL})
	if len(results) != 3 {
		t.Fatalf("got %d results, want 3", len(results))
	}
	if !results[0].DubbedLatvian || results[0].SubtitleOnly {
		t.Errorf("first result language flags = dubbed:%t subtitles:%t, want dubbed", results[0].DubbedLatvian, results[0].SubtitleOnly)
	}
	if !results[1].DubbedLatvian || results[1].SubtitleOnly {
		t.Errorf("multi-category result language flags = dubbed:%t subtitles:%t, want dubbed", results[1].DubbedLatvian, results[1].SubtitleOnly)
	}
	if results[2].DubbedLatvian || !results[2].SubtitleOnly {
		t.Errorf("subtitle result language flags = dubbed:%t subtitles:%t, want subtitles only", results[2].DubbedLatvian, results[2].SubtitleOnly)
	}
}

func TestSearchUsesIMDbIDWhenAvailable(t *testing.T) {
	queries := make(chan string, 3)
	categories := make(chan []string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries <- r.URL.Query().Get("Query")
		categories <- r.URL.Query()["Category"]
		if !strings.Contains(r.URL.RawQuery, "Category=") {
			t.Errorf("raw query does not contain unbracketed Category parameter: %q", r.URL.RawQuery)
		}
		if strings.Contains(r.URL.RawQuery, "%2C") || strings.Contains(r.URL.RawQuery, "Category%5B%5D") {
			t.Errorf("raw query encodes category parameter: %q", r.URL.RawQuery)
		}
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
			gotCategories := <-categories
			var wantCategories string
			switch tt.kind {
			case "movie":
				wantCategories = "2000,2030,2040,2045,2060,2070,100004,100017,100020,100024,100029,100037,100047,100052,100053,100054,100055"
			case "series":
				wantCategories = "5000,5030,5040,5060,5070,100006,100023,100025,100027,100032,100033,100035,100049"
			}
			if len(gotCategories) != 1 || gotCategories[0] != wantCategories {
				t.Fatalf("categories = %v, want [%s]", gotCategories, wantCategories)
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
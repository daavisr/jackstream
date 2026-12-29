package server

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/lborruto/jackstream/internal/bt"
	"github.com/lborruto/jackstream/internal/config"
	"github.com/lborruto/jackstream/internal/store"
)

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	s := New(nil) // bt not exercised by these tests
	return httptest.NewServer(s.BuildHandler())
}

func doGet(t *testing.T, url string) (int, map[string]any) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	return res.StatusCode, m
}

func TestManifestRoot(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	code, body := doGet(t, srv.URL+"/manifest.json")
	if code != 200 {
		t.Fatalf("status: %d", code)
	}
	if body["id"] != "community.jackstream" {
		t.Errorf("id: %v", body["id"])
	}
	resources, _ := body["resources"].([]any)
	hasMetaResource := false
	for _, resource := range resources {
		switch resource := resource.(type) {
		case string:
			hasMetaResource = resource == "meta"
		case map[string]any:
			hasMetaResource = resource["name"] == "meta"
			if hasMetaResource {
				if prefixes, _ := resource["idPrefixes"].([]any); len(prefixes) != 1 || prefixes[0] != catalogItemIDPrefix {
					t.Errorf("meta resource idPrefixes = %v, want only %q", prefixes, catalogItemIDPrefix)
				}
			}
		}
		if hasMetaResource {
			break
		}
	}
	if !hasMetaResource {
		t.Errorf("manifest resources do not include meta: %v", resources)
	}
	if catalogs, _ := body["catalogs"].([]any); len(catalogs) != 2 {
		t.Errorf("want two Latvian catalogs, got %v", body["catalogs"])
	} else {
		for _, rawCatalog := range catalogs {
			catalog, _ := rawCatalog.(map[string]any)
			extra, _ := catalog["extra"].([]any)
			hasSkip := false
			for _, rawExtra := range extra {
				prop, _ := rawExtra.(map[string]any)
				if prop["name"] == "skip" {
					hasSkip = true
					break
				}
			}
			if !hasSkip {
				t.Errorf("catalog %v does not advertise the skip extra", catalog["id"])
			}
		}
	}
	h, _ := body["behaviorHints"].(map[string]any)
	if h["configurationRequired"] != true {
		t.Errorf("configurationRequired should be true: %v", h)
	}
}

func TestCatalogSeriesMetaReturnsSelectableEpisodes(t *testing.T) {
	s := New(nil)
	srv := httptest.NewServer(s.BuildHandler())
	defer srv.Close()

	const groupID = "catalog_group_meta-test"
	store.Set(groupID, store.TorrentMeta{
		CatalogItem:     true,
		CatalogType:     "series",
		CatalogName:     "Theatre collection",
		CatalogTorrents: []string{"torrent-1"},
		CatalogEpisodes: []store.CatalogEpisode{
			{Season: 1, Episode: 1, TorrentID: "torrent-1", FileIndex: 2, Title: "Play one.mkv"},
			{Season: 1, Episode: 2, TorrentID: "torrent-1", FileIndex: 3, Title: "Play two.mkv"},
		},
	})
	cfg, err := config.Encode(config.Config{
		JackettURL:     "http://127.0.0.1:9117",
		JackettAPIKey:  "x",
		TMDBAPIKey:     "y",
		AddonPublicURL: "http://127.0.0.1:7000",
	})
	if err != nil {
		t.Fatal(err)
	}

	code, body := doGet(t, fmt.Sprintf("%s/%s/meta/series/jackstream_%s.json", srv.URL, cfg, groupID))
	if code != http.StatusOK {
		t.Fatalf("meta status: %d body: %v", code, body)
	}
	meta, _ := body["meta"].(map[string]any)
	videos, _ := meta["videos"].([]any)
	if len(videos) != 2 {
		t.Fatalf("meta videos = %v, want both selectable episodes", videos)
	}
	first, _ := videos[0].(map[string]any)
	if first["id"] != "jackstream_catalog_group_meta-test:1:1" || first["title"] != "Play one.mkv" {
		t.Errorf("unexpected first episode: %v", first)
	}
}

func TestCatalogFileStreamShowsFilenameAndFreeleech(t *testing.T) {
	const groupID = "catalog_stream_freeleech-test"
	store.Set(groupID, store.TorrentMeta{
		CatalogItem:           true,
		CatalogType:           "movie",
		CatalogName:           "Torrent.Release.Title",
		CatalogTorrents:       []string{"torrent-freeleech"},
		CatalogEpisodes:       []store.CatalogEpisode{{TorrentID: "torrent-freeleech", FileIndex: 2, Title: "Actual.Movie.File.mkv", Size: 1024}},
		CatalogEpisodesLoaded: true,
	})
	store.Set("torrent-freeleech", store.TorrentMeta{
		CatalogName: "Torrent.Release.Title",
		Freeleech:  true,
	})

	cfg, err := config.Encode(config.Config{
		JackettURL:     "http://127.0.0.1:9117",
		JackettAPIKey:  "x",
		TMDBAPIKey:     "y",
		AddonPublicURL: "http://127.0.0.1:7000",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(&bt.Client{}).BuildHandler())
	defer srv.Close()

	code, body := doGet(t, fmt.Sprintf("%s/%s/stream/movie/jackstream_%s.json", srv.URL, cfg, groupID))
	if code != http.StatusOK {
		t.Fatalf("stream status: %d body: %v", code, body)
	}
	streams, _ := body["streams"].([]any)
	if len(streams) != 1 {
		t.Fatalf("streams = %v, want one stream", streams)
	}
	stream, _ := streams[0].(map[string]any)
	if got := stream["name"]; got != "🆓 FREE · Jackett · Actual.Movie.File.mkv" {
		t.Errorf("stream name = %v, want selected filename with freeleech marker", got)
	}
	if got, _ := stream["description"].(string); !strings.HasPrefix(got, "Actual.Movie.File.mkv\n") || !strings.Contains(got, "🆓 FREELEECH") {
		t.Errorf("stream description = %q, want filename first and freeleech marker", got)
	}
}

func TestCatalogMetaRefreshesMissingCustomItem(t *testing.T) {
	const sourceURL = "http://jackett.test/download/recent"
	hash := sha1.Sum([]byte(sourceURL))
	torrentID := hex.EncodeToString(hash[:])[:12]
	var jackettRequests int
	jackett := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jackettRequests++
		if got := r.URL.Query().Get("q"); got != "recent release" {
			t.Errorf("Jackett query = %q, want the original catalog search", got)
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item><title>Recent Release</title><link>`+sourceURL+`</link><size>1024</size><torznab:attr name="seeders" value="5"/><torznab:attr name="downloadvolumefactor" value="0"/></item>
</channel></rss>`)
	}))
	defer jackett.Close()

	cfg, err := config.Encode(config.Config{
		JackettURL:     jackett.URL,
		JackettAPIKey:  "test-key",
		TMDBAPIKey:     "unused",
		AddonPublicURL: "http://addon.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	itemID := catalogItemIDPrefix + encodeCatalogItemRef("recent release", 0, torrentID)
	addon := httptest.NewServer(New(nil).BuildHandler())
	defer addon.Close()

	metaURL := fmt.Sprintf("%s/%s/meta/movie/%s.json", addon.URL, cfg, itemID)
	code, body := doGet(t, metaURL)
	if code != http.StatusOK {
		t.Fatalf("meta refresh status: %d body: %v", code, body)
	}
	meta, _ := body["meta"].(map[string]any)
	if meta["name"] != "Recent Release" {
		t.Fatalf("refreshed meta = %v, want the Jackett release", meta)
	}
	refreshed, ok := store.Get(catalogGroupKey(cfg, "movie", "", torrentID))
	if !ok || !refreshed.CatalogItem || len(refreshed.CatalogTorrents) != 1 {
		t.Fatalf("catalog group was not restored: %+v, found=%t", refreshed, ok)
	}
	if source, ok := store.Get(torrentID); !ok || !source.Freeleech {
		t.Errorf("refreshed source metadata missing freeleech: %+v, found=%t", source, ok)
	}

	if _, body := doGet(t, metaURL); body["meta"] == nil {
		t.Errorf("cached meta lookup returned no metadata: %v", body)
	}
	if jackettRequests != 1 {
		t.Errorf("Jackett refresh requests = %d, want one", jackettRequests)
	}
}

func TestLatvianCatalogsSearchJackettCategory(t *testing.T) {
	for _, tt := range []struct {
		kind        string
		catalog     string
		category    string
		search      string
		searchParam string
		query       string
		hasQuery    bool
		pathExtra   bool
		skip        string
		page        string
	}{
		{kind: "movie", catalog: "latvian_movies", category: "100024", search: "The Simpsons", searchParam: "query", query: "The Simpsons", hasQuery: true, page: "0"},
		{kind: "movie", catalog: "latvian_movies", category: "100024", hasQuery: true, page: "0"},
		{kind: "series", catalog: "latvian_series", category: "100025", search: "The Simpsons", query: "The Simpsons", hasQuery: true, page: "0"},
		{kind: "series", catalog: "latvian_series", category: "100025", hasQuery: true, page: "0"},
		{kind: "movie", catalog: "latvian_movies", category: "100024", hasQuery: true, skip: "100", page: "0"},
		{kind: "movie", catalog: "latvian_movies", category: "100024", search: "Some random words", query: "Some random words", hasQuery: true, pathExtra: true, skip: "100", page: "0"},
		{kind: "movie", catalog: "latvian_movies", category: "100024", search: "Some random words", searchParam: "q", query: "Some random words", hasQuery: true, page: "0"},
	} {
		t.Run(fmt.Sprintf("%s-%s", tt.kind, tt.search), func(t *testing.T) {
			jackett := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v2.0/indexers/fanoin/results/torznab/api" {
					t.Errorf("Jackett path = %q, want FANO Torznab endpoint", r.URL.Path)
				}
				if got := r.URL.Query().Get("t"); got != "search" {
					t.Errorf("Jackett query type = %q, want search", got)
				}
				if got := r.URL.Query().Get("cat"); got != tt.category {
					t.Errorf("Jackett category = %q, want %q", got, tt.category)
				}
				wantQuery := tt.query
				if wantQuery == "" {
					wantQuery = "page" + tt.page
				}
				if got := r.URL.Query().Get("q"); got != wantQuery {
					t.Errorf("Jackett query = %q, want %q", got, wantQuery)
				}
				if got := r.URL.Query().Has("q"); got != tt.hasQuery {
					t.Errorf("Jackett q parameter present = %t, want %t", got, tt.hasQuery)
				}
				if got := r.URL.Query().Get("limit"); got != "50" {
					t.Errorf("Jackett limit = %q, want 50", got)
				}
				if r.URL.Query().Has("offset") {
					t.Errorf("Jackett request unexpectedly contains offset")
				}
				w.Header().Set("Content-Type", "application/rss+xml")
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item><title>The Simpsons S01E01</title><link>http://jackett.test/download/1</link><size>1024</size><torznab:attr name="seeders" value="5"/><torznab:attr name="imdbid" value="1234567"/></item>
<item><title>Futurama S01E01</title><link>http://jackett.test/download/2</link><size>2048</size><torznab:attr name="seeders" value="3"/></item>
</channel></rss>`)
			}))
			defer jackett.Close()

			cfg, err := config.Encode(config.Config{
				JackettURL:     jackett.URL,
				JackettAPIKey:  "test-key",
				TMDBAPIKey:     "unused",
				AddonPublicURL: "http://addon.test",
				MaxResults:     1,
			})
			if err != nil {
				t.Fatal(err)
			}
			addon := httptest.NewServer(New(nil).BuildHandler())
			defer addon.Close()

			catalogURL := fmt.Sprintf("%s/%s/catalog/%s/%s", addon.URL, cfg, tt.kind, tt.catalog)
			queryParams := url.Values{}
			if tt.search != "" {
				searchParam := tt.searchParam
				if searchParam == "" {
					searchParam = "search"
				}
				queryParams.Set(searchParam, tt.search)
			}
			if tt.skip != "" {
				queryParams.Set("skip", tt.skip)
			}
			if tt.pathExtra && len(queryParams) != 0 {
				catalogURL += "/" + queryParams.Encode() + ".json"
			} else {
				catalogURL += ".json"
			}
			if !tt.pathExtra && len(queryParams) != 0 {
				catalogURL += "?" + queryParams.Encode()
			}
			code, body := doGet(t, catalogURL)
			if code != http.StatusOK {
				t.Fatalf("status: %d body: %v", code, body)
			}
			metas, _ := body["metas"].([]any)
			if len(metas) != 2 {
				t.Fatalf("want two catalog results despite maxResults=1, got %v", body["metas"])
			}
			meta, _ := metas[0].(map[string]any)
			if meta["name"] != "The Simpsons S01E01" || meta["type"] != tt.kind {
				t.Errorf("unexpected catalog meta: %v", meta)
			}
			if meta["imdb_id"] != "tt1234567" || meta["poster"] != "https://images.metahub.space/poster/medium/tt1234567/img" {
				t.Errorf("IMDb poster missing from catalog meta: %v", meta)
			}
			customMeta, _ := metas[1].(map[string]any)
			customID, _ := customMeta["id"].(string)
			ref, ok := decodeCatalogItemRef(strings.TrimPrefix(customID, catalogItemIDPrefix))
			if !ok || ref.query != tt.search || ref.page != 0 {
				t.Errorf("custom catalog ID does not preserve refresh context: id=%q ref=%+v", customID, ref)
			}
		})
	}
}

func TestCatalogPageCounterResetsAfterEmptyPage(t *testing.T) {
	var requestPages []string
	jackett := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("q")
		const pageMarker = "page"
		if !strings.HasPrefix(query, pageMarker) {
			t.Errorf("Jackett query %q does not contain a page marker", query)
			http.Error(w, "missing page marker", http.StatusBadRequest)
			return
		}
		page := strings.TrimPrefix(query, pageMarker)
		requestPages = append(requestPages, page)
		w.Header().Set("Content-Type", "application/rss+xml")
		if page == "2" {
			_, _ = io.WriteString(w, `<?xml version="1.0"?><rss version="2.0"><channel></channel></rss>`)
			return
		}
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item><title>Release page%s</title><link>http://jackett.test/download/%s</link><size>1024</size><torznab:attr name="seeders" value="5"/></item>
</channel></rss>`, page, page)
	}))
	defer jackett.Close()

	cfg, err := config.Encode(config.Config{
		JackettURL:     jackett.URL,
		JackettAPIKey:  "test-key",
		TMDBAPIKey:     "unused",
		AddonPublicURL: "http://addon.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	addon := httptest.NewServer(New(nil).BuildHandler())
	defer addon.Close()

	catalogURL := fmt.Sprintf("%s/%s/catalog/movie/latvian_movies.json", addon.URL, cfg)
	for i := 0; i < 4; i++ {
		code, body := doGet(t, catalogURL)
		if code != http.StatusOK {
			t.Fatalf("request %d status: %d body: %v", i, code, body)
		}
		metas, _ := body["metas"].([]any)
		if i != 2 && len(metas) == 0 {
			t.Fatalf("request %d unexpectedly returned no metas", i)
		}
		if i == 2 && len(metas) != 0 {
			t.Fatalf("request %d returned metas for the empty page: %v", i, metas)
		}
	}

	reopenURL := catalogURL + "?skip=0"
	code, body := doGet(t, reopenURL)
	if code != http.StatusOK {
		t.Fatalf("reopened catalog status: %d body: %v", code, body)
	}
	if metas, _ := body["metas"].([]any); len(metas) == 0 {
		t.Fatalf("reopened catalog should start again at page 0")
	}
	if want := []string{"0", "1", "2", "0", "0"}; fmt.Sprint(requestPages) != fmt.Sprint(want) {
		t.Errorf("Jackett pages = %v, want %v", requestPages, want)
	}
}

func TestCatalogPageCounterResetsWhenSkipMovesBackwards(t *testing.T) {
	var requestPages []string
	jackett := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("q")
		const pageMarker = "page"
		if !strings.HasPrefix(query, pageMarker) {
			t.Errorf("Jackett query %q does not contain a page marker", query)
			http.Error(w, "missing page marker", http.StatusBadRequest)
			return
		}
		requestPages = append(requestPages, strings.TrimPrefix(query, pageMarker))
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item><title>Release</title><link>http://jackett.test/download/1</link><size>1024</size><torznab:attr name="seeders" value="5"/></item>
</channel></rss>`)
	}))
	defer jackett.Close()

	cfg, err := config.Encode(config.Config{
		JackettURL:     jackett.URL,
		JackettAPIKey:  "test-key",
		TMDBAPIKey:     "unused",
		AddonPublicURL: "http://addon.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	addon := httptest.NewServer(New(nil).BuildHandler())
	defer addon.Close()
	catalogURL := fmt.Sprintf("%s/%s/catalog/movie/latvian_movies.json", addon.URL, cfg)

	for _, skip := range []string{"100", "200", "50"} {
		code, body := doGet(t, catalogURL+"?skip="+skip)
		if code != http.StatusOK {
			t.Fatalf("skip=%s status: %d body: %v", skip, code, body)
		}
		if metas, _ := body["metas"].([]any); len(metas) == 0 {
			t.Fatalf("skip=%s returned no metas", skip)
		}
	}
	if want := []string{"0", "1", "0"}; fmt.Sprint(requestPages) != fmt.Sprint(want) {
		t.Errorf("Jackett pages = %v, want %v", requestPages, want)
	}
}

func TestCatalogGroupsTorrentsByIMDbID(t *testing.T) {
	jackett := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		if strings.HasSuffix(r.URL.Query().Get("q"), "page1") {
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item><title>Movie Remux</title><link>http://jackett.test/download/3</link><size>4096</size><torznab:attr name="seeders" value="8"/><torznab:attr name="imdbid" value="1234567"/></item>
</channel></rss>`)
			return
		}
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item><title>Movie 1080p</title><link>http://jackett.test/download/1</link><size>1024</size><torznab:attr name="seeders" value="5"/><torznab:attr name="imdbid" value="1234567"/></item>
<item><title>Movie 720p</title><link>http://jackett.test/download/2</link><size>2048</size><torznab:attr name="seeders" value="3"/><torznab:attr name="imdbid" value="1234567"/></item>
</channel></rss>`)
	}))
	defer jackett.Close()

	cfg, err := config.Encode(config.Config{
		JackettURL:     jackett.URL,
		JackettAPIKey:  "test-key",
		TMDBAPIKey:     "unused",
		AddonPublicURL: "http://addon.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	s := New(nil)
	addon := httptest.NewServer(s.BuildHandler())
	defer addon.Close()

	catalogURL := fmt.Sprintf("%s/%s/catalog/movie/latvian_movies.json?skip=100", addon.URL, cfg)
	code, body := doGet(t, catalogURL)
	if code != http.StatusOK {
		t.Fatalf("status: %d body: %v", code, body)
	}
	metas, _ := body["metas"].([]any)
	if len(metas) != 1 {
		t.Fatalf("want one meta for two torrents with the same IMDb ID, got %v", metas)
	}
	meta, _ := metas[0].(map[string]any)
	if meta["imdb_id"] != "tt1234567" {
		t.Errorf("group IMDb ID = %v, want tt1234567", meta["imdb_id"])
	}
	metaID, ok := meta["id"].(string)
	if !ok {
		t.Fatalf("catalog meta has invalid ID: %v", meta["id"])
	}
	if metaID != "tt1234567" {
		t.Errorf("IMDb catalog item ID = %q, want tt1234567", metaID)
	}
	code, body = doGet(t, fmt.Sprintf("%s/%s/catalog/movie/latvian_movies.json?skip=200", addon.URL, cfg))
	if code != http.StatusOK {
		t.Fatalf("next page status: %d body: %v", code, body)
	}
	metas, _ = body["metas"].([]any)
	if len(metas) != 1 {
		t.Fatalf("want the later torrent grouped under the same IMDb ID, got %v", metas)
	}
	meta, _ = metas[0].(map[string]any)
	if meta["id"] != metaID {
		t.Errorf("later page group ID = %v, want %s", meta["id"], metaID)
	}
}

func TestCatalogCollectionOverrideIgnoresIMDbID(t *testing.T) {
	tests := []struct {
		title string
		want  bool
	}{
		{title: "Film Collection (2011-2013)", want: true},
		{title: "Filmu KOLEKCIJA 2011 – 2013", want: true},
		{title: "Theatre Collection", want: true},
		{title: "Filmu KOLEKCIJA", want: true},
		{title: "Film Collection (2011)", want: true},
		{title: "Film paka 2011-2013", want: true},
		{title: "Film (2010-2013)", want: true},
		{title: "Film (2011 – 2013)", want: true},
		{title: "Film (2012—2013)", want: true},
		{title: "Film (2011)", want: false},
	}
	for _, tt := range tests {
		if got := catalogIsMultiVideoCollection(tt.title); got != tt.want {
			t.Errorf("catalogIsMultiVideoCollection(%q) = %t, want %t", tt.title, got, tt.want)
		}
	}

	jackett := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		title := "Film (2010-2013)"
		if r.URL.Query().Get("cat") == "100025" {
			title = "Series Collection S01E01 (2010-2013)"
		}
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item><title>`+title+`</title><link>http://jackett.test/download/1</link><size>1024</size><torznab:attr name="seeders" value="5"/><torznab:attr name="imdbid" value="7654321"/></item>
</channel></rss>`)
	}))
	defer jackett.Close()

	cfg, err := config.Encode(config.Config{
		JackettURL:     jackett.URL,
		JackettAPIKey:  "test-key",
		TMDBAPIKey:     "unused",
		AddonPublicURL: "http://addon.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	addon := httptest.NewServer(New(nil).BuildHandler())
	defer addon.Close()

	code, body := doGet(t, fmt.Sprintf("%s/%s/catalog/movie/latvian_movies.json", addon.URL, cfg))
	if code != http.StatusOK {
		t.Fatalf("movie status: %d body: %v", code, body)
	}
	metas, _ := body["metas"].([]any)
	if len(metas) != 1 {
		t.Fatalf("want one custom movie collection meta, got %v", metas)
	}
	meta, _ := metas[0].(map[string]any)
	if id, _ := meta["id"].(string); !strings.HasPrefix(id, catalogItemIDPrefix) {
		t.Errorf("movie collection with IMDb ID was not assigned a custom file-discovery ID: %v", meta["id"])
	}
	if _, hasIMDbID := meta["imdb_id"]; hasIMDbID {
		t.Errorf("movie collection meta should use file discovery instead of IMDb metadata: %v", meta)
	}

	code, body = doGet(t, fmt.Sprintf("%s/%s/catalog/series/latvian_series.json", addon.URL, cfg))
	if code != http.StatusOK {
		t.Fatalf("series status: %d body: %v", code, body)
	}
	metas, _ = body["metas"].([]any)
	if len(metas) != 1 {
		t.Fatalf("want one IMDb-backed series meta, got %v", metas)
	}
	meta, _ = metas[0].(map[string]any)
	if meta["id"] != "tt7654321" {
		t.Errorf("series with IMDb ID = %v, want tt7654321", meta["id"])
	}
	if meta["imdb_id"] != "tt7654321" {
		t.Errorf("series IMDb metadata = %v, want tt7654321", meta["imdb_id"])
	}
	if meta["poster"] != "https://images.metahub.space/poster/medium/tt7654321/img" {
		t.Errorf("series poster = %v, want IMDb poster URL", meta["poster"])
	}
}

func TestCatalogSeriesEpisodeRouting(t *testing.T) {
	tests := []struct {
		name        string
		id          string
		wantID      string
		wantSeason  int
		wantEpisode int
		wantValid   bool
	}{
		{name: "series episode", id: "group:2:5", wantID: "group", wantSeason: 2, wantEpisode: 5, wantValid: true},
		{name: "special episode", id: "group:0:1", wantID: "group", wantEpisode: 1, wantValid: true},
		{name: "item without episode", id: "group", wantID: "group", wantValid: true},
		{name: "invalid suffix", id: "group:2:x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotID, gotSeason, gotEpisode, gotValid := parseCatalogEpisodeID(tt.id)
			if gotID != tt.wantID || gotSeason != tt.wantSeason || gotEpisode != tt.wantEpisode || gotValid != tt.wantValid {
				t.Errorf("parseCatalogEpisodeID(%q) = %q, %d, %d, %t", tt.id, gotID, gotSeason, gotEpisode, gotValid)
			}
		})
	}

	numberTests := []struct {
		name        string
		release     string
		file        string
		wantSeason  int
		wantEpisode int
	}{
		{name: "file marker", file: "Show.S02E05.mkv", wantSeason: 2, wantEpisode: 5},
		{name: "file marker overrides pack range", file: "Show.S01E01-E10/Episode 6.mkv", wantSeason: 1, wantEpisode: 6},
		{name: "pack range does not mark every file as first episode", file: "Show.S01E01-E10/Part.mkv", wantSeason: 1},
		{name: "release marker", release: "Show.S03E07.1080p", file: "episode.mkv", wantSeason: 3, wantEpisode: 7},
		{name: "unmarked file gets default season", release: "Show", file: "episode.mkv", wantSeason: 1},
	}
	for _, tt := range numberTests {
		t.Run(tt.name, func(t *testing.T) {
			season, episode := catalogEpisodeNumbers(tt.release, tt.file)
			if season != tt.wantSeason || episode != tt.wantEpisode {
				t.Errorf("catalogEpisodeNumbers(%q, %q) = %d, %d", tt.release, tt.file, season, episode)
			}
		})
	}

	files := []struct {
		name        string
		release     string
		file        string
		season      int
		episode     int
		wantMatches bool
	}{
		{name: "match file marker", file: "Show.S02E05.mkv", season: 2, episode: 5, wantMatches: true},
		{name: "reject different file episode", file: "Show.S02E04.mkv", season: 2, episode: 5},
		{name: "use release marker for unmarked file", release: "Show.S02E05.1080p", file: "video.mkv", season: 2, episode: 5, wantMatches: true},
		{name: "reject different release episode", release: "Show.S02E04.1080p", file: "video.mkv", season: 2, episode: 5},
		{name: "retain unmarked sources", release: "Show", file: "video.mkv", season: 2, episode: 5, wantMatches: true},
	}
	for _, tt := range files {
		t.Run(tt.name, func(t *testing.T) {
			if got := catalogFileMatchesEpisode(tt.release, tt.file, tt.season, tt.episode); got != tt.wantMatches {
				t.Errorf("catalogFileMatchesEpisode(%q, %q, %d, %d) = %t, want %t", tt.release, tt.file, tt.season, tt.episode, got, tt.wantMatches)
			}
		})
	}
}

func TestCatalogCustomSeriesFilesBecomeEpisodes(t *testing.T) {
	videos := catalogEpisodeVideos("jackstream_custom", []store.CatalogEpisode{
		{Season: 1, Episode: 2, Title: "Episode 2.mkv"},
		{Season: 1, Episode: 2, Title: "Episode 2 alternate.mkv"},
		{Season: 1, Episode: 3, Title: "Episode 3.mkv"},
	})
	if len(videos) != 2 {
		t.Fatalf("want one video per episode, got %v", videos)
	}
	video := videos[0]
	if video["id"] != "jackstream_custom:1:2" || video["title"] != "Episode 2.mkv" {
		t.Errorf("unexpected catalog video: %v", video)
	}
}

func TestCatalogPageCounterRetriesFailedPage(t *testing.T) {
	var requestPages []string
	jackett := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("q")
		const pageMarker = "page"
		if !strings.HasPrefix(query, pageMarker) {
			t.Errorf("Jackett query %q does not contain a page marker", query)
			http.Error(w, "missing page marker", http.StatusBadRequest)
			return
		}
		requestPages = append(requestPages, strings.TrimPrefix(query, pageMarker))
		if len(requestPages) == 1 {
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item><title>Release page0</title><link>http://jackett.test/download/0</link><size>1024</size><torznab:attr name="seeders" value="5"/></item>
</channel></rss>`)
	}))
	defer jackett.Close()

	cfg, err := config.Encode(config.Config{
		JackettURL:     jackett.URL,
		JackettAPIKey:  "test-key",
		TMDBAPIKey:     "unused",
		AddonPublicURL: "http://addon.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	addon := httptest.NewServer(New(nil).BuildHandler())
	defer addon.Close()
	catalogURL := fmt.Sprintf("%s/%s/catalog/movie/latvian_movies.json?skip=100", addon.URL, cfg)

	if code, _ := doGet(t, catalogURL); code != http.StatusBadGateway {
		t.Fatalf("failed Jackett request status = %d, want %d", code, http.StatusBadGateway)
	}
	code, body := doGet(t, catalogURL)
	if code != http.StatusOK {
		t.Fatalf("retry status: %d body: %v", code, body)
	}
	metas, _ := body["metas"].([]any)
	if len(metas) == 0 {
		t.Fatalf("retry should return page 0 results")
	}
	if want := []string{"0", "0"}; fmt.Sprint(requestPages) != fmt.Sprint(want) {
		t.Errorf("Jackett pages = %v, want %v", requestPages, want)
	}
}

func TestManifestConfiguredValid(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	cfg, _ := config.Encode(config.Config{
		JackettURL:     "http://127.0.0.1:9117",
		JackettAPIKey:  "x",
		TMDBAPIKey:     "y",
		AddonPublicURL: "http://127.0.0.1:7000",
	})
	code, body := doGet(t, srv.URL+"/"+cfg+"/manifest.json")
	if code != 200 {
		t.Fatalf("status: %d", code)
	}
	h, _ := body["behaviorHints"].(map[string]any)
	if h["configurationRequired"] != false {
		t.Errorf("configurationRequired should be false: %v", h)
	}
}

func TestManifestConfiguredBad(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	code, body := doGet(t, srv.URL+"/not-a-config/manifest.json")
	if code != 400 {
		t.Fatalf("status: %d", code)
	}
	if s, _ := body["error"].(string); !strings.Contains(s, "invalid_config") {
		t.Errorf("error body: %v", body)
	}
}

func TestHealth(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	code, body := doGet(t, srv.URL+"/health")
	if code != 200 || body["ok"] != true {
		t.Errorf("unexpected: %d %v", code, body)
	}
}

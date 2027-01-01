package jackett

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lborruto/jackstream/internal/config"
	"github.com/lborruto/jackstream/internal/debuglog"
	"github.com/lborruto/jackstream/internal/parser"
	"github.com/lborruto/jackstream/internal/seriesmarker"
	"github.com/lborruto/jackstream/internal/tmdb"
)

type Result struct {
	TitleStr      string
	TorrentURL    string
	MagnetURI     string
	MediaType     string
	DubbedLatvian bool
	SubtitleOnly  bool
	SizeBytes     int64
	Seeders       int
	InfoHash      string
	IMDB          string
	TorrentID     string
	Freeleech     bool
	Parsed        parser.Parsed
}

type imdbID string

func (id *imdbID) UnmarshalJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	switch value := value.(type) {
	case nil:
		*id = ""
	case string:
		*id = imdbID(value)
	case json.Number:
		*id = imdbID(value.String())
	default:
		return fmt.Errorf("IMDb ID must be a string or number")
	}
	return nil
}

// Implement sorter.Sortable + filter.Filterable.
func (r Result) Title() string              { return r.TitleStr }
func (r Result) Size() int64                { return r.SizeBytes }
func (r Result) SeederCount() int           { return r.Seeders }
func (r Result) ParsedTitle() parser.Parsed { return r.Parsed }

type jackettResponse struct {
	Results []struct {
		Title               string   `json:"Title"`
		Link                string   `json:"Link"`
		MagnetURI           string   `json:"MagnetUri"`
		Category            []int    `json:"Category"`
		IMDB                imdbID   `json:"Imdb"`
		Size                int64    `json:"Size"`
		Seeders             int      `json:"Seeders"`
		DownloadVolumeFactor *float64 `json:"DownloadVolumeFactor"`
	} `json:"Results"`
}

type torznabResponse struct {
	Channel struct {
		Items []torznabItem `xml:"item"`
	} `xml:"channel"`
}

type torznabItem struct {
	Title      string   `xml:"title"`
	Link       string   `xml:"link"`
	Categories []string `xml:"category"`
	Size       int64    `xml:"size"`
	Enclosure struct {
		URL    string `xml:"url,attr"`
		Length int64  `xml:"length,attr"`
	} `xml:"enclosure"`
	Attrs []struct {
		Name  string `xml:"name,attr"`
		Value string `xml:"value,attr"`
	} `xml:"attr"`
}

var (
	httpClient       = http.DefaultClient
	btihRe           = regexp.MustCompile(`xt=urn:btih:([a-zA-Z0-9]+)`)
	imdbIDRe         = regexp.MustCompile(`(?i)^tt\d+$`)
	imdbDigitsRe     = regexp.MustCompile(`^\d+$`)
)

func requestTimeout() time.Duration {
	ms, _ := strconv.Atoi(os.Getenv("REQUEST_TIMEOUT_MS"))
	if ms <= 0 {
		ms = 8000
	}
	return time.Duration(ms) * time.Millisecond
}

var categoriesByKind = map[string][]string{
	"movie":  {"2000", "2030", "2040", "2045", "2060", "2070", "100004", "100017", "100020", "100024", "100029", "100037", "100047", "100052", "100053", "100054", "100055"},
	"series": {"5000", "5030", "5040", "5060", "5070", "100006", "100023", "100025", "100027", "100032", "100033", "100035", "100049"},
}

func classifyCategories(categories []int, kind string) (dubbedLatvian, subtitleOnly bool) {
	allowed := make(map[int]struct{}, len(categoriesByKind[kind]))
	for _, category := range categoriesByKind[kind] {
		id, err := strconv.Atoi(category)
		if err == nil {
			allowed[id] = struct{}{}
		}
	}
	for _, category := range categories {
		if _, ok := allowed[category]; !ok {
			continue
		}
		switch {
		case kind == "movie" && category == 2000:
			dubbedLatvian = true
		case kind == "movie" && category == 100024:
			dubbedLatvian = true
		case kind == "series" && (category == 5000 || category == 5070 || category == 100025):
			dubbedLatvian = true
		default:
			subtitleOnly = true
		}
	}
	if dubbedLatvian {
		return true, false
	}
	if subtitleOnly {
		return false, true
	}
	return dubbedLatvian, false
}

func buildQuery(title string, meta tmdb.Meta, kind string) string {
	if kind == "movie" && title == meta.IMDB {
		return title
	}
	switch kind {
	case "series":
		return title
	case "movie":
		if meta.Year > 0 {
			return fmt.Sprintf("%s %d", title, meta.Year)
		}
	}
	return title
}

func matchesSeriesRelease(title string, season, episode int) bool {
	if season <= 0 || episode <= 0 {
		return true
	}
	return seriesmarker.Parse(title).Matches(season, episode)
}

func extractInfoHash(magnet string) string {
	m := btihRe.FindStringSubmatch(magnet)
	if len(m) < 2 {
		return ""
	}
	return strings.ToLower(m[1])
}

func torrentIDOf(src string) string {
	h := sha1.Sum([]byte(src))
	return hex.EncodeToString(h[:])[:12]
}

func resultTorrentID(src string, meta tmdb.Meta, kind string) string {
	if kind == "series" {
		src = fmt.Sprintf("%s|S%02dE%02d", src, meta.Season, meta.Episode)
	}
	return torrentIDOf(src)
}

func searchOneVariant(ctx context.Context, title string, meta tmdb.Meta, kind string, c config.Config) []Result {
	return searchOneVariantInCategories(ctx, title, meta, kind, c, categoriesByKind[kind])
}

func searchOneVariantInCategories(ctx context.Context, title string, meta tmdb.Meta, kind string, c config.Config, categories []string) []Result {
	return searchOneVariantOnIndexer(ctx, title, meta, kind, c, "all", categories, nil)
}

func encodeSourceSearchParams(params url.Values, categoryParam string) string {
	encoded := params.Encode()
	if categoryParam != "" {
		encodedCategory := "Category=" + url.QueryEscape(categoryParam)
		encoded = strings.Replace(encoded, encodedCategory, "Category="+categoryParam, 1)
	}
	return encoded
}

func searchOneVariantOnIndexer(ctx context.Context, title string, meta tmdb.Meta, kind string, c config.Config, indexer string, categories, trackers []string) []Result {
	q := buildQuery(title, meta, kind)
	base := strings.TrimRight(c.JackettURL, "/")
	endpoint := base + "/api/v2.0/indexers/" + url.PathEscape(indexer) + "/results"
	params := url.Values{}
	params.Set("apikey", c.JackettAPIKey)
	params.Set("Query", q)
	categoryParam := ""
	if len(categories) > 0 {
		categoryParam = strings.Join(categories, ",")
		params.Set("Category", categoryParam)
	}
	for _, tracker := range trackers {
		params.Add("Tracker[]", tracker)
	}
	u := endpoint + "?" + encodeSourceSearchParams(params, categoryParam)

	ctx, cancel := context.WithTimeout(ctx, requestTimeout())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		log.Printf("[jackett] variant %q request creation failed: %v", title, err)
		return nil
	}
	res, err := httpClient.Do(req)
	if err != nil {
		log.Printf("[jackett] variant %q failed: %v", title, err)
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		log.Printf("[jackett] variant %q -> HTTP %d", title, res.StatusCode)
		return nil
	}
	var data jackettResponse
	if err := json.NewDecoder(res.Body).Decode(&data); err != nil {
		log.Printf("[jackett] variant %q decode: %v", title, err)
		return nil
	}
	debuglog.Printf("[jackett] variant query=%q kind=%q season=%d episode=%d returned %d releases", title, kind, meta.Season, meta.Episode, len(data.Results))
	out := make([]Result, 0, len(data.Results))
	for _, r := range data.Results {
		if r.Seeders < c.MinSeeders {
			debuglog.Printf("[jackett] discard %q: seeders %d below minimum %d", r.Title, r.Seeders, c.MinSeeders)
			continue
		}
		if kind == "series" && !matchesSeriesRelease(r.Title, meta.Season, meta.Episode) {
			debuglog.Printf("[jackett] discard %q: release season/episode marker does not match S%02dE%02d", r.Title, meta.Season, meta.Episode)
			continue
		}
		ih := extractInfoHash(r.MagnetURI)
		src := r.Link
		if src == "" {
			src = r.MagnetURI
		}
		if src == "" {
			debuglog.Printf("[jackett] discard %q: no torrent URL or magnet URI", r.Title)
			continue
		}
		freeleech := r.DownloadVolumeFactor != nil && *r.DownloadVolumeFactor == 0
		dubbedLatvian, subtitleOnly := classifyCategories(r.Category, kind)
		out = append(out, Result{
			TitleStr:      r.Title,
			TorrentURL:    r.Link,
			MagnetURI:     r.MagnetURI,
			MediaType:     kind,
			DubbedLatvian: dubbedLatvian,
			SubtitleOnly:  subtitleOnly,
			SizeBytes:     r.Size,
			Seeders:       r.Seeders,
			InfoHash:      ih,
			IMDB:          string(r.IMDB),
			TorrentID:     resultTorrentID(src, meta, kind),
			Freeleech:     freeleech,
			Parsed:        parser.Parse(r.Title),
		})
	}
	debuglog.Printf("[jackett] variant query=%q kept %d of %d releases", title, len(out), len(data.Results))
	return out
}

func SearchCategoryPage(ctx context.Context, query, category, kind string, page int, c config.Config) ([]Result, error) {
	base := strings.TrimRight(c.JackettURL, "/")
	params := url.Values{}
	params.Set("apikey", c.JackettAPIKey)
	params.Set("t", "search")
	query = strings.TrimSpace(query)
	params.Set("ep", strconv.Itoa(max(page, 0)))
	params.Set("q", query)
	if category != "" {
		params.Set("cat", category)
	}
	params.Set("limit", "50")
	u := base + "/api/v2.0/indexers/fanoin/results/torznab/api?" + params.Encode()
	debuglog.Printf("[jackett] FANO Torznab request category=%s query=%q page=%d", category, query, max(page, 0))

	ctx, cancel := context.WithTimeout(ctx, requestTimeout())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("create catalog request: %w", err)
	}
	res, err := httpClient.Do(req)
	if err != nil {
		log.Printf("[jackett] catalog page %d failed: %v", page, err)
		return nil, fmt.Errorf("request catalog page %d: %w", page, err)
	}
	defer res.Body.Close()
	if res.StatusCode >= http.StatusMultipleChoices {
		log.Printf("[jackett] catalog page %d -> HTTP %d", page, res.StatusCode)
		return nil, fmt.Errorf("catalog page %d returned HTTP %d", page, res.StatusCode)
	}
	var data torznabResponse
	if err := xml.NewDecoder(res.Body).Decode(&data); err != nil {
		log.Printf("[jackett] catalog page %d XML decode: %v", page, err)
		return nil, fmt.Errorf("decode catalog page %d: %w", page, err)
	}
	results := parseTorznabResults(data.Channel.Items, kind, c.MinSeeders)
	debuglog.Printf("[jackett] FANO Torznab page=%d returned %d results", page, len(results))
	return results, nil
}

func torznabAttrValue(item torznabItem, name string) string {
	for _, attr := range item.Attrs {
		if strings.EqualFold(attr.Name, name) {
			return attr.Value
		}
	}
	return ""
}

func normalizeIMDBID(value string) string {
	value = strings.TrimSpace(value)
	if imdbIDRe.MatchString(value) {
		return value
	}
	if imdbDigitsRe.MatchString(value) {
		return "tt" + value
	}
	return ""
}

func categoryMediaType(categories []int, names []string) string {
	movie, series := false, false
	for _, category := range categories {
		switch {
		case category >= 2000 && category < 3000:
			movie = true
		case category >= 5000 && category < 6000:
			series = true
		default:
			for kind, mapped := range categoriesByKind {
				for _, rawID := range mapped {
					id, err := strconv.Atoi(rawID)
					if err != nil || id != category {
						continue
					}
					switch kind {
					case "movie":
						movie = true
					case "series":
						series = true
					}
				}
			}
		}
	}
	for _, name := range names {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "movie", "movies":
			movie = true
		case "tv", "series":
			series = true
		default:
			name = strings.ToLower(strings.TrimSpace(name))
			if strings.HasPrefix(name, "movies/") || strings.HasPrefix(name, "movie/") {
				movie = true
			} else if strings.HasPrefix(name, "tv/") || strings.HasPrefix(name, "series/") {
				series = true
			}
		}
	}
	if movie == series {
		return ""
	}
	if movie {
		return "movie"
	}
	return "series"
}

func parseTorznabResults(items []torznabItem, kind string, minSeeders int) []Result {
	out := make([]Result, 0, len(items))
	for _, item := range items {
		magnet := torznabAttrValue(item, "magneturl")
		src := item.Link
		if src == "" {
			src = item.Enclosure.URL
		}
		if src == "" {
			src = magnet
		}
		if src == "" {
			debuglog.Printf("[jackett] discard %q: no torrent URL or magnet URI", item.Title)
			continue
		}
		size := item.Size
		if size == 0 {
			size = item.Enclosure.Length
		}
		seeders, _ := strconv.Atoi(torznabAttrValue(item, "seeders"))
		if seeders < minSeeders {
			debuglog.Printf("[jackett] discard %q: seeders %d below minimum %d", item.Title, seeders, minSeeders)
			continue
		}
		var downloadVolumeFactor *float64
		if value := torznabAttrValue(item, "downloadvolumefactor"); value != "" {
			if factor, err := strconv.ParseFloat(value, 64); err == nil {
				downloadVolumeFactor = &factor
			}
		}
		var categories []int
		for _, attr := range item.Attrs {
			if !strings.EqualFold(attr.Name, "category") {
				continue
			}
			if category, err := strconv.Atoi(attr.Value); err == nil {
				categories = append(categories, category)
			}
		}
		mediaType := categoryMediaType(categories, item.Categories)
		if mediaType == "" {
			mediaType = kind
		}
		out = append(out, Result{
			TitleStr:   item.Title,
			TorrentURL: item.Link,
			MagnetURI:  magnet,
			MediaType:  mediaType,
			SizeBytes:  size,
			Seeders:    seeders,
			InfoHash:   extractInfoHash(magnet),
			IMDB:       normalizeIMDBID(torznabAttrValue(item, "imdbid")),
			TorrentID:  resultTorrentID(src, tmdb.Meta{}, mediaType),
			Freeleech:  downloadVolumeFactor != nil && *downloadVolumeFactor == 0,
			Parsed:     parser.Parse(item.Title),
		})
	}
	return out
}

// Search prefers an IMDb query when available; otherwise it fans out across titles.
func Search(ctx context.Context, titles []string, meta tmdb.Meta, kind string, c config.Config) []Result {
	variants := append([]string(nil), titles...)
	if meta.IMDB != "" {
		variants = []string{meta.IMDB}
	}
	debuglog.Printf("[jackett] search kind=%q season=%d episode=%d variants=%q", kind, meta.Season, meta.Episode, variants)

	var wg sync.WaitGroup
	results := make([][]Result, len(variants))
	for i, t := range variants {
		i, t := i, t
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = searchOneVariant(ctx, t, meta, kind, c)
		}()
	}
	wg.Wait()

	seenHashes := map[string]struct{}{}
	seenURLs := map[string]struct{}{}
	var merged []Result
	for _, set := range results {
		for _, r := range set {
			_, hashSeen := seenHashes[r.InfoHash]
			_, urlSeen := seenURLs[r.TorrentURL]
			if (r.InfoHash != "" && hashSeen) || (r.TorrentURL != "" && urlSeen) {
				reason := "duplicate torrent URL"
				if r.InfoHash != "" && hashSeen {
					reason = "duplicate info hash"
				}
				debuglog.Printf("[jackett] discard %q: %s", r.TitleStr, reason)
				continue
			}
			if r.InfoHash != "" {
				seenHashes[r.InfoHash] = struct{}{}
			}
			if r.TorrentURL != "" {
				seenURLs[r.TorrentURL] = struct{}{}
			}
			merged = append(merged, r)
		}
	}
	return merged
}

// Ping returns true if Jackett responds 2xx to a trivial search.
func Ping(ctx context.Context, base, apiKey string) bool {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout())
	defer cancel()
	base = strings.TrimRight(base, "/")
	u := fmt.Sprintf("%s/api/v2.0/indexers/all/results?apikey=%s&Query=test", base, apiKey)
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	res, err := httpClient.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	return res.StatusCode < 300
}

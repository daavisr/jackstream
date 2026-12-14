package jackett

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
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
	"github.com/lborruto/jackstream/internal/tmdb"
)

type Result struct {
	TitleStr    string
	TorrentURL  string
	MagnetURI   string
	SizeBytes   int64
	Seeders     int
	InfoHash    string
	TorrentID   string
	Freeleech   bool
	Parsed      parser.Parsed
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
		Size                int64    `json:"Size"`
		Seeders             int      `json:"Seeders"`
		DownloadVolumeFactor *float64 `json:"DownloadVolumeFactor"`
	} `json:"Results"`
}

var (
	httpClient       = http.DefaultClient
	btihRe           = regexp.MustCompile(`xt=urn:btih:([a-zA-Z0-9]+)`)
	episodeMarkerRe  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])S(\d{1,2})E(\d+)(?:$|[^0-9])`)
	seasonRangeRe    = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])S(\d{1,2})\s*-\s*S?(\d{1,2})(?:$|[^0-9])`)
	seasonMarkerRe   = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])S(\d{1,2})(?:$|[^e0-9])`)
)

func requestTimeout() time.Duration {
	ms, _ := strconv.Atoi(os.Getenv("REQUEST_TIMEOUT_MS"))
	if ms <= 0 {
		ms = 8000
	}
	return time.Duration(ms) * time.Millisecond
}

var categoriesByKind = map[string][]string{
	"movie":  {"2000"},
	"series": {"5000", "5070"},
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
	if match := episodeMarkerRe.FindStringSubmatch(title); match != nil {
		matchedSeason, _ := strconv.Atoi(match[1])
		matchedEpisode, _ := strconv.Atoi(match[2])
		return matchedSeason == season && matchedEpisode == episode
	}
	if match := seasonRangeRe.FindStringSubmatch(title); match != nil {
		start, _ := strconv.Atoi(match[1])
		end, _ := strconv.Atoi(match[2])
		return season >= start && season <= end
	}
	if match := seasonMarkerRe.FindStringSubmatch(title); match != nil {
		matchedSeason, _ := strconv.Atoi(match[1])
		return matchedSeason == season
	}
	return true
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
	q := buildQuery(title, meta, kind)
	base := strings.TrimRight(c.JackettURL, "/")
	params := url.Values{}
	params.Set("apikey", c.JackettAPIKey)
	params.Set("Query", q)
	for _, cat := range categoriesByKind[kind] {
		params.Add("Category[]", cat)
	}
	u := base + "/api/v2.0/indexers/all/results?" + params.Encode()

	ctx, cancel := context.WithTimeout(ctx, requestTimeout())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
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
		out = append(out, Result{
			TitleStr:   r.Title,
			TorrentURL: r.Link,
			MagnetURI:  r.MagnetURI,
			SizeBytes:  r.Size,
			Seeders:    r.Seeders,
			InfoHash:   ih,
			TorrentID:  resultTorrentID(src, meta, kind),
			Freeleech:  freeleech,
			Parsed:     parser.Parse(r.Title),
		})
	}
	debuglog.Printf("[jackett] variant query=%q kept %d of %d releases", title, len(out), len(data.Results))
	return out
}

// Search fans out across titles, adding an IMDb query for movies, and deduplicates results.
func Search(ctx context.Context, titles []string, meta tmdb.Meta, kind string, c config.Config) []Result {
	variants := append([]string(nil), titles...)
	if kind == "movie" && meta.IMDB != "" {
		hasIMDB := false
		for _, title := range variants {
			if title == meta.IMDB {
				hasIMDB = true
				break
			}
		}
		if !hasIMDB {
			variants = append(variants, meta.IMDB)
		}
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

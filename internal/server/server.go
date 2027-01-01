package server

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lborruto/jackstream/internal/bt"
	"github.com/lborruto/jackstream/internal/config"
	"github.com/lborruto/jackstream/internal/debuglog"
	"github.com/lborruto/jackstream/internal/filter"
	"github.com/lborruto/jackstream/internal/jackett"
	"github.com/lborruto/jackstream/internal/seriesmarker"
	"github.com/lborruto/jackstream/internal/sorter"
	"github.com/lborruto/jackstream/internal/store"
	"github.com/lborruto/jackstream/internal/tmdb"
)

const Version = "1.2.7"

// configure.html is copied from ../../public/configure.html so that
// //go:embed can consume it (embed does not follow symlinks). Regenerate with:
//
//go:generate sh -c "cp ../../public/configure.html configure.html"
//go:embed configure.html
var configureHTML []byte

type Manifest struct {
	ID            string          `json:"id"`
	Version       string          `json:"version"`
	Name          string          `json:"name"`
	Description   string          `json:"description"`
	Resources     []any           `json:"resources"`
	Types         []string        `json:"types"`
	IDPrefixes    []string        `json:"idPrefixes"`
	BehaviorHints map[string]bool `json:"behaviorHints"`
	Catalogs      []Catalog       `json:"catalogs"`
}

type Catalog struct {
	Type  string      `json:"type"`
	ID    string      `json:"id"`
	Name  string      `json:"name"`
	Extra []ExtraProp `json:"extra,omitempty"`
}

type ExtraProp struct {
	Name       string `json:"name"`
	IsRequired bool   `json:"isRequired"`
}

const catalogItemIDPrefix = "jackstream_"

var (
	catalogIMDBIDPattern    = regexp.MustCompile(`^tt\d+$`)
	catalogYearRangePattern = regexp.MustCompile(`(?:19|20)\d{2}\s*[-–—]\s*(?:19|20)\d{2}`)
)

func baseManifest() Manifest {
	return Manifest{
		ID:          "community.jackstream",
		Version:     Version,
		Name:        "jackstream",
		Description: "Stream torrents from your Jackett instance directly in Stremio. Self-hosted, no debrid required.",
		Resources: []any{
			"catalog",
			map[string]any{
				"name":       "meta",
				"types":      []string{"movie", "series", "other"},
				"idPrefixes": []string{catalogItemIDPrefix},
			},
			"stream",
		},
		Types:      []string{"movie", "series", "other"},
		IDPrefixes:  []string{"tt", catalogItemIDPrefix},
		BehaviorHints: map[string]bool{
			"configurable":          true,
			"configurationRequired": true,
		},
		Catalogs: []Catalog{
			{Type: "movie", ID: "latvian_movies", Name: "Latvian (dubbed)", Extra: []ExtraProp{{Name: "search"}, {Name: "skip"}}},
			{Type: "series", ID: "latvian_series", Name: "Latvian (dubbed)", Extra: []ExtraProp{{Name: "search"}, {Name: "skip"}}},
			{Type: "other", ID: "latvian_torrents", Name: "Latvian torrents", Extra: []ExtraProp{{Name: "skip"}}},
			{Type: "other", ID: "latvian_torrents_freeleech", Name: "Latvian torrents (freeleech)", Extra: []ExtraProp{{Name: "skip"}}},
		},
	}
}

func configuredManifest() Manifest {
	m := baseManifest()
	m.BehaviorHints = map[string]bool{
		"configurable":          true,
		"configurationRequired": false,
	}
	return m
}

type Server struct {
	bt *bt.Client
	// Written per-request from the incoming config, read concurrently by the
	// cleanup goroutine — hence atomic.
	maxConcur atomic.Int32

	catalogPagesMu  sync.Mutex
	catalogPages    map[[32]byte]*catalogPageProgress
	catalogGroupsMu sync.Mutex
}

type catalogPageProgress struct {
	mu          sync.Mutex
	nextPage    int
	lastSkip    int
	hasLastSkip bool
}

func New(c *bt.Client) *Server {
	s := &Server{bt: c}
	s.maxConcur.Store(3)
	return s
}

func (s *Server) SetMaxConcurrent(n int) {
	if n > 0 {
		s.maxConcur.Store(int32(n))
	}
}

func (s *Server) MaxConcurrent() int { return int(s.maxConcur.Load()) }

func (s *Server) catalogPageState(key [32]byte) *catalogPageProgress {
	s.catalogPagesMu.Lock()
	defer s.catalogPagesMu.Unlock()
	if s.catalogPages == nil {
		s.catalogPages = make(map[[32]byte]*catalogPageProgress)
	}
	state := s.catalogPages[key]
	if state == nil {
		state = &catalogPageProgress{}
		s.catalogPages[key] = state
	}
	return state
}

func catalogGroupKey(raw, kind, imdbID, torrentID string, catalogIDs ...string) string {
	identity := "torrent:" + torrentID
	if catalogIMDBIDPattern.MatchString(imdbID) {
		identity = "imdb:" + imdbID
	}
	keyInput := raw + "\x00" + kind + "\x00" + identity
	if len(catalogIDs) > 0 && catalogIDs[0] != "" && catalogIDs[0] != defaultCatalogID(kind) {
		keyInput += "\x00" + catalogIDs[0]
	}
	key := sha256.Sum256([]byte(keyInput))
	return fmt.Sprintf("catalog_group_%x", key)
}

type catalogItemRef struct {
	query     string
	page      int
	torrentID string
	catalogID string
}

func encodeCatalogItemRef(query string, page int, torrentID string, catalogID ...string) string {
	if len(catalogID) > 0 && catalogID[0] != "" {
		return fmt.Sprintf("v3.%s.%d.%s.%s",
			base64.RawURLEncoding.EncodeToString([]byte(catalogID[0])),
			page,
			base64.RawURLEncoding.EncodeToString([]byte(query)),
			base64.RawURLEncoding.EncodeToString([]byte(torrentID)),
		)
	}
	return fmt.Sprintf("v2.%d.%s.%s",
		page,
		base64.RawURLEncoding.EncodeToString([]byte(query)),
		base64.RawURLEncoding.EncodeToString([]byte(torrentID)),
	)
}

func decodeCatalogItemRef(id string) (catalogItemRef, bool) {
	parts := strings.Split(id, ".")
	var pageIndex int
	catalogID := ""
	switch {
	case len(parts) == 4 && parts[0] == "v2":
		pageIndex = 1
	case len(parts) == 5 && parts[0] == "v3":
		decodedCatalogID, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			return catalogItemRef{}, false
		}
		catalogID = string(decodedCatalogID)
		pageIndex = 2
	default:
		return catalogItemRef{}, false
	}
	page, err := strconv.Atoi(parts[pageIndex])
	if err != nil || page < 0 {
		return catalogItemRef{}, false
	}
	query, err := base64.RawURLEncoding.DecodeString(parts[pageIndex+1])
	if err != nil {
		return catalogItemRef{}, false
	}
	torrentID, err := base64.RawURLEncoding.DecodeString(parts[pageIndex+2])
	if err != nil || len(torrentID) == 0 {
		return catalogItemRef{}, false
	}
	return catalogItemRef{query: string(query), page: page, torrentID: string(torrentID), catalogID: catalogID}, true
}

func defaultCatalogID(kind string) string {
	switch kind {
	case "movie":
		return "latvian_movies"
	case "series":
		return "latvian_series"
	case "other":
		return "latvian_torrents"
	default:
		return ""
	}
}

func catalogCategory(kind, catalogID string) (string, bool) {
	switch {
	case kind == "movie" && catalogID == "latvian_movies":
		return "100024", true
	case kind == "series" && catalogID == "latvian_series":
		return "100025", true
	case (kind == "other" || kind == "movie" || kind == "series") &&
		(catalogID == "latvian_torrents" || catalogID == "latvian_torrents_freeleech"):
		return "", true
	default:
		return "", false
	}
}

func catalogSearchKeyword(catalogID string) string {
	switch catalogID {
	case "latvian_torrents":
		return "latvianFL0"
	case "latvian_torrents_freeleech":
		return "latvianFL1"
	default:
		return ""
	}
}

func resolveOtherCatalogMediaTypes(ctx context.Context, results []jackett.Result, apiKey string, maxConcurrent int) {
	type identityJob struct {
		imdbID  string
		indices []int
	}
	jobs := make([]identityJob, 0, len(results))
	jobIndices := make(map[string]int, len(results))
	for index, result := range results {
		if !catalogIMDBIDPattern.MatchString(result.IMDB) {
			continue
		}
		jobIndex, ok := jobIndices[result.IMDB]
		if !ok {
			jobIndex = len(jobs)
			jobIndices[result.IMDB] = jobIndex
			jobs = append(jobs, identityJob{imdbID: result.IMDB})
		}
		jobs[jobIndex].indices = append(jobs[jobIndex].indices, index)
	}
	if len(jobs) == 0 {
		return
	}
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	if maxConcurrent > len(jobs) {
		maxConcurrent = len(jobs)
	}

	jobQueue := make(chan identityJob)
	var workers sync.WaitGroup
	for worker := 0; worker < maxConcurrent; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for job := range jobQueue {
				meta, err := tmdb.Resolve(ctx, job.imdbID, apiKey)
				if err != nil {
					debuglog.Printf("[catalog] could not resolve IMDb identity %q for Other media type: %v; keeping category type", job.imdbID, err)
					continue
				}
				if meta.Type != "movie" && meta.Type != "series" {
					debuglog.Printf("[catalog] IMDb identity %q resolved to unsupported media type %q; keeping category type", job.imdbID, meta.Type)
					continue
				}
				for _, index := range job.indices {
					results[index].MediaType = meta.Type
				}
			}
		}()
	}
	for _, job := range jobs {
		jobQueue <- job
	}
	close(jobQueue)
	workers.Wait()
}

func storeCatalogTorrent(result jackett.Result, kind string) {
	store.Set(result.TorrentID, store.TorrentMeta{
		TorrentURL:    result.TorrentURL,
		MagnetURI:     result.MagnetURI,
		Size:          result.SizeBytes,
		Seeders:       result.Seeders,
		InfoHash:      result.InfoHash,
		Freeleech:     result.Freeleech,
		DubbedLatvian: result.DubbedLatvian,
		SubtitleOnly:  result.SubtitleOnly,
		ParsedTitle:   result.Parsed,
		CatalogItem:   true,
		CatalogType:   kind,
		CatalogName:   result.TitleStr,
	})
}

func catalogGroupHasTorrentMetadata(group store.TorrentMeta) bool {
	if !group.CatalogItem || len(group.CatalogTorrents) == 0 {
		return false
	}
	for _, torrentID := range group.CatalogTorrents {
		if _, ok := store.Get(torrentID); !ok {
			return false
		}
	}
	return true
}

func (s *Server) resolveCatalogGroup(ctx context.Context, raw, kind, id string, cfg config.Config) (string, store.TorrentMeta, bool, error) {
	ref, refreshable := decodeCatalogItemRef(id)
	if !refreshable {
		group, ok := store.Get(id)
		return id, group, ok && group.CatalogItem && group.CatalogType == kind, nil
	}

	catalogID := ref.catalogID
	if catalogID == "" {
		catalogID = defaultCatalogID(kind)
	}
	groupID := catalogGroupKey(raw, kind, "", ref.torrentID, catalogID)
	group, ok := store.Get(groupID)
	if ok && group.CatalogType == kind && catalogGroupHasTorrentMetadata(group) {
		return groupID, group, true, nil
	}
	if ok && group.CatalogItem && group.CatalogType == kind {
		s.setCatalogGroupEpisodes(groupID, nil, false)
	}

	category, ok := catalogCategory(kind, catalogID)
	if !ok {
		return groupID, store.TorrentMeta{}, false, nil
	}
	results, err := jackett.SearchCategoryPage(ctx, ref.query, category, kind, ref.page, cfg)
	if err != nil {
		return groupID, store.TorrentMeta{}, false, err
	}
	for _, result := range results {
		if result.TorrentID != ref.torrentID {
			continue
		}
		imdbID := result.IMDB
		if catalogUsesFileListing(kind, result.TitleStr) {
			imdbID = ""
		}
		if catalogIMDBIDPattern.MatchString(imdbID) {
			return groupID, store.TorrentMeta{}, false, nil
		}

		storeCatalogTorrent(result, kind)
		group = s.addCatalogGroupTorrents(groupID, kind, result.TitleStr, []string{result.TorrentID})
		if s.bt != nil && !group.CatalogEpisodesLoaded {
			episodes, complete := s.loadCatalogEpisodes(ctx, group, cfg.MaxConcurrentTorrents)
			s.setCatalogGroupEpisodes(groupID, episodes, complete)
			group.CatalogEpisodes = episodes
			group.CatalogEpisodesLoaded = complete
		}
		debuglog.Printf("[catalog] refreshed stale custom item id=%q title=%q", id, result.TitleStr)
		return groupID, group, true, nil
	}
	return groupID, store.TorrentMeta{}, false, nil
}

func catalogIsMultiVideoCollection(title string) bool {
	title = strings.ToLower(title)
	return strings.Contains(title, "collection") ||
		strings.Contains(title, "kolekcija") ||
		strings.Contains(title, "paka") ||
		catalogYearRangePattern.MatchString(title)
}

func catalogUsesFileListing(kind, title string) bool {
	return (kind == "movie" || kind == "other") && catalogIsMultiVideoCollection(title)
}

func (s *Server) addCatalogGroupTorrents(groupKey, kind, name string, torrentIDs []string) store.TorrentMeta {
	s.catalogGroupsMu.Lock()
	defer s.catalogGroupsMu.Unlock()

	meta := store.TorrentMeta{
		CatalogItem: true,
		CatalogType: kind,
		CatalogName: name,
	}
	if existing, ok := store.Get(groupKey); ok && existing.CatalogItem && existing.CatalogType == kind {
		meta = existing
		meta.CatalogTorrents = append([]string(nil), existing.CatalogTorrents...)
		if meta.CatalogName == "" {
			meta.CatalogName = name
		}
	}
	seen := make(map[string]struct{}, len(meta.CatalogTorrents)+len(torrentIDs))
	for _, id := range meta.CatalogTorrents {
		seen[id] = struct{}{}
	}
	added := false
	for _, id := range torrentIDs {
		if _, ok := seen[id]; ok {
			continue
		}
		meta.CatalogTorrents = append(meta.CatalogTorrents, id)
		seen[id] = struct{}{}
		added = true
	}
	if added {
		meta.CatalogEpisodes = nil
		meta.CatalogEpisodesLoaded = false
	}
	store.Set(groupKey, meta)
	meta.CatalogTorrents = append([]string(nil), meta.CatalogTorrents...)
	meta.CatalogEpisodes = append([]store.CatalogEpisode(nil), meta.CatalogEpisodes...)
	return meta
}

func (s *Server) setCatalogGroupEpisodes(groupKey string, episodes []store.CatalogEpisode, loaded bool) {
	s.catalogGroupsMu.Lock()
	defer s.catalogGroupsMu.Unlock()
	meta, ok := store.Get(groupKey)
	if !ok || !meta.CatalogItem {
		return
	}
	meta.CatalogEpisodes = append([]store.CatalogEpisode(nil), episodes...)
	meta.CatalogEpisodesLoaded = loaded
	store.Set(groupKey, meta)
}

func (s *Server) BuildHandler() http.Handler {
	// The "stream list" route `/{config}/stream/{type}/{id...}` and the
	// "stream file" route `/stream/{config}/{torrentID}/{fileIdx}` overlap
	// when a base64 config literally equals the word "stream", which Go's
	// ServeMux rejects as ambiguous. We split them into two muxes keyed on
	// the first path segment: "/stream/..." is file-playback; everything
	// else (including the configured-manifest routes) uses the addon mux.
	addon := http.NewServeMux()
	addon.HandleFunc("GET /health", s.handleHealth)
	addon.HandleFunc("GET /manifest.json", s.handleManifestRoot)
	addon.HandleFunc("GET /{config}/manifest.json", s.handleManifestConfigured)
	addon.HandleFunc("GET /{config}/catalog/{type}/{id...}", s.handleCatalog)
	addon.HandleFunc("GET /{config}/meta/{type}/{id...}", s.handleMeta)
	addon.HandleFunc("GET /{config}/stream/{type}/{id...}", s.handleStreamList)
	addon.HandleFunc("GET /api/test-jackett", s.handleTestJackett)
	addon.HandleFunc("GET /api/test-tmdb", s.handleTestTMDB)
	addon.HandleFunc("GET /configure", s.handleConfigure)
	addon.HandleFunc("GET /{config}/configure", s.handleConfigure)
	addon.HandleFunc("GET /", s.handleRoot)

	playback := http.NewServeMux()
	playback.HandleFunc("GET /stream/{config}/{torrentID}/{fileIdx}", s.handleStreamFile)

	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/stream/") {
			playback.ServeHTTP(w, r)
			return
		}
		addon.ServeHTTP(w, r)
	})
	return corsMiddleware(root)
}

func corsMiddleware(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) handleManifestRoot(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, baseManifest())
}

func (s *Server) handleManifestConfigured(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("config")
	decoded, err := config.Decode(raw)
	if err == nil {
		_, err = config.Validate(decoded)
	}
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid_config", "detail": err.Error()})
		return
	}
	writeJSON(w, 200, configuredManifest())
}

func (s *Server) handleMeta(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("config")
	cfg, err := config.Decode(raw)
	if err == nil {
		cfg, err = config.Validate(cfg)
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_config", "detail": err.Error()})
		return
	}
	s.SetMaxConcurrent(cfg.MaxConcurrentTorrents)

	kind := r.PathValue("type")
	id := strings.TrimSuffix(r.PathValue("id"), ".json")
	if !strings.HasPrefix(id, catalogItemIDPrefix) {
		writeJSON(w, http.StatusOK, map[string]any{"meta": nil})
		return
	}
	_, group, ok, err := s.resolveCatalogGroup(r.Context(), raw, kind, strings.TrimPrefix(id, catalogItemIDPrefix), cfg)
	if err != nil {
		debuglog.Printf("[catalog] failed to refresh meta type=%q id=%q: %v", kind, id, err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "catalog_refresh_failed"})
		return
	}
	if !ok {
		debuglog.Printf("[catalog] meta not found for type=%q id=%q", kind, id)
		writeJSON(w, http.StatusOK, map[string]any{"meta": nil})
		return
	}

	meta := map[string]any{
		"id":          id,
		"type":        kind,
		"name":        group.CatalogName,
		"description": fmt.Sprintf("%d torrents", len(group.CatalogTorrents)),
		"releaseInfo": "Latvian",
	}
	if kind == "series" {
		meta["videos"] = catalogEpisodeVideos(id, group.CatalogEpisodes)
	}
	debuglog.Printf("[catalog] returning meta type=%q id=%q episodes=%d", kind, id, len(group.CatalogEpisodes))
	writeJSON(w, http.StatusOK, map[string]any{"meta": meta})
}

func (s *Server) loadCatalogEpisodes(ctx context.Context, group store.TorrentMeta, maxConcurrent int) ([]store.CatalogEpisode, bool) {
	debuglog.Printf("[catalog] discovering selectable episodes without IMDb ID: title=%q torrents=%d", group.CatalogName, len(group.CatalogTorrents))
	type torrentFiles struct {
		title string
		files []bt.MediaFile
		err   error
	}
	lists := make([]torrentFiles, len(group.CatalogTorrents))
	if len(lists) == 0 {
		return []store.CatalogEpisode{}, true
	}
	workerCount := min(maxConcurrent, len(lists))
	if workerCount < 1 {
		workerCount = 1
	}
	jobs := make(chan int)
	var workers sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := range jobs {
				torrentID := group.CatalogTorrents[index]
				meta, ok := store.Get(torrentID)
				if !ok {
					lists[index].err = fmt.Errorf("torrent metadata expired")
					debuglog.Printf("[catalog] cannot discover files for torrent %q: metadata expired", torrentID)
					continue
				}
				lists[index].title = meta.CatalogName
				lists[index].files, lists[index].err = s.bt.ListCatalogVideoFiles(ctx, torrentID)
			}
		}()
	}
	for i := range lists {
		jobs <- i
	}
	close(jobs)
	workers.Wait()

	complete := true
	var episodes []store.CatalogEpisode
	var unmarked []store.CatalogEpisode
	used := make(map[int]map[int]bool)
	for i, list := range lists {
		if list.err != nil {
			complete = false
			debuglog.Printf("[server] failed listing catalog torrent %q episodes: %v", group.CatalogTorrents[i], list.err)
			continue
		}
		title := list.title
		if title == "" {
			title = group.CatalogName
		}
		releaseSeason, releaseEpisode := catalogEpisodeNumbers(title, "")
		debuglog.Printf("[catalog] torrent=%q release=%q returned %d video files; release markers season=%d episode=%d", group.CatalogTorrents[i], title, len(list.files), releaseSeason, releaseEpisode)
		if len(list.files) == 0 {
			debuglog.Printf("[catalog] torrent=%q has no supported video files to consider as episodes", group.CatalogTorrents[i])
		}
		releaseEpisodeAssigned := false
		for _, file := range list.files {
			season, episode := catalogEpisodeNumbers("", file.Path)
			seasonSource := "file"
			if season == 1 && len(seriesmarker.Parse(file.Path).Seasons) == 0 {
				season = releaseSeason
				seasonSource = "release/default"
				if releaseSeason != 1 || len(seriesmarker.Parse(title).Seasons) > 0 {
					seasonSource = "release"
				}
			}
			episodeSource := "file"
			if episode == 0 && releaseEpisode > 0 && !releaseEpisodeAssigned {
				episode = releaseEpisode
				releaseEpisodeAssigned = true
				episodeSource = "release"
			}
			if episode == releaseEpisode && releaseEpisode > 0 {
				releaseEpisodeAssigned = true
			}
			if episode == 0 {
				episodeSource = "unmarked"
			}
			entry := store.CatalogEpisode{
				Season:    season,
				Episode:   episode,
				TorrentID: group.CatalogTorrents[i],
				FileIndex: file.Index,
				Title:     path.Base(file.Path),
				Size:      file.Size,
			}
			debuglog.Printf("[catalog] candidate torrent=%q file_index=%d path=%q size=%d inferred_episode=S%02dE%02d season_source=%s episode_source=%s", entry.TorrentID, entry.FileIndex, file.Path, file.Size, season, episode, seasonSource, episodeSource)
			if episode == 0 {
				debuglog.Printf("[catalog] file %q has no episode marker; queueing for an unused episode number in season %d", file.Path, season)
				unmarked = append(unmarked, entry)
				continue
			}
			episodes = append(episodes, entry)
			if used[season] == nil {
				used[season] = make(map[int]bool)
			}
			used[season][episode] = true
		}
	}
	for _, entry := range unmarked {
		if used[entry.Season] == nil {
			used[entry.Season] = make(map[int]bool)
		}
		episode := 1
		for used[entry.Season][episode] {
			episode++
		}
		entry.Episode = episode
		debuglog.Printf("[catalog] assigning unmarked file torrent=%q file_index=%d title=%q to unused episode S%02dE%02d", entry.TorrentID, entry.FileIndex, entry.Title, entry.Season, episode)
		used[entry.Season][episode] = true
		episodes = append(episodes, entry)
	}
	sort.Slice(episodes, func(i, j int) bool {
		if episodes[i].Season != episodes[j].Season {
			return episodes[i].Season < episodes[j].Season
		}
		if episodes[i].Episode != episodes[j].Episode {
			return episodes[i].Episode < episodes[j].Episode
		}
		if episodes[i].TorrentID != episodes[j].TorrentID {
			return episodes[i].TorrentID < episodes[j].TorrentID
		}
		return episodes[i].FileIndex < episodes[j].FileIndex
	})
	debuglog.Printf("[catalog] episode discovery complete: title=%q episodes=%d complete=%t", group.CatalogName, len(episodes), complete)
	return episodes, complete
}

func catalogEpisodeNumbers(releaseTitle, filePath string) (int, int) {
	fileNameMarkers := seriesmarker.Parse(path.Base(filePath))
	fileMarkers := seriesmarker.Parse(filePath)
	releaseMarkers := seriesmarker.Parse(releaseTitle)
	season := firstMarker(fileNameMarkers.Seasons)
	if season == 0 {
		season = firstMarker(fileMarkers.Seasons)
	}
	if season == 0 {
		season = firstMarker(releaseMarkers.Seasons)
	}
	if season == 0 {
		season = 1
	}
	episode := catalogFileEpisodeNumber(filePath, fileNameMarkers)
	if episode == 0 {
		episode = firstMarker(releaseMarkers.Episodes)
	}
	return season, episode
}

func catalogFileEpisodeNumber(filePath string, fileNameMarkers seriesmarker.Markers) int {
	if episode := firstMarker(fileNameMarkers.Episodes); episode > 0 {
		return episode
	}
	for parent := path.Dir(filePath); parent != "." && parent != "/"; parent = path.Dir(parent) {
		for _, marker := range seriesmarker.Parse(path.Base(parent)).Episodes {
			if marker.Start == marker.End {
				return marker.Start
			}
		}
	}
	return 0
}

func firstMarker(ranges []seriesmarker.NumberRange) int {
	if len(ranges) == 0 {
		return 0
	}
	return ranges[0].Start
}

func catalogEpisodeVideos(itemID string, episodes []store.CatalogEpisode) []map[string]any {
	videos := make([]map[string]any, 0, len(episodes))
	seen := make(map[[2]int]struct{}, len(episodes))
	for _, episode := range episodes {
		key := [2]int{episode.Season, episode.Episode}
		if _, ok := seen[key]; ok {
			debuglog.Printf("[catalog] omitting duplicate selectable episode S%02dE%02d from torrent=%q file_index=%d title=%q; another file already represents this episode", episode.Season, episode.Episode, episode.TorrentID, episode.FileIndex, episode.Title)
			continue
		}
		seen[key] = struct{}{}
		debuglog.Printf("[catalog] exposing selectable episode S%02dE%02d from torrent=%q file_index=%d title=%q", episode.Season, episode.Episode, episode.TorrentID, episode.FileIndex, episode.Title)
		videos = append(videos, map[string]any{
			"id":      fmt.Sprintf("%s:%d:%d", itemID, episode.Season, episode.Episode),
			"title":   episode.Title,
			"season":  episode.Season,
			"episode": episode.Episode,
		})
	}
	return videos
}

func catalogRequestParams(r *http.Request, catalogID string) (url.Values, error) {
	params := url.Values{}
	// Stremio serializes catalog extras into the path before the .json suffix.
	path := r.URL.EscapedPath()
	route := "/catalog/" + r.PathValue("type") + "/" + catalogID + "/"
	if index := strings.LastIndex(path, route); index >= 0 {
		extraPath := strings.TrimSuffix(path[index+len(route):], ".json")
		if extraPath != "" {
			extra, err := url.ParseQuery(extraPath)
			if err != nil {
				return nil, fmt.Errorf("parse catalog path extras: %w", err)
			}
			params = extra
		}
	}
	for key, values := range r.URL.Query() {
		if _, exists := params[key]; !exists {
			params[key] = values
		}
	}
	return params, nil
}

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("config")
	kind := r.PathValue("type")
	cfg, err := config.Decode(raw)
	if err == nil {
		cfg, err = config.Validate(cfg)
	}
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid_config", "detail": err.Error()})
		return
	}
	catalogID := strings.SplitN(r.PathValue("id"), "/", 2)[0]
	catalogID = strings.TrimSuffix(catalogID, ".json")
	category, ok := catalogCategory(kind, catalogID)
	if !ok {
		writeJSON(w, 200, map[string]any{"metas": []any{}})
		return
	}
	params, err := catalogRequestParams(r, catalogID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_catalog_extras", "detail": err.Error()})
		return
	}
	s.SetMaxConcurrent(cfg.MaxConcurrentTorrents)
	query := strings.TrimSpace(params.Get("search"))
	if query == "" {
		query = strings.TrimSpace(params.Get("query"))
	}
	if query == "" {
		query = strings.TrimSpace(params.Get("q"))
	}
	stateKey := sha256.Sum256([]byte(raw + "\x00" + kind + "\x00" + catalogID + "\x00" + query))
	pageState := s.catalogPageState(stateKey)
	pageState.mu.Lock()
	skipValues, hasSkip := params["skip"]
	skip := ""
	if hasSkip && len(skipValues) > 0 {
		skip = strings.TrimSpace(skipValues[0])
	}
	searching := query != ""
	skipOffset, skipErr := strconv.Atoi(skip)
	skipReset := hasSkip && (skip == "" || (skipErr == nil && (skipOffset == 0 || (pageState.hasLastSkip && skipOffset < pageState.lastSkip))))
	if searching || skipReset {
		pageState.nextPage = 0
	}
	if hasSkip && skipErr == nil {
		pageState.lastSkip = skipOffset
		pageState.hasLastSkip = true
	}
	page := pageState.nextPage
	searchQuery := query
	if keyword := catalogSearchKeyword(catalogID); keyword != "" {
		searchQuery = keyword
	}
	debuglog.Printf("[catalog] request type=%q catalog=%q query=%q skip=%q page=%d category=%s", kind, catalogID, searchQuery, skip, page, category)
	results, err := jackett.SearchCategoryPage(r.Context(), searchQuery, category, kind, page, cfg)
	if err != nil {
		pageState.mu.Unlock()
		debuglog.Printf("[catalog] Jackett request failed for type=%q page=%d: %v", kind, page, err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "catalog_search_failed"})
		return
	}
	debuglog.Printf("[catalog] Jackett returned %d results for type=%q page=%d", len(results), kind, page)
	if len(results) == 0 {
		pageState.nextPage = 0
		pageState.mu.Unlock()
		debuglog.Printf("[catalog] no results; reset to page 0 for type=%q", kind)
		writeJSON(w, 200, map[string]any{"metas": []any{}})
		return
	}
	if searching {
		pageState.nextPage = 0
	} else {
		pageState.nextPage++
	}
	pageState.mu.Unlock()

	filtered := filter.Filter(results, cfg)
	sorted := sorter.Sort(filtered, cfg.PreferredLanguage)
	if len(sorted) == 0 {
		pageState.mu.Lock()
		pageState.nextPage = 0
		pageState.mu.Unlock()
		debuglog.Printf("[catalog] no results after filtering for type=%q page=%d", kind, page)
		writeJSON(w, 200, map[string]any{"metas": []any{}})
		return
	}
	if kind == "other" {
		resolveOtherCatalogMediaTypes(r.Context(), sorted, cfg.TMDBAPIKey, s.MaxConcurrent())
	}
	type catalogGroup struct {
		key     string
		imdbID  string
		kind    string
		results []jackett.Result
	}
	groups := make([]catalogGroup, 0, len(sorted))
	groupIndices := make(map[string]int, len(sorted))
	for _, result := range sorted {
		resultKind := kind
		if kind == "other" && (result.MediaType == "movie" || result.MediaType == "series") {
			resultKind = result.MediaType
		}
		imdbID := result.IMDB
		if catalogUsesFileListing(resultKind, result.TitleStr) {
			debuglog.Printf("[catalog] treating torrent %q as multi-video despite IMDb ID %q", result.TitleStr, imdbID)
			imdbID = ""
		}
		groupKey := catalogGroupKey(raw, resultKind, imdbID, result.TorrentID, catalogID)
		index, ok := groupIndices[groupKey]
		if !ok {
			index = len(groups)
			groupIndices[groupKey] = index
			groups = append(groups, catalogGroup{key: groupKey, imdbID: imdbID, kind: resultKind})
		}
		groups[index].results = append(groups[index].results, result)
	}

	metas := make([]map[string]any, 0, len(groups))
	for _, group := range groups {
		first := group.results[0]
		if catalogIMDBIDPattern.MatchString(group.imdbID) {
			metas = append(metas, map[string]any{
				"id":          group.imdbID,
				"type":        group.kind,
				"name":        first.TitleStr,
				"description": streamDescription(first),
				"releaseInfo": "Latvian",
				"imdb_id":     group.imdbID,
				"poster":      "https://images.metahub.space/poster/medium/" + group.imdbID + "/img",
			})
			continue
		}

		torrentIDs := make([]string, 0, len(group.results))
		for _, result := range group.results {
			torrentIDs = append(torrentIDs, result.TorrentID)
			storeCatalogTorrent(result, group.kind)
		}
		catalogMeta := s.addCatalogGroupTorrents(group.key, group.kind, first.TitleStr, torrentIDs)
		if s.bt != nil && !catalogMeta.CatalogEpisodesLoaded {
			episodes, complete := s.loadCatalogEpisodes(r.Context(), catalogMeta, cfg.MaxConcurrentTorrents)
			s.setCatalogGroupEpisodes(group.key, episodes, complete)
			catalogMeta.CatalogEpisodes = episodes
			catalogMeta.CatalogEpisodesLoaded = complete
		} else if s.bt == nil {
			debuglog.Printf("[catalog] skipping episode discovery for title=%q: torrent client is unavailable", first.TitleStr)
		} else {
			debuglog.Printf("[catalog] reusing cached episode discovery for title=%q episodes=%d complete=%t", first.TitleStr, len(catalogMeta.CatalogEpisodes), catalogMeta.CatalogEpisodesLoaded)
		}
		itemID := catalogItemIDPrefix + encodeCatalogItemRef(searchQuery, page, first.TorrentID, catalogID)
		meta := map[string]any{
			"id":          itemID,
			"type":        group.kind,
			"name":        first.TitleStr,
			"description": fmt.Sprintf("%s\n%d torrents", streamDescription(first), len(catalogMeta.CatalogTorrents)),
			"releaseInfo": "Latvian",
		}
		if group.kind == "series" {
			meta["videos"] = catalogEpisodeVideos(itemID, catalogMeta.CatalogEpisodes)
		}
		metas = append(metas, meta)
	}
	debuglog.Printf("[catalog] returning %d metas for type=%q page=%d", len(metas), kind, page)
	writeJSON(w, 200, map[string]any{"metas": metas})
}

func (s *Server) handleCatalogItemStreams(w http.ResponseWriter, r *http.Request, raw, torrentID, kind string, season, episode int, cfg config.Config) {
	groupID, meta, ok, err := s.resolveCatalogGroup(r.Context(), raw, kind, torrentID, cfg)
	if err != nil {
		debuglog.Printf("[catalog] failed to refresh streams type=%q id=%q: %v", kind, torrentID, err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "catalog_refresh_failed"})
		return
	}
	if !ok || s.bt == nil {
		writeJSON(w, 200, map[string]any{"streams": []any{}})
		return
	}
	torrentIDs := meta.CatalogTorrents
	if len(torrentIDs) == 0 {
		torrentIDs = []string{groupID}
	}
	base := strings.TrimRight(cfg.AddonPublicURL, "/")
	streams := make([]map[string]any, 0)
	appendFileStream := func(sourceID, sourceName string, fileIndex int, filePath string, fileSize int64, freeleech, dubbedLatvian, subtitleOnly bool) {
		fileName := path.Base(filePath)
		if kind == "series" && episode > 0 {
			fileName = fmt.Sprintf("S%02dE%02d · %s", season, episode, fileName)
		}
		name := "Jackett · " + fileName
		description := fmt.Sprintf("%s\n%s · %s · %s", fileName, sourceName, filePath, formatSize(fileSize))
		if dubbedLatvian {
			name = "🇱🇻 DUBBED · " + name
			description += " • 🇱🇻 LATVIAN DUBBED"
		} else if subtitleOnly {
			name = "💬 SUBTITLES · " + name
			description += " • 💬 SUBTITLES"
		}
		if freeleech {
			name = "🆓 FREE · " + name
			description += " • 🆓 FREELEECH"
		}
		streams = append(streams, map[string]any{
			"name":        name,
			"description": description,
			"url":         fmt.Sprintf("%s/stream/%s/%s/%d", base, raw, sourceID, fileIndex+1),
			"behaviorHints": map[string]any{
				"notWebReady": true,
				"bingeGroup":  "jackstream-" + groupID,
			},
		})
	}
	if meta.CatalogEpisodesLoaded {
		for _, video := range meta.CatalogEpisodes {
			if kind == "series" && episode > 0 && (video.Season != season || video.Episode != episode) {
				continue
			}
			sourceMeta, ok := store.Get(video.TorrentID)
			if !ok {
				debuglog.Printf("[server] catalog torrent metadata expired for %q", video.TorrentID)
				continue
			}
			sourceName := sourceMeta.CatalogName
			if sourceName == "" {
				sourceName = meta.CatalogName
			}
			appendFileStream(video.TorrentID, sourceName, video.FileIndex, video.Title, video.Size, sourceMeta.Freeleech, sourceMeta.DubbedLatvian, sourceMeta.SubtitleOnly)
		}
		writeJSON(w, 200, map[string]any{"streams": streams})
		return
	}
	for _, sourceID := range torrentIDs {
		sourceMeta, ok := store.Get(sourceID)
		if !ok {
			debuglog.Printf("[server] catalog torrent metadata expired for %q", sourceID)
			continue
		}
		sourceName := sourceMeta.CatalogName
		if sourceName == "" {
			sourceName = meta.CatalogName
		}
		files, err := s.bt.ListCatalogVideoFiles(r.Context(), sourceID)
		if err != nil {
			debuglog.Printf("[server] failed listing files for catalog torrent %q: %v", sourceID, err)
			continue
		}
		for _, file := range files {
			if kind == "series" && !catalogFileMatchesEpisode(sourceName, file.Path, season, episode) {
				continue
			}
			appendFileStream(sourceID, sourceName, file.Index, file.Path, file.Size, sourceMeta.Freeleech, sourceMeta.DubbedLatvian, sourceMeta.SubtitleOnly)
		}
	}
	writeJSON(w, 200, map[string]any{"streams": streams})
}

func parseCatalogEpisodeID(id string) (string, int, int, bool) {
	parts := strings.Split(id, ":")
	if len(parts) == 1 {
		return id, 0, 0, true
	}
	if len(parts) != 3 || parts[0] == "" {
		return "", 0, 0, false
	}
	season, seasonErr := strconv.Atoi(parts[1])
	episode, episodeErr := strconv.Atoi(parts[2])
	if seasonErr != nil || episodeErr != nil || season < 0 || episode <= 0 {
		return "", 0, 0, false
	}
	return parts[0], season, episode, true
}

func catalogFileMatchesEpisode(releaseTitle, filePath string, season, episode int) bool {
	if episode <= 0 {
		return true
	}
	fileMarkers := seriesmarker.Parse(filePath)
	releaseMarkers := seriesmarker.Parse(releaseTitle)
	if len(fileMarkers.Episodes) > 0 {
		if !fileMarkers.Matches(0, episode) {
			return false
		}
		if len(fileMarkers.Seasons) > 0 {
			return fileMarkers.Matches(season, episode)
		}
		if len(releaseMarkers.Seasons) > 0 {
			return releaseMarkers.Matches(season, 0)
		}
		return true
	}
	if len(releaseMarkers.Episodes) > 0 {
		return releaseMarkers.Matches(season, episode)
	}
	return len(releaseMarkers.Seasons) == 0 || releaseMarkers.Matches(season, 0)
}

func (s *Server) handleStreamList(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("config")
	kind := r.PathValue("type")
	idPath := strings.TrimSuffix(r.PathValue("id"), ".json")
	debuglog.Printf("[server] stream request type=%q id=%q", kind, idPath)

	cfg, err := config.Decode(raw)
	if err == nil {
		cfg, err = config.Validate(cfg)
	}
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid_config", "detail": err.Error()})
		return
	}
	s.SetMaxConcurrent(cfg.MaxConcurrentTorrents)
	if strings.HasPrefix(idPath, catalogItemIDPrefix) {
		catalogID := strings.TrimPrefix(idPath, catalogItemIDPrefix)
		season, episode := 0, 0
		if kind == "series" {
			var validID bool
			catalogID, season, episode, validID = parseCatalogEpisodeID(catalogID)
			if !validID {
				debuglog.Printf("[server] invalid catalog series ID %q", idPath)
				writeJSON(w, 200, map[string]any{"streams": []any{}})
				return
			}
		}
		s.handleCatalogItemStreams(w, r, raw, catalogID, kind, season, episode, cfg)
		return
	}

	meta, err := tmdb.Resolve(r.Context(), idPath, cfg.TMDBAPIKey)
	if err != nil {
		debuglog.Printf("[server] stream request type=%q id=%q: TMDB resolve failed: %v", kind, idPath, err)
		writeJSON(w, 200, map[string]any{"streams": []any{}})
		return
	}
	titles := tmdb.TitleVariants(meta)
	searchKind := kind
	if searchKind == "other" {
		searchKind = meta.Type
	}
	debuglog.Printf("[server] resolved type=%q id=%q season=%d episode=%d; searching titles=%q as=%q", kind, idPath, meta.Season, meta.Episode, titles, searchKind)
	results := jackett.Search(r.Context(), titles, meta, searchKind, cfg)
	debuglog.Printf("[server] Jackett returned %d results for type=%q id=%q", len(results), kind, idPath)

	filtered := filter.Filter(results, cfg)
	sorted := sorter.Sort(filtered, cfg.PreferredLanguage)
	if len(sorted) > cfg.MaxResults {
		for _, rr := range sorted[cfg.MaxResults:] {
			debuglog.Printf("[server] discard %q: result limit is %d", rr.TitleStr, cfg.MaxResults)
		}
		sorted = sorted[:cfg.MaxResults]
	}

	for _, rr := range sorted {
		store.Set(rr.TorrentID, store.TorrentMeta{
			TorrentURL:  rr.TorrentURL,
			MagnetURI:   rr.MagnetURI,
			Size:        rr.SizeBytes,
			Seeders:     rr.Seeders,
			InfoHash:    rr.InfoHash,
			Freeleech:   rr.Freeleech,
			ParsedTitle: rr.Parsed,
			Series:      searchKind == "series",
			Season:      meta.Season,
			Episode:     meta.Episode,
		})
	}

	base := strings.TrimRight(cfg.AddonPublicURL, "/")
	streams := make([]map[string]any, 0, len(sorted))
	for _, rr := range sorted {
		appendStream := func(name, description, streamURL string) {
			streams = append(streams, map[string]any{
				"name":        name,
				"description": description,
				"url":         streamURL,
				"behaviorHints": map[string]any{
					"notWebReady": true,
					"bingeGroup":  "jackstream",
				},
			})
		}
		appendStream(streamName(rr), streamDescription(rr), fmt.Sprintf("%s/stream/%s/%s/0", base, raw, rr.TorrentID))
	}

	writeJSON(w, 200, map[string]any{"streams": streams})
}

func streamName(r jackett.Result) string {
	p := r.Parsed
	parts := []string{}
	if r.Freeleech {
		parts = append(parts, "🆓 FREE")
	}
	if r.DubbedLatvian {
		parts = append(parts, "🇱🇻 DUBBED")
	}
	if r.SubtitleOnly {
		parts = append(parts, "💬 SUBTITLES")
	}
	if p.Quality != "" {
		parts = append(parts, p.Quality)
	}
	if p.HDR != "" {
		parts = append(parts, p.HDR)
	}
	q := strings.Join(parts, " ")
	if q == "" {
		q = "—"
	}
	return "🎬 Jackett\n" + q
}

func streamDescription(r jackett.Result) string {
	size := formatSize(r.SizeBytes)
	src := ""
	if r.Parsed.Source != "" {
		src = " • 🔵 " + r.Parsed.Source
	}
	aud := ""
	if r.Parsed.Audio != "" {
		aud = " • " + r.Parsed.Audio
	}
	codec := ""
	if r.Parsed.Codec != "" {
		codec = " • " + r.Parsed.Codec
	}
	free := ""
	if r.Freeleech {
		free = " • 🆓 FREELEECH"
	}
	language := ""
	if r.DubbedLatvian {
		language = " • 🇱🇻 LATVIAN DUBBED"
	} else if r.SubtitleOnly {
		language = " • 💬 SUBTITLES"
	}
	return fmt.Sprintf("%s\n👥 %d seeds • 💾 %s%s%s%s%s%s", r.TitleStr, r.Seeders, size, src, codec, aud, language, free)
}

func formatSize(bytes int64) string {
	if bytes <= 0 {
		return "?"
	}
	gb := float64(bytes) / (1 << 30)
	if gb >= 1 {
		return fmt.Sprintf("%.1f GB", gb)
	}
	mb := float64(bytes) / (1 << 20)
	return fmt.Sprintf("%.0f MB", mb)
}

func (s *Server) handleTestJackett(w http.ResponseWriter, r *http.Request) {
	u := r.URL.Query().Get("url")
	key := r.URL.Query().Get("key")
	if u == "" || key == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "missing url or key"})
		return
	}
	ok := jackett.Ping(r.Context(), u, key)
	writeJSON(w, 200, map[string]bool{"ok": ok})
}

func (s *Server) handleTestTMDB(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	if key == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "missing key"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET",
		"https://api.themoviedb.org/3/configuration?api_key="+key, nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		writeJSON(w, 200, map[string]bool{"ok": false})
		return
	}
	defer res.Body.Close()
	writeJSON(w, 200, map[string]bool{"ok": res.StatusCode < 300})
}

func (s *Server) handleConfigure(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(configureHTML)
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, "/configure", http.StatusFound)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

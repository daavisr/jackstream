package store

import (
	"time"

	"github.com/lborruto/jackstream/internal/cache"
	"github.com/lborruto/jackstream/internal/parser"
)

type TorrentMeta struct {
	TorrentURL            string
	MagnetURI             string
	Size                  int64
	Seeders               int
	InfoHash              string
	Freeleech             bool
	DubbedLatvian         bool
	SubtitleOnly          bool
	ParsedTitle           parser.Parsed
	Series                bool
	Season                int
	Episode               int
	CatalogItem           bool
	CatalogType           string
	CatalogName           string
	CatalogTorrents       []string
	CatalogEpisodes       []CatalogEpisode
	CatalogEpisodesLoaded bool
}

type CatalogEpisode struct {
	Season    int
	Episode   int
	TorrentID string
	FileIndex int
	Title     string
	Size      int64
}

const TTL = 2 * time.Hour

var store = cache.New[TorrentMeta](time.Now)

func Set(torrentID string, m TorrentMeta) {
	store.Set(torrentID, m, TTL)
}

func Get(torrentID string) (TorrentMeta, bool) {
	return store.Get(torrentID)
}

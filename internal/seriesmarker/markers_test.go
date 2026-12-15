package seriesmarker

import "testing"

func TestParseAndMatchMarkers(t *testing.T) {
	tests := []struct {
		name    string
		title   string
		season  int
		episode int
		want    bool
	}{
		{name: "detached compact marker", title: "Show.S05 E01", season: 5, episode: 1, want: true},
		{name: "dot separated compact marker", title: "Show.S05.E01", season: 5, episode: 1, want: true},
		{name: "episode list with repeated E", title: "Show.S05E12,E13", season: 5, episode: 13, want: true},
		{name: "episode list without repeated E", title: "Show.S05E12,13", season: 5, episode: 13, want: true},
		{name: "episode range", title: "Show.S05E12-14", season: 5, episode: 14, want: true},
		{name: "episode outside range", title: "Show.S05E12-14", season: 5, episode: 15, want: false},
		{name: "season range compact endpoint", title: "Show.S01-35.Pack", season: 5, episode: 1, want: true},
		{name: "named season and episode", title: "Show Season 5 Episode 1", season: 5, episode: 1, want: true},
		{name: "Slovenian named markers", title: "Show Sezona 5 Serija 1", season: 5, episode: 1, want: true},
		{name: "suffix named markers", title: "Show 5. sezona, 1. serija", season: 5, episode: 1, want: true},
		{name: "suffix named ranges", title: "Show 5.-7. sezona, 12.-14. serija", season: 6, episode: 13, want: true},
		{name: "named episode range without season", title: "Show Episode 12-14", season: 5, episode: 14, want: true},
		{name: "named episode mismatch", title: "Show 12. serija", season: 5, episode: 13, want: false},
		{name: "named season mismatch", title: "Show Season 4 Episode 1", season: 5, episode: 1, want: false},
		{name: "unmarked release remains eligible", title: "Show 1080p", season: 5, episode: 1, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			markers := Parse(tt.title)
			if got := markers.Matches(tt.season, tt.episode); got != tt.want {
				t.Errorf("Parse(%q).Matches(%d, %d) = %t, want %t", tt.title, tt.season, tt.episode, got, tt.want)
			}
		})
	}
}

func TestEpisodeFilenameMatching(t *testing.T) {
	tests := []struct {
		name    string
		title   string
		season  int
		episode int
		want    bool
	}{
		{name: "detached marker", title: "Show.S05 E01.mkv", season: 5, episode: 1, want: true},
		{name: "multiple episodes", title: "Show.S05E12,13.mkv", season: 5, episode: 13, want: true},
		{name: "episode range", title: "Show Season 5 Episode 12-14.mkv", season: 5, episode: 14, want: true},
		{name: "named suffix marker", title: "Show 5. sezona 12. serija.mkv", season: 5, episode: 12, want: true},
		{name: "wrong season", title: "Show Season 4 Episode 12.mkv", season: 5, episode: 12, want: false},
		{name: "episode only", title: "Show Episode 12.mkv", season: 5, episode: 12, want: true},
		{name: "no episode marker", title: "Show Season 5.mkv", season: 5, episode: 12, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Parse(tt.title).MatchesEpisodeFile(tt.season, tt.episode); got != tt.want {
				t.Errorf("Parse(%q).MatchesEpisodeFile(%d, %d) = %t, want %t", tt.title, tt.season, tt.episode, got, tt.want)
			}
		})
	}
}
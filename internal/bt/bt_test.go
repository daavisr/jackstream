package bt

import "testing"

func TestMatchesEpisodeFilename(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{name: "Example.Show.S02E05.mkv", want: true},
		{name: "example_show_s02e05_1080p.mkv", want: true},
		{name: "Example.Show.S02E06.mkv", want: false},
		{name: "Example.Show.S01E05.mkv", want: false},
		{name: "Example.Show.S1E1.mkv", want: false},
		{name: "Example.Show.S02E050.mkv", want: false},
		{name: "Example.Show.S02.mkv", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := matchesEpisodeFilename(tt.name, 2, 5); got != tt.want {
				t.Errorf("matchesEpisodeFilename(%q, 2, 5) = %t, want %t", tt.name, got, tt.want)
			}
		})
	}
}

func TestMatchesEpisodeFilenameNumberPadding(t *testing.T) {
	for _, name := range []string{
		"Example.Show.S1E1.mkv",
		"Example.Show.S01e1.mkv",
		"Example.Show.S1E01.mkv",
	} {
		t.Run(name, func(t *testing.T) {
			if !matchesEpisodeFilename(name, 1, 1) {
				t.Errorf("matchesEpisodeFilename(%q, 1, 1) = false, want true", name)
			}
		})
	}
}
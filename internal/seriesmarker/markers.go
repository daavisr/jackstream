package seriesmarker

import (
	"regexp"
	"strconv"
)

type NumberRange struct {
	Start int
	End   int
}

type Markers struct {
	Seasons  []NumberRange
	Episodes []NumberRange
}

var (
	shortEpisodeRe      = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])S(\d{1,2})[\s.]*E(\d+)((?:\s*-\s*E?\s*\d+|\s*,\s*E?\s*\d+)*)`)
	episodeTailRe       = regexp.MustCompile(`(?i)(?:-\s*E?\s*(\d+)|,\s*E?\s*(\d+))`)
	shortSeasonRe       = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])S(\d{1,2})(?:\s*-\s*S?(\d{1,2}))?`)
	seasonPrefixRe      = regexp.MustCompile(`(?i)\b(?:season|sezona)\s+(\d+)(?:\s*[-–]\s*(\d+))?`)
	seasonSuffixRe      = regexp.MustCompile(`(?i)\b(\d+)\s*\.\s*(?:-\s*(\d+)\s*\.\s*)?(?:season|sezona)\b`)
	episodePrefixRe     = regexp.MustCompile(`(?i)\b(?:episode|serija)\s+(\d+)(?:\s*[-–]\s*(\d+))?`)
	episodeSuffixRe     = regexp.MustCompile(`(?i)\b(\d+)\s*\.\s*(?:-\s*(\d+)\s*\.\s*)?(?:episode|serija)\b`)
)

func number(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func numberRange(start, end string) NumberRange {
	a := number(start)
	b := a
	if end != "" {
		b = number(end)
	}
	if b < a {
		a, b = b, a
	}
	return NumberRange{Start: a, End: b}
}

func addRanges(dst *[]NumberRange, re *regexp.Regexp, title string) {
	for _, match := range re.FindAllStringSubmatch(title, -1) {
		*dst = append(*dst, numberRange(match[1], match[2]))
	}
}

func containsAny(ranges []NumberRange, value int) bool {
	for _, r := range ranges {
		if value >= r.Start && value <= r.End {
			return true
		}
	}
	return false
}

func Parse(title string) Markers {
	var markers Markers
	episodeMatches := shortEpisodeRe.FindAllStringSubmatchIndex(title, -1)
	for _, match := range episodeMatches {
		markers.Seasons = append(markers.Seasons, numberRange(title[match[2]:match[3]], ""))
		markers.Episodes = append(markers.Episodes, numberRange(title[match[4]:match[5]], ""))
		for _, tail := range episodeTailRe.FindAllStringSubmatch(title[match[6]:match[7]], -1) {
			end := tail[1]
			if end == "" {
				end = tail[2]
				markers.Episodes = append(markers.Episodes, numberRange(end, ""))
			} else {
				last := markers.Episodes[len(markers.Episodes)-1]
				last.End = number(end)
				if last.End < last.Start {
					last.Start, last.End = last.End, last.Start
				}
				markers.Episodes[len(markers.Episodes)-1] = last
			}
		}
	}

	for _, match := range shortSeasonRe.FindAllStringSubmatchIndex(title, -1) {
		isEpisodeSeason := false
		for _, episodeMatch := range episodeMatches {
			if match[0] < episodeMatch[1] && match[1] > episodeMatch[0] {
				isEpisodeSeason = true
				break
			}
		}
		if !isEpisodeSeason {
			markers.Seasons = append(markers.Seasons, numberRange(title[match[2]:match[3]], capture(title, match[4], match[5])))
		}
	}
	addRanges(&markers.Seasons, seasonPrefixRe, title)
	addRanges(&markers.Seasons, seasonSuffixRe, title)
	addRanges(&markers.Episodes, episodePrefixRe, title)
	addRanges(&markers.Episodes, episodeSuffixRe, title)
	return markers
}

func capture(s string, start, end int) string {
	if start < 0 || end < 0 {
		return ""
	}
	return s[start:end]
}

func (m Markers) Matches(season, episode int) bool {
	if season > 0 && len(m.Seasons) > 0 && !containsAny(m.Seasons, season) {
		return false
	}
	if episode > 0 && len(m.Episodes) > 0 && !containsAny(m.Episodes, episode) {
		return false
	}
	return true
}

func (m Markers) MatchesEpisodeFile(season, episode int) bool {
	return len(m.Episodes) > 0 && m.Matches(season, episode)
}
package media

import "testing"

func TestCleanTitle(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"year cuts at year", "The.Dark.Knight.2008.1080p.BluRay.x264", "The Dark Knight"},
		{"episode keeps code", "Breaking.Bad.S03E07.720p", "Breaking Bad S03E07"},
		{"no year no episode", "some.movie.name", "Some Movie Name"},
		{"lowercase episode normalises", "show.s01e02.web", "Show S01E02"},
		{"trailing dot trimmed", "Movie.2010.", "Movie"},
		{"already clean", "Casablanca 1942", "Casablanca"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := cleanTitle(c.in)
			if got != c.want {
				t.Fatalf("cleanTitle(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestEpisodeCode(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"standard code", "Breaking.Bad.S03E07.720p.mkv", "S03E07"},
		{"short lowercase code pads digits", "show.s1e2.mp4", "S01E02"},
		{"separator between season and episode", "Show S01 E02.mkv", "S01E02"},
		{"no separator before code", "ShowS02E05.mkv", "S02E05"},
		{"three-digit episode", "Anime.S01E105.mkv", "S01E105"},
		{"multi-episode file uses first", "Show.S01E02E03.mkv", "S01E02"},
		{"season by episode form", "Show.1x02.HDTV.avi", "S01E02"},
		{"season by episode at start", "3x14 - Title.mp4", "S03E14"},
		{"movie with year", "The.Dark.Knight.2008.1080p.BluRay.x264.mkv", ""},
		{"resolution is not an episode", "Clip.1920x1080.mp4", ""},
		{"audio and codec are not an episode", "Movie.DD5.1x264.mkv", ""},
		{"plain name", "Casablanca.mp4", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := EpisodeCode(c.in); got != c.want {
				t.Fatalf("EpisodeCode(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

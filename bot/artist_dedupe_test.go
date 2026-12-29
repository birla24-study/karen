package main

import (
	"main/utils/ampapi"
	"testing"
)

func TestSortAndDedupeArtistReleases(t *testing.T) {
	items := []ampapi.ArtistSectionItem{
		// Exact ID duplicate — kept once.
		{ID: "1", ArtistName: "Artist", Name: "ExactID", ReleaseDate: "2020-01-01", TrackCount: 1},
		{ID: "1", ArtistName: "Artist", Name: "ExactID", ReleaseDate: "2020-01-01", TrackCount: 1},

		// ContentRating: explicit > unrated > clean.
		{ID: "r-clean", ArtistName: "Artist", Name: "Rated Single", ReleaseDate: "2021-01-01", TrackCount: 1, ContentRating: "clean", AudioTraits: []string{"hi-res-lossless"}},
		{ID: "r-unrated", ArtistName: "Artist", Name: "Rated Single", ReleaseDate: "2021-01-01", TrackCount: 1, ContentRating: "", AudioTraits: []string{"hi-res-lossless"}},
		{ID: "r-explicit", ArtistName: "artist", Name: "  rated  single ", ReleaseDate: "2020-05-01", TrackCount: 1, ContentRating: "explicit", AudioTraits: []string{"lossy-stereo"}},

		// AudioTraits: hi-res-lossless > lossless+atmos > lossless > atmos > lossy-stereo.
		{ID: "a-lossy", ArtistName: "Artist", Name: "Quality Single", ReleaseDate: "2022-01-01", TrackCount: 1, AudioTraits: []string{"lossy-stereo"}},
		{ID: "a-lossless", ArtistName: "Artist", Name: "Quality Single", ReleaseDate: "2022-01-01", TrackCount: 1, AudioTraits: []string{"lossless"}},
		{ID: "a-hires", ArtistName: "Artist", Name: "Quality Single", ReleaseDate: "2022-01-01", TrackCount: 1, AudioTraits: []string{"hi-res-lossless"}},
		{ID: "a-lossless-atmos", ArtistName: "Artist", Name: "Quality Single", ReleaseDate: "2022-01-01", TrackCount: 1, AudioTraits: []string{"lossless", "atmos"}},

		// TrackCount: higher wins.
		{ID: "t-1", ArtistName: "Artist", Name: "Tracks Single", ReleaseDate: "2023-01-01", TrackCount: 1, AudioTraits: []string{"lossless"}},
		{ID: "t-3", ArtistName: "Artist", Name: "Tracks Single", ReleaseDate: "2023-01-01", TrackCount: 3, AudioTraits: []string{"lossless"}},

		// Artwork pixel area: larger wins.
		{ID: "w-small", ArtistName: "Artist", Name: "Art Single", ReleaseDate: "2024-01-01", TrackCount: 1, AudioTraits: []string{"lossless"}, ArtworkWidth: 1600, ArtworkHeight: 1600},
		{ID: "w-big", ArtistName: "Artist", Name: "Art Single", ReleaseDate: "2024-01-01", TrackCount: 1, AudioTraits: []string{"lossless"}, ArtworkWidth: 3000, ArtworkHeight: 3000},

		// ReleaseDate: newest wins (dated beats undated).
		{ID: "d-undated", ArtistName: "Artist", Name: "Date Single", ReleaseDate: "", TrackCount: 1, AudioTraits: []string{"lossless"}, ArtworkWidth: 3000, ArtworkHeight: 3000},
		{ID: "d-old", ArtistName: "Artist", Name: "Date Single", ReleaseDate: "2020-01-01", TrackCount: 1, AudioTraits: []string{"lossless"}, ArtworkWidth: 3000, ArtworkHeight: 3000},
		{ID: "d-new", ArtistName: "Artist", Name: "Date Single", ReleaseDate: "2025-01-01", TrackCount: 1, AudioTraits: []string{"lossless"}, ArtworkWidth: 3000, ArtworkHeight: 3000},

		// Final tie-break: smaller ID wins.
		{ID: "z-200", ArtistName: "Artist", Name: "Tie Single", ReleaseDate: "2025-06-01", TrackCount: 1, AudioTraits: []string{"lossless"}, ArtworkWidth: 3000, ArtworkHeight: 3000},
		{ID: "z-100", ArtistName: "Artist", Name: "Tie Single", ReleaseDate: "2025-06-01", TrackCount: 1, AudioTraits: []string{"lossless"}, ArtworkWidth: 3000, ArtworkHeight: 3000},

		// Different ArtistName with same title — both kept.
		{ID: "diff-a", ArtistName: "Artist One", Name: "Shared Title", ReleaseDate: "2025-07-01", TrackCount: 1},
		{ID: "diff-b", ArtistName: "Artist Two", Name: "Shared Title", ReleaseDate: "2025-07-01", TrackCount: 1},
	}

	got := sortAndDedupeArtistReleases(items)
	wantIDs := []string{
		"1",
		"r-explicit",
		"a-hires",
		"t-3",
		"w-big",
		"d-new",
		"z-100",
		"diff-a",
		"diff-b",
	}
	if len(got) != len(wantIDs) {
		t.Fatalf("got %d releases (%v), want %d (%v)", len(got), releaseIDs(got), len(wantIDs), wantIDs)
	}
	for i, want := range wantIDs {
		if got[i].ID != want {
			t.Errorf("index %d: got ID %q, want %q (all: %v)", i, got[i].ID, want, releaseIDs(got))
		}
	}
}

func TestAudioTraitsRank(t *testing.T) {
	cases := []struct {
		name   string
		traits []string
		want   int
	}{
		{"empty", nil, 0},
		{"lossy", []string{"lossy-stereo"}, 10},
		{"atmos", []string{"atmos", "lossy-stereo"}, 20},
		{"spatial", []string{"spatial"}, 20},
		{"lossless", []string{"lossless", "lossy-stereo"}, 30},
		{"lossless_atmos", []string{"lossless", "atmos"}, 31},
		{"hires", []string{"hi-res-lossless", "lossless"}, 40},
		{"hires_atmos", []string{"hi-res-lossless", "lossless", "atmos"}, 41},
	}
	for _, tc := range cases {
		if got := audioTraitsRank(tc.traits); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestContentRatingRank(t *testing.T) {
	if contentRatingRank("explicit") <= contentRatingRank("") {
		t.Error("expected explicit > unrated")
	}
	if contentRatingRank("") <= contentRatingRank("clean") {
		t.Error("expected unrated > clean")
	}
	if contentRatingRank("EXPLICIT") != 2 || contentRatingRank("CLEAN") != 0 {
		t.Error("expected case-insensitive rating ranking")
	}
}

func releaseIDs(items []ampapi.ArtistSectionItem) []string {
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	return ids
}

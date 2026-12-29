package ampapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// GetArtistName fetches just an artist's display name from the catalog. Best-effort:
// returns "" on any failure, so callers fall back to a generic label.
func GetArtistName(storefront, artistID, language, token string) string {
	if token == "" || artistID == "" {
		return ""
	}
	req, err := http.NewRequest("GET", fmt.Sprintf("https://amp-api.music.apple.com/v1/catalog/%s/artists/%s", storefront, artistID), nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token))
	req.Header.Set("Origin", "https://music.apple.com")
	q := url.Values{}
	q.Set("l", language)
	req.URL.RawQuery = q.Encode()
	do, err := httpClient.Do(req)
	if err != nil {
		return ""
	}
	defer do.Body.Close()
	if do.StatusCode != http.StatusOK {
		return ""
	}
	var obj struct {
		Data []struct {
			Attributes struct {
				Name string `json:"name"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.NewDecoder(do.Body).Decode(&obj); err != nil || len(obj.Data) == 0 {
		return ""
	}
	return obj.Data[0].Attributes.Name
}

// ArtistAlbum is the slimmed-down view of one release in an artist's `albums`
// relationship — just the fields /check needs to categorize releases and tally
// tracks. Apple returns trackCount/isSingle/isCompilation right here, so the
// whole discography can be counted from the (paginated) list with no per-album
// tracklist fetch.
type ArtistAlbum struct {
	ID            string
	Name          string
	ArtistName    string
	ReleaseDate   string
	TrackCount    int
	IsSingle      bool
	IsCompilation bool
	GenreNames    []string
	AudioTraits   []string
	ContentRating string
}

// artistAlbumsPage mirrors the shape of /artists/{id}/albums (only the fields we
// consume). Kept local so the public ArtistAlbum stays decoupled from the wire
// format.
type artistAlbumsPage struct {
	Next string `json:"next"`
	Data []struct {
		ID         string `json:"id"`
		Attributes struct {
			Name          string   `json:"name"`
			ArtistName    string   `json:"artistName"`
			ReleaseDate   string   `json:"releaseDate"`
			TrackCount    int      `json:"trackCount"`
			IsSingle      bool     `json:"isSingle"`
			IsCompilation bool     `json:"isCompilation"`
			GenreNames    []string `json:"genreNames"`
			AudioTraits   []string `json:"audioTraits"`
			ContentRating string   `json:"contentRating"`
		} `json:"attributes"`
	} `json:"data"`
}

func artistRequest(rawURL, token string) (*http.Request, error) {
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token))
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/91.0.4472.124 Safari/537.36")
	req.Header.Set("Origin", "https://music.apple.com")
	return req, nil
}

// artistNextURL resolves Apple's pagination cursor (`next`) to a full URL,
// preserving the requested language parameter when present.
func artistNextURL(next, language string) string {
	next = strings.TrimSpace(next)
	if next == "" {
		return ""
	}
	fullURL := next
	if !strings.HasPrefix(fullURL, "http://") && !strings.HasPrefix(fullURL, "https://") {
		if !strings.HasPrefix(fullURL, "/") {
			fullURL = "/" + fullURL
		}
		fullURL = "https://amp-api.music.apple.com" + fullURL
	}
	if language != "" {
		if u, err := url.Parse(fullURL); err == nil {
			q := u.Query()
			if q.Get("l") == "" {
				q.Set("l", language)
				u.RawQuery = q.Encode()
				fullURL = u.String()
			}
		}
	}
	return fullURL
}

// GetArtistAlbums paginates the full `albums` relationship for an artist,
// following Apple's `next` cursor until exhausted. Returns every release with
// the attributes /check needs to categorize and tally it.
func GetArtistAlbums(storefront, artistID, language, token string) ([]ArtistAlbum, error) {
	var err error
	if token == "" {
		if token, err = GetToken(); err != nil {
			return nil, err
		}
	}

	var albums []ArtistAlbum
	q := url.Values{}
	q.Set("limit", "100")
	if language != "" {
		q.Set("l", language)
	}
	nextURL := fmt.Sprintf("https://amp-api.music.apple.com/v1/catalog/%s/artists/%s/albums?%s", storefront, artistID, q.Encode())
	for nextURL != "" {
		req, err := artistRequest(nextURL, token)
		if err != nil {
			return nil, err
		}

		do, err := httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		if do.StatusCode != http.StatusOK {
			do.Body.Close()
			return nil, StatusError(do)
		}
		page := new(artistAlbumsPage)
		if err := json.NewDecoder(do.Body).Decode(page); err != nil {
			do.Body.Close()
			return nil, err
		}
		do.Body.Close()

		for _, d := range page.Data {
			albums = append(albums, ArtistAlbum{
				ID:            d.ID,
				Name:          d.Attributes.Name,
				ArtistName:    d.Attributes.ArtistName,
				ReleaseDate:   d.Attributes.ReleaseDate,
				TrackCount:    d.Attributes.TrackCount,
				IsSingle:      d.Attributes.IsSingle,
				IsCompilation: d.Attributes.IsCompilation,
				GenreNames:    d.Attributes.GenreNames,
				AudioTraits:   d.Attributes.AudioTraits,
				ContentRating: d.Attributes.ContentRating,
			})
		}
		nextURL = artistNextURL(page.Next, language)
	}
	return albums, nil
}

// ArtistSectionItem is one entry (album or music video) in an artist section
// listing. Album-only fields remain zero-valued for music videos.
type ArtistSectionItem struct {
	ID            string
	Name          string
	ArtistName    string
	ReleaseDate   string
	TrackCount    int
	IsSingle      bool
	IsCompilation bool
	ContentRating string
	AudioTraits   []string
	ArtworkWidth  int
	ArtworkHeight int
}

// ListArtistSection paginates any artist relationship or view (e.g. "albums",
// "view/full-albums", "view/featured-albums", "view/compilation-albums",
// "view/singles", "music-videos") and returns its items in
// the order Apple serves them. apiPath is appended to /artists/{id}/ verbatim,
// so callers pass either a relationship name or a "view/<name>" path.
func ListArtistSection(storefront, artistID, apiPath, language, token string) ([]ArtistSectionItem, error) {
	var err error
	if token == "" {
		if token, err = GetToken(); err != nil {
			return nil, err
		}
	}

	var items []ArtistSectionItem
	q := url.Values{}
	q.Set("limit", "100")
	if language != "" {
		q.Set("l", language)
	}
	nextURL := fmt.Sprintf("https://amp-api.music.apple.com/v1/catalog/%s/artists/%s/%s?%s", storefront, artistID, apiPath, q.Encode())
	for nextURL != "" {
		req, err := artistRequest(nextURL, token)
		if err != nil {
			return nil, err
		}

		do, err := httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		if do.StatusCode != http.StatusOK {
			do.Body.Close()
			return nil, StatusError(do)
		}
		page := new(struct {
			Next string `json:"next"`
			Data []struct {
				ID         string `json:"id"`
				Attributes struct {
					Name          string   `json:"name"`
					ArtistName    string   `json:"artistName"`
					ReleaseDate   string   `json:"releaseDate"`
					TrackCount    int      `json:"trackCount"`
					IsSingle      bool     `json:"isSingle"`
					IsCompilation bool     `json:"isCompilation"`
					ContentRating string   `json:"contentRating"`
					AudioTraits   []string `json:"audioTraits"`
					Artwork       struct {
						Width  int `json:"width"`
						Height int `json:"height"`
					} `json:"artwork"`
				} `json:"attributes"`
			} `json:"data"`
		})
		if err := json.NewDecoder(do.Body).Decode(page); err != nil {
			do.Body.Close()
			return nil, err
		}
		do.Body.Close()

		for _, d := range page.Data {
			items = append(items, ArtistSectionItem{
				ID:            d.ID,
				Name:          d.Attributes.Name,
				ArtistName:    d.Attributes.ArtistName,
				ReleaseDate:   d.Attributes.ReleaseDate,
				TrackCount:    d.Attributes.TrackCount,
				IsSingle:      d.Attributes.IsSingle,
				IsCompilation: d.Attributes.IsCompilation,
				ContentRating: d.Attributes.ContentRating,
				AudioTraits:   d.Attributes.AudioTraits,
				ArtworkWidth:  d.Attributes.Artwork.Width,
				ArtworkHeight: d.Attributes.Artwork.Height,
			})
		}
		nextURL = artistNextURL(page.Next, language)
	}
	return items, nil
}

// CountArtistRelationship paginates a count-only relationship/view on an artist
// (e.g. "music-videos", "playlists", "view/appears-on-albums") and returns the
// total number of items. A non-200 response or transport error yields (0, err)
// — callers that treat a missing bucket as "0 of those" can simply ignore the
// error, since not every artist/storefront exposes every relationship.
func CountArtistRelationship(storefront, artistID, relationship, language, token string) (int, error) {
	var err error
	if token == "" {
		if token, err = GetToken(); err != nil {
			return 0, err
		}
	}

	total := 0
	q := url.Values{}
	q.Set("limit", "100")
	if language != "" {
		q.Set("l", language)
	}
	nextURL := fmt.Sprintf("https://amp-api.music.apple.com/v1/catalog/%s/artists/%s/%s?%s", storefront, artistID, relationship, q.Encode())
	for nextURL != "" {
		req, err := artistRequest(nextURL, token)
		if err != nil {
			return total, err
		}

		do, err := httpClient.Do(req)
		if err != nil {
			return total, err
		}
		if do.StatusCode != http.StatusOK {
			do.Body.Close()
			return total, StatusError(do)
		}
		// Only the cursor + item count matter here.
		page := new(struct {
			Next string            `json:"next"`
			Data []json.RawMessage `json:"data"`
		})
		if err := json.NewDecoder(do.Body).Decode(page); err != nil {
			do.Body.Close()
			return total, err
		}
		do.Body.Close()

		total += len(page.Data)
		nextURL = artistNextURL(page.Next, language)
	}
	return total, nil
}

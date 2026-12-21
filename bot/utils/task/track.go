package task

import (
	"main/utils/ampapi"
)

type Track struct {
	ID         string
	Type       string
	Name       string
	Storefront string
	Language   string

	SaveDir    string
	SaveName   string
	SavePath   string
	Codec      string
	TaskNum    int
	TaskTotal  int
	M3u8       string
	WebM3u8    string
	DeviceM3u8 string
	Quality    string
	CoverPath  string
	LyricsSync string // "line" | "none"

	WorkerID string // decryption worker label shown on the live status board

	Resp         ampapi.TrackRespData
	PreType      string // 上级类型 专辑或者歌单
	PreID        string // 上级ID
	DiscTotal    int
	AlbumData    ampapi.AlbumRespData
	PlaylistData ampapi.PlaylistRespData
}

func (t *Track) GetAlbumData(token string) error {
	var err error
	resp, err := ampapi.GetAlbumRespByHref(t.Resp.Href, t.Language, token)
	if err != nil {
		return err
	}
	if len(resp.Data) > 0 {
		t.AlbumData = resp.Data[0]
		trackCount := len(resp.Data[0].Relationships.Tracks.Data)
		if trackCount > 0 {
			t.DiscTotal = resp.Data[0].Relationships.Tracks.Data[trackCount-1].Attributes.DiscNumber
		}
	}

	return nil
}

package lyrics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/beevik/etree"
)

var lyricsHTTPClient = &http.Client{Timeout: 30 * time.Second}

type SongLyrics struct {
	Data []struct {
		Id         string `json:"id"`
		Type       string `json:"type"`
		Attributes struct {
			Ttml       string `json:"ttml"`
			TtmlLocalizations       string `json:"ttmlLocalizations"`
			PlayParams struct {
				Id          string `json:"id"`
				Kind        string `json:"kind"`
				CatalogId   string `json:"catalogId"`
				DisplayType int    `json:"displayType"`
			} `json:"playParams"`
		} `json:"attributes"`
	} `json:"data"`
}

// Fetch resolves synchronized lyrics by querying the preferred provider
// (LRCLIB by default) and falling back to the secondary provider (NetEase).
func Fetch(ctx context.Context, req Request) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	if req.Provider == "netease" {
		neRes, neErr := retryTransientLyrics(ctx, func() (*Result, error) {
			return fetchNetEase(ctx, req)
		})
		if neErr == nil && neRes != nil && neRes.LRC != "" {
			return neRes, nil
		}
		return nil, fmt.Errorf("no lyrics found on netease (%v)", neErr)
	}

	// Default: LRCLIB primary (sentence-by-sentence synced lyrics)
	res, err := retryTransientLyrics(ctx, func() (*Result, error) {
		return fetchLRCLIB(ctx, req)
	})
	if err == nil && res != nil {
		if res.Instrumental {
			return res, nil
		}
		if res.LRC != "" {
			return res, nil
		}
	}

	// Secondary fallback: NetEase Cloud Music
	neRes, neErr := retryTransientLyrics(ctx, func() (*Result, error) {
		return fetchNetEase(ctx, req)
	})
	if neErr == nil && neRes != nil && neRes.LRC != "" {
		return neRes, nil
	}

	return nil, fmt.Errorf("no lyrics found (lrclib: %v; netease: %v)", err, neErr)
}


func isTransientLyricsErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "timeout") ||
		strings.Contains(s, "connection reset") ||
		strings.Contains(s, "eof") ||
		strings.Contains(s, "429") ||
		strings.Contains(s, "500") ||
		strings.Contains(s, "502") ||
		strings.Contains(s, "503") ||
		strings.Contains(s, "504")
}

func retryTransientLyrics(ctx context.Context, fn func() (*Result, error)) (*Result, error) {
	res, err := fn()
	if err == nil || ctx.Err() != nil || !isTransientLyricsErr(err) {
		return res, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(300 * time.Millisecond):
	}
	return fn()
}

func Get(storefront, songId, lrcType, language, lrcFormat, token, mediaUserToken string) (string, error) {
	if len(mediaUserToken) < 50 {
		return "", errors.New("MediaUserToken not set")
	}

	ttml, err := getSongLyrics(songId, storefront, token, mediaUserToken, lrcType, language)
	if err != nil {
		return "", err
	}

	if lrcFormat == "ttml" {
		return ttml, nil
	}

	lrc, err := TtmlToLrc(ttml)
	if err != nil {
		return "", err
	}

	return lrc, nil
}

func getSongLyrics(songId string, storefront string, token string, userToken string, lrcType string, language string) (string, error) {
	req, err := http.NewRequest("GET",
		fmt.Sprintf("https://amp-api.music.apple.com/v1/catalog/%s/songs/%s/%s?l=%s&extend=ttmlLocalizations", storefront, songId, lrcType, language), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Origin", "https://music.apple.com")
	req.Header.Set("Referer", "https://music.apple.com/")
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token))
	cookie := http.Cookie{Name: "media-user-token", Value: userToken}
	req.AddCookie(&cookie)
	do, err := lyricsHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer do.Body.Close()
	if do.StatusCode != http.StatusOK {
		return "", fmt.Errorf("lyrics request failed: HTTP %d", do.StatusCode)
	}
	obj := new(SongLyrics)
	if err := json.NewDecoder(do.Body).Decode(&obj); err != nil {
		return "", err
	}
	if len(obj.Data) > 0 {
		if len(obj.Data[0].Attributes.Ttml) > 0 {
			return obj.Data[0].Attributes.Ttml, nil
		}
		return obj.Data[0].Attributes.TtmlLocalizations, nil
	} else {
		return "", errors.New("failed to get lyrics")
	}
}

// Use for detect if lyrics have CJK, will be replaced by transliteration if exist.
func containsCJK(s string) bool {
	for _, r := range s {
		if (r >= 0x1100 && r <= 0x11FF)    || // Hangul Jamo
			(r >= 0x2E80 && r <= 0x2EFF)   || // CJK Radicals Supplement
			(r >= 0x2F00 && r <= 0x2FDF)   || // Kangxi Radicals
			(r >= 0x2FF0 && r <= 0x2FFF)   || // Ideographic Description Characters
			(r >= 0x3000 && r <= 0x303F)   || // CJK Symbols and Punctuation
			(r >= 0x3040 && r <= 0x309F)   || // Hiragana
			(r >= 0x30A0 && r <= 0x30FF)   || // Katakana
			(r >= 0x3130 && r <= 0x318F)   || // Hangul Compatibility Jamo
			(r >= 0x31C0 && r <= 0x31EF)   || // CJK Strokes
			(r >= 0x31F0 && r <= 0x31FF)   || // Katakana Phonetic Extensions
			(r >= 0x3200 && r <= 0x32FF)   || // Enclosed CJK Letters and Months
			(r >= 0x3300 && r <= 0x33FF)   || // CJK Compatibility
			(r >= 0x3400 && r <= 0x4DBF)   || // CJK Unified Ideographs Extension A
			(r >= 0x4E00 && r <= 0x9FFF)   || // CJK Unified Ideographs
			(r >= 0xA960 && r <= 0xA97F)   || // Hangul Jamo Extended-A
			(r >= 0xAC00 && r <= 0xD7AF)   || // Hangul Syllables
			(r >= 0xD7B0 && r <= 0xD7FF)   || // Hangul Jamo Extended-B
			(r >= 0xF900 && r <= 0xFAFF)   || // CJK Compatibility Ideographs
			(r >= 0xFE30 && r <= 0xFE4F)   || // CJK Compatibility Forms
			(r >= 0xFF65 && r <= 0xFF9F)   || // Halfwidth Katakana
			(r >= 0xFFA0 && r <= 0xFFDC)   || // Halfwidth Jamo
			(r >= 0x1AFF0 && r <= 0x1AFFF) || // Kana Extended-B
			(r >= 0x1B000 && r <= 0x1B0FF) || // Kana Supplement
			(r >= 0x1B100 && r <= 0x1B12F) || // Kana Extended-A
			(r >= 0x1B130 && r <= 0x1B16F) || // Small Kana Extension
			(r >= 0x1F200 && r <= 0x1F2FF) || // Enclosed Ideographic Supplement
			(r >= 0x20000 && r <= 0x2A6DF) || // CJK Unified Ideographs Extension B
			(r >= 0x2A700 && r <= 0x2B73F) || // CJK Unified Ideographs Extension C
			(r >= 0x2B740 && r <= 0x2B81F) || // CJK Unified Ideographs Extension D
			(r >= 0x2B820 && r <= 0x2CEAF) || // CJK Unified Ideographs Extension E
			(r >= 0x2CEB0 && r <= 0x2EBEF) || // CJK Unified Ideographs Extension F
			(r >= 0x2EBF0 && r <= 0x2EE5F) || // CJK Unified Ideographs Extension I
			(r >= 0x2F800 && r <= 0x2FA1F) || // CJK Compatibility Ideographs Supplement
			(r >= 0x30000 && r <= 0x3134F) || // CJK Unified Ideographs Extension G
			(r >= 0x31350 && r <= 0x323AF) {  // CJK Unified Ideographs Extension H
			return true
		}
	}
	return false
}

func TtmlToLrc(ttml string) (string, error) {
	parsedTTML := etree.NewDocument()
	err := parsedTTML.ReadFromString(ttml)
	if err != nil {
		return "", err
	}

	var lrcLines []string
	ttEl := parsedTTML.FindElement("tt")
	if ttEl == nil {
		return "", errors.New("invalid TTML: missing tt element")
	}
	timingAttr := ttEl.SelectAttr("itunes:timing")
	if timingAttr != nil {
		if timingAttr.Value == "Word" {
			lrc, err := conventSyllableTTMLToLRC(ttml)
			return lrc, err
		}
		if timingAttr.Value == "None" {
			for _, p := range parsedTTML.FindElements("//p") {
				line := p.Text()
				line = strings.TrimSpace(line)
				if line != "" {
					lrcLines = append(lrcLines, line)
				}
			}
			return strings.Join(lrcLines, "\n"), nil
		}
	}

	bodyEl := ttEl.FindElement("body")
	if bodyEl == nil {
		return "", errors.New("invalid TTML: missing body element")
	}
	for _, item := range bodyEl.ChildElements() {
		for _, lyric := range item.ChildElements() {
			var h, m, s, ms int
			beginAttr := lyric.SelectAttr("begin")
			if beginAttr == nil {
				return "", errors.New("no synchronised lyrics")
			}
			beginValue := beginAttr.Value
			if strings.Contains(beginValue, ":") {
				_, err = fmt.Sscanf(beginValue, "%d:%d:%d.%d", &h, &m, &s, &ms)
				if err != nil {
					_, err = fmt.Sscanf(beginValue, "%d:%d.%d", &m, &s, &ms)
					if err != nil {
						_, err = fmt.Sscanf(beginValue, "%d:%d", &m, &s)
					}
					h = 0
				}
			} else {
				_, err = fmt.Sscanf(beginValue, "%d.%d", &s, &ms)
				h, m = 0, 0
			}
			if err != nil {
				return "", err
			}
			m += h * 60
			ms = ms / 10
			var text, transText, translitText string
			//GET trans and translit
			if headEl := ttEl.FindElement("head"); headEl != nil {
				if metadataEl := headEl.FindElement("metadata"); metadataEl != nil {
					if iTunesMetadata := metadataEl.FindElement("iTunesMetadata"); iTunesMetadata != nil {
						if keyAttr := lyric.SelectAttr("itunes:key"); keyAttr != nil {
							if translitsEl := iTunesMetadata.FindElement("transliterations"); translitsEl != nil {
								if translitEl := translitsEl.FindElement("transliteration"); translitEl != nil {
									xpath := fmt.Sprintf("text[@for='%s']", keyAttr.Value)
									if translit := translitEl.FindElement(xpath); translit != nil {
										if textAttr := translit.SelectAttr("text"); textAttr != nil {
											translitText = textAttr.Value
										} else {
											var translitTmp []string
											for _, span := range translit.Child {
												if c, ok := span.(*etree.CharData); ok {
													translitTmp = append(translitTmp, c.Data)
												} else if e, ok := span.(*etree.Element); ok {
													translitTmp = append(translitTmp, e.Text())
												}
											}
											translitText = strings.Join(translitTmp, "")
										}
									}
								}
							}
							if transsEl := iTunesMetadata.FindElement("translations"); transsEl != nil {
								if transEl := transsEl.FindElement("translation"); transEl != nil {
									xpath := fmt.Sprintf("//text[@for='%s']", keyAttr.Value)
									if trans := transEl.FindElement(xpath); trans != nil {
										if textAttr := trans.SelectAttr("text"); textAttr != nil {
											transText = textAttr.Value
										} else {
											var transTmp []string
											for _, span := range trans.Child {
												if c, ok := span.(*etree.CharData); ok {
													transTmp = append(transTmp, c.Data)
												} else if e, ok := span.(*etree.Element); ok {
													transTmp = append(transTmp, e.Text())
												}
											}
											transText = strings.Join(transTmp, "")
										}
									}
								}
							}
						}
					}
				}
			}
			if textAttr := lyric.SelectAttr("text"); textAttr == nil {
				var textTmp []string
				for _, span := range lyric.Child {
					if c, ok := span.(*etree.CharData); ok {
						textTmp = append(textTmp, c.Data)
					} else if e, ok := span.(*etree.Element); ok {
						textTmp = append(textTmp, e.Text())
					}
				}
				text = strings.Join(textTmp, "")
			} else {
				text = textAttr.Value
			}
			if len(transText) > 0 {
				lrcLines = append(lrcLines, fmt.Sprintf("[%02d:%02d.%02d]%s", m, s, ms, transText))
			}
			if len(translitText) > 0 && containsCJK(text) {
				lrcLines = append(lrcLines, fmt.Sprintf("[%02d:%02d.%02d]%s", m, s, ms, translitText))
			} else {
				lrcLines = append(lrcLines, fmt.Sprintf("[%02d:%02d.%02d]%s", m, s, ms, text))
			}
		}
	}
	return strings.Join(lrcLines, "\n"), nil
}

func conventSyllableTTMLToLRC(ttml string) (string, error) {
	parsedTTML := etree.NewDocument()
	err := parsedTTML.ReadFromString(ttml)
	if err != nil {
		return "", err
	}
	var lrcLines []string
	parseTime := func(timeValue string, newLine int) (string, error) {
		var h, m, s, ms int
		if strings.Contains(timeValue, ":") {
			_, err = fmt.Sscanf(timeValue, "%d:%d:%d.%d", &h, &m, &s, &ms)
			if err != nil {
				_, err = fmt.Sscanf(timeValue, "%d:%d.%d", &m, &s, &ms)
				h = 0
			}
		} else {
			_, err = fmt.Sscanf(timeValue, "%d.%d", &s, &ms)
			h, m = 0, 0
		}
		if err != nil {
			return "", err
		}
		m += h * 60
		ms = ms / 10
		switch newLine {
		case 0:
			return fmt.Sprintf("[%02d:%02d.%02d]<%02d:%02d.%02d>", m, s, ms, m, s, ms), nil
		case -1:
			return fmt.Sprintf("[%02d:%02d.%02d]", m, s, ms), nil
		default:
			return fmt.Sprintf("<%02d:%02d.%02d>", m, s, ms), nil
		}
	}
	ttEl := parsedTTML.FindElement("tt")
	if ttEl == nil {
		return "", errors.New("invalid TTML: missing tt element")
	}
	bodyEl := ttEl.FindElement("body")
	if bodyEl == nil {
		return "", errors.New("invalid TTML: missing body element")
	}
	divs := bodyEl.FindElements("div")
	for _, div := range divs {
		for _, item := range div.ChildElements() {     //LINES
			var lrcSyllables []string
			i := 0
			var endTime, translitLine, transLine string
			for _, lyrics := range item.Child {    //WORDS
				if _, ok := lyrics.(*etree.CharData); ok {   //是否为span之间的空格
					if i > 0 {
						lrcSyllables = append(lrcSyllables, " ")
						continue
					}
					continue
				}
				lyric, ok := lyrics.(*etree.Element)
				if !ok || lyric == nil {
					continue
				}
				beginAttr := lyric.SelectAttr("begin")
				if beginAttr == nil {
					continue
				}
				beginTime, err := parseTime(beginAttr.Value, i)
				if err != nil {
					return "", err
				}
				endAttr := lyric.SelectAttr("end")
				if endAttr == nil {
					continue
				}
				endTime, err = parseTime(endAttr.Value, 1)
				if err != nil {
					return "", err
				}
				var text string
				if textAttr := lyric.SelectAttr("text"); textAttr == nil {
					var textTmp []string
					for _, span := range lyric.Child {
						if c, ok := span.(*etree.CharData); ok {
							textTmp = append(textTmp, c.Data)
						} else if e, ok := span.(*etree.Element); ok {
							textTmp = append(textTmp, e.Text())
						}
					}
					text = strings.Join(textTmp, "")
				} else {
					text = textAttr.Value
				}
				lrcSyllables = append(lrcSyllables, fmt.Sprintf("%s%s", beginTime, text))
				if i == 0 {
					transBeginTime, _ := parseTime(beginAttr.Value, -1)
					sharedTimestamp := ""
					if headEl := ttEl.FindElement("head"); headEl != nil {
						if metadataEl := headEl.FindElement("metadata"); metadataEl != nil {
							if iTunesMetadata := metadataEl.FindElement("iTunesMetadata"); iTunesMetadata != nil {
								if itemKeyAttr := item.SelectAttr("itunes:key"); itemKeyAttr != nil {
									if translitsEl := iTunesMetadata.FindElement("transliterations"); translitsEl != nil {
										if translitEl := translitsEl.FindElement("transliteration"); translitEl != nil {
											xpath := fmt.Sprintf("text[@for='%s']", itemKeyAttr.Value)
											if trans := translitEl.FindElement(xpath); trans != nil {
												var transTxtParts []string
												var transStartTime string
												for idx, span := range trans.ChildElements() {
													if span.Tag == "span" {
														spanBegin := span.SelectAttrValue("begin", "")
														spanText := span.Text()
														if spanBegin == "" {
															continue
														}
														timestamp, err := parseTime(spanBegin, 2)
														if err != nil {
															return "", err
														}
														if idx == 0 {
															transStartTime, _ = parseTime(spanBegin, -1)
															sharedTimestamp = transStartTime
														}
														transTxtParts = append(transTxtParts, fmt.Sprintf("%s%s", timestamp, spanText))
													}
												}
												translitLine = fmt.Sprintf("%s%s", transStartTime, strings.Join(transTxtParts, " "))
											}
										}
									}
									if transsEl := iTunesMetadata.FindElement("translations"); transsEl != nil {
										if transEl := transsEl.FindElement("translation"); transEl != nil {
											xpath := fmt.Sprintf("//text[@for='%s']", itemKeyAttr.Value)
											if trans := transEl.FindElement(xpath); trans != nil {
												var transTxt string
												if transTextAttr := trans.SelectAttr("text"); transTextAttr == nil {
													var textTmp []string
													for _, span := range trans.Child {
														if c, ok := span.(*etree.CharData); ok {
															textTmp = append(textTmp, c.Data)
														}
													}
													transTxt = strings.Join(textTmp, "")
												} else {
													transTxt = transTextAttr.Value
												}
												if sharedTimestamp != "" {
													transLine = sharedTimestamp + transTxt
												} else {
													transLine = transBeginTime + transTxt
												}
											}
										}
									}
								}
							}
						}
					}
				}
				i += 1
			}
			//endTime, err := parseTime(item.SelectAttr("end").Value)
			//if err != nil {
			//	return "", err
			//}
			if len(transLine) > 0 {
				lrcLines = append(lrcLines, transLine)
			}
			if len(translitLine) > 0 && containsCJK(strings.Join(lrcSyllables, "")) {
				lrcLines = append(lrcLines, translitLine)
			} else {
				lrcLines = append(lrcLines, strings.Join(lrcSyllables, "")+endTime)
			}
		}
	}
	return strings.Join(lrcLines, "\n"), nil
}

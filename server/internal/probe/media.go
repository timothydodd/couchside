package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// MediaStream is one track with everything a client's capability rules may
// ask about. Index is the position among tracks of its type (0:v:N, 0:a:N,
// 0:s:N). Zero means ffprobe didn't say.
type MediaStream struct {
	Type          string // video | audio | subtitle
	Index         int
	Codec         string
	CodecTag      string
	Profile       string
	Level         int
	Width, Height int
	BitDepth      int
	PixFmt        string
	ColorTransfer string
	ColorSpace    string
	Primaries     string
	DVProfile     int
	FPS           float64
	RefFrames     int
	Interlaced    bool
	Anamorphic    bool
	AVC           bool // H.264 with length-prefixed units, as in MP4 and MKV
	Channels      int
	ChannelLayout string
	SampleRate    int
	BitRate       int64
	Language      string
	Title         string
	Default       bool
	Forced        bool
	HearingImp    bool
	Text          bool // a subtitle that can become WebVTT
}

// MediaInfo is a file's tracks, chapters and overall bitrate.
type MediaInfo struct {
	Streams  []MediaStream
	Chapters []Chapter
	BitRate  int64
}

// Media reads every track of a file in detail, leaving out cover art.
func Media(ctx context.Context, bin, path string) (*MediaInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "-v", "error", "-print_format", "json", "-show_format", "-show_streams", "-show_chapters", path).Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe: %w", err)
	}
	return parseMedia(out)
}

func parseMedia(out []byte) (*MediaInfo, error) {
	var p struct {
		Format struct {
			BitRate string `json:"bit_rate"`
		} `json:"format"`
		Streams []struct {
			CodecType     string            `json:"codec_type"`
			CodecName     string            `json:"codec_name"`
			CodecTag      string            `json:"codec_tag_string"`
			Profile       string            `json:"profile"`
			Level         int               `json:"level"`
			Width         int               `json:"width"`
			Height        int               `json:"height"`
			PixFmt        string            `json:"pix_fmt"`
			SAR           string            `json:"sample_aspect_ratio"`
			FieldOrder    string            `json:"field_order"`
			Refs          int               `json:"refs"`
			IsAVC         string            `json:"is_avc"`
			ColorTransfer string            `json:"color_transfer"`
			ColorSpace    string            `json:"color_space"`
			Primaries     string            `json:"color_primaries"`
			FrameRate     string            `json:"avg_frame_rate"`
			BitsRaw       string            `json:"bits_per_raw_sample"`
			Channels      int               `json:"channels"`
			ChannelLayout string            `json:"channel_layout"`
			SampleRate    string            `json:"sample_rate"`
			BitRate       string            `json:"bit_rate"`
			Tags          map[string]string `json:"tags"`
			SideData      []struct {
				DVProfile int `json:"dv_profile"`
			} `json:"side_data_list"`
			Disposition struct {
				Default     int `json:"default"`
				Forced      int `json:"forced"`
				HearingImp  int `json:"hearing_impaired"`
				AttachedPic int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
		Chapters []struct {
			Start string            `json:"start_time"`
			End   string            `json:"end_time"`
			Tags  map[string]string `json:"tags"`
		} `json:"chapters"`
	}
	if err := json.Unmarshal(out, &p); err != nil {
		return nil, fmt.Errorf("ffprobe output: %w", err)
	}
	info := &MediaInfo{}
	info.BitRate, _ = strconv.ParseInt(p.Format.BitRate, 10, 64)
	for _, c := range p.Chapters {
		ch := Chapter{Title: c.Tags["title"]}
		ch.Start, _ = strconv.ParseFloat(c.Start, 64)
		ch.End, _ = strconv.ParseFloat(c.End, 64)
		info.Chapters = append(info.Chapters, ch)
	}
	count := map[string]int{}
	for _, s := range p.Streams {
		switch s.CodecType {
		case "video":
			if s.Disposition.AttachedPic == 1 || s.CodecName == "" || s.CodecName == "none" {
				continue
			}
		case "audio", "subtitle":
		default:
			continue
		}
		tag := func(k string) string {
			for key, v := range s.Tags {
				if strings.EqualFold(key, k) {
					return v
				}
			}
			return ""
		}
		m := MediaStream{Type: s.CodecType, Index: count[s.CodecType], Codec: s.CodecName, Profile: s.Profile,
			Width: s.Width, Height: s.Height, PixFmt: s.PixFmt, ColorTransfer: s.ColorTransfer, ColorSpace: s.ColorSpace,
			Primaries: s.Primaries, RefFrames: s.Refs, AVC: s.IsAVC == "true", Channels: s.Channels, ChannelLayout: s.ChannelLayout,
			Language: tag("language"), Title: tag("title"), Default: s.Disposition.Default == 1,
			Forced: s.Disposition.Forced == 1, HearingImp: s.Disposition.HearingImp == 1, Text: textSubCodecs[s.CodecName]}
		count[s.CodecType]++
		if !strings.HasPrefix(s.CodecTag, "[") { // "[0][0][0][0]": none
			m.CodecTag = s.CodecTag
		}
		if s.Level > 0 {
			m.Level = s.Level
		}
		m.SampleRate, _ = strconv.Atoi(s.SampleRate)
		if m.BitRate, _ = strconv.ParseInt(s.BitRate, 10, 64); m.BitRate == 0 {
			m.BitRate, _ = strconv.ParseInt(tag("BPS"), 10, 64) // MKV statistics tags
		}
		if s.CodecType == "video" {
			m.BitDepth = bitDepth(s.PixFmt, s.BitsRaw)
			m.FPS = ratio(s.FrameRate, "/")
			switch s.FieldOrder {
			case "tt", "bb", "tb", "bt":
				m.Interlaced = true
			}
			sar := ratio(s.SAR, ":")
			m.Anamorphic = sar > 0 && (sar < 0.99 || sar > 1.01)
			for _, d := range s.SideData {
				if d.DVProfile > 0 {
					m.DVProfile = d.DVProfile
				}
			}
		}
		info.Streams = append(info.Streams, m)
	}
	return info, nil
}

func bitDepth(pixFmt, raw string) int {
	switch {
	case strings.Contains(pixFmt, "p10"):
		return 10
	case strings.Contains(pixFmt, "p12"):
		return 12
	}
	if n, _ := strconv.Atoi(raw); n > 0 {
		return n
	}
	if pixFmt != "" {
		return 8
	}
	return 0
}

// ratio reads "24000/1001" or "4:3"; 0 when it isn't one.
func ratio(s, sep string) float64 {
	a, b, ok := strings.Cut(s, sep)
	if !ok {
		return 0
	}
	x, e1 := strconv.ParseFloat(a, 64)
	y, e2 := strconv.ParseFloat(b, 64)
	if e1 != nil || e2 != nil || y == 0 {
		return 0
	}
	return x / y
}

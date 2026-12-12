package api

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/timothydodd/couchside/internal/livetv"
	"github.com/timothydodd/couchside/internal/probe"
)

// A Jellyfin app describes what it plays in a "device profile" it sends
// before playing: containers with the codecs it takes in each, and
// conditions on those codecs ("h264: level at most 51"). This decides from
// one whether a file plays as it is, and if not, what HLS may carry.

type deviceProfile struct {
	MaxStreamingBitrate looseInt
	DirectPlayProfiles  []struct {
		Type, Container        string
		VideoCodec, AudioCodec string
	}
	TranscodingProfiles []struct {
		Type, Container, Protocol string
		VideoCodec, AudioCodec    string
		MaxAudioChannels          looseString
	}
	CodecProfiles []struct {
		Type, Codec, Container string
		Conditions             []profileCondition
		ApplyConditions        []profileCondition
	}
	SubtitleProfiles []struct{ Format, Method string }
}

type profileCondition struct {
	Condition, Property string
	Value               looseString
	IsRequired          bool
}

// looseInt and looseString take a number or a string for either: the apps
// send "1" where the API says 1, and the other way round, and Jellyfin
// accepts both.
type looseInt int64

func (n *looseInt) UnmarshalJSON(b []byte) error {
	v := strings.Trim(string(b), `" `)
	if v == "" || v == "null" {
		return nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return err
	}
	*n = looseInt(f)
	return nil
}

type looseString string

func (s *looseString) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, (*string)(s))
	}
	if string(b) != "null" {
		*s = looseString(b)
	}
	return nil
}

// inList checks a profile's comma-separated list; an empty one takes
// anything, and one starting with "-" anything but what it names.
func inList(list string, names ...string) bool {
	list = strings.TrimSpace(list)
	if list == "" {
		return true
	}
	rest, not := strings.CutPrefix(list, "-")
	found := false
	for _, x := range strings.Split(rest, ",") {
		if slices.Contains(names, normCodec(x)) {
			found = true
		}
	}
	return found != not
}

// normCodec puts ffprobe's and the apps' names for a codec or container in
// one spelling.
func normCodec(c string) string {
	c = livetv.NormalizeCodec(c)
	switch c {
	case "dca":
		return "dts"
	case "m4v":
		return "mp4"
	case "mpegts", "m2ts", "mts":
		return "ts"
	case "matroska":
		return "mkv"
	case "mpeg":
		return "mpg"
	case "avi", "divx":
		return "avi"
	}
	return c
}

// rangeType is a picture's dynamic range as Jellyfin names it.
func rangeType(v probe.MediaStream) string {
	base := "SDR"
	switch v.ColorTransfer {
	case "smpte2084":
		base = "HDR10"
	case "arib-std-b67":
		base = "HLG"
	}
	switch {
	case v.DVProfile == 0:
		return base
	case v.DVProfile == 5: // no other layer underneath
		return "DOVI"
	}
	return "DOVIWith" + base
}

// propertyOf is a track's value for a condition's property; ok is false when
// it isn't known.
func propertyOf(name string, t *track, all []track) (string, bool) {
	num := func(n int64) (string, bool) { return strconv.FormatInt(n, 10), n > 0 }
	yes := func(b bool) (string, bool) { return strconv.FormatBool(b), true }
	count := func(typ string) (string, bool) {
		n := 0
		for _, x := range all {
			if x.Type == typ {
				n++
			}
		}
		return strconv.Itoa(n), true
	}
	switch strings.ToLower(name) {
	case "width":
		return num(int64(t.Width))
	case "height":
		return num(int64(t.Height))
	case "videobitdepth", "audiobitdepth":
		return num(int64(t.BitDepth))
	case "videolevel":
		return num(int64(t.Level))
	case "videoprofile", "audioprofile":
		return t.Profile, t.Profile != ""
	case "videorangetype":
		return rangeType(t.MediaStream), true
	case "videobitrate", "audiobitrate":
		return num(t.BitRate)
	case "videoframerate":
		return strconv.FormatFloat(t.FPS, 'f', 3, 64), t.FPS > 0
	case "refframes":
		return num(int64(t.RefFrames))
	case "isanamorphic":
		return yes(t.Anamorphic)
	case "isinterlaced":
		return yes(t.Interlaced)
	case "isavc":
		return yes(t.AVC)
	case "videocodectag":
		return t.CodecTag, t.CodecTag != ""
	case "audiochannels":
		return num(int64(t.Channels))
	case "audiosamplerate":
		return num(int64(t.SampleRate))
	case "issecondaryaudio":
		return yes(t.Index > 0)
	case "numaudiostreams":
		return count("audio")
	case "numvideostreams":
		return count("video")
	}
	return "", false
}

func (c profileCondition) met(t *track, all []track) bool {
	have, known := propertyOf(c.Property, t, all)
	if !known {
		return !c.IsRequired
	}
	same := func(want string) bool {
		a, e1 := strconv.ParseFloat(have, 64)
		b, e2 := strconv.ParseFloat(strings.TrimSpace(want), 64)
		if e1 == nil && e2 == nil {
			return a == b
		}
		squash := strings.NewReplacer(" ", "", "-", "", ":", "")
		return strings.EqualFold(squash.Replace(have), squash.Replace(want))
	}
	switch strings.ToLower(c.Condition) {
	case "equals":
		return same(string(c.Value))
	case "notequals":
		return !same(string(c.Value))
	case "equalsany":
		return slices.ContainsFunc(strings.Split(string(c.Value), "|"), same)
	case "lessthanequal", "greaterthanequal":
		a, e1 := strconv.ParseFloat(have, 64)
		b, e2 := strconv.ParseFloat(strings.TrimSpace(string(c.Value)), 64)
		if e1 != nil || e2 != nil {
			return !c.IsRequired
		}
		if strings.EqualFold(c.Condition, "LessThanEqual") {
			return a <= b
		}
		return a >= b
	}
	return !c.IsRequired
}

// failedReasons names, in Jellyfin's words, the conditions a track fails.
var failedReasons = map[string]string{
	"width": "VideoResolutionNotSupported", "height": "VideoResolutionNotSupported", "videobitdepth": "VideoBitDepthNotSupported",
	"videolevel": "VideoLevelNotSupported", "videoprofile": "VideoProfileNotSupported", "videorangetype": "VideoRangeTypeNotSupported",
	"videobitrate": "VideoBitrateNotSupported", "videoframerate": "VideoFramerateNotSupported", "refframes": "RefFramesNotSupported",
	"isanamorphic": "AnamorphicVideoNotSupported", "isinterlaced": "InterlacedVideoNotSupported", "videocodectag": "VideoCodecTagNotSupported",
	"audiochannels": "AudioChannelsNotSupported", "audioprofile": "AudioProfileNotSupported", "audiosamplerate": "AudioSampleRateNotSupported",
	"audiobitrate": "AudioBitrateNotSupported", "audiobitdepth": "AudioBitDepthNotSupported", "issecondaryaudio": "SecondaryAudioNotSupported",
}

// codecFails is which of the profile's conditions on a track's codec it
// doesn't meet (none: it plays).
func (d *deviceProfile) codecFails(t *track, all []track, container string) []string {
	var out []string
	for _, cp := range d.CodecProfiles {
		video := strings.EqualFold(cp.Type, "Video")
		if video != (t.Type == "video") || (!video && !strings.EqualFold(cp.Type, "Audio") && !strings.EqualFold(cp.Type, "VideoAudio")) {
			continue
		}
		if strings.EqualFold(cp.Type, "Audio") && slices.ContainsFunc(all, func(x track) bool { return x.Type == "video" }) {
			continue // for music files
		}
		if !inList(cp.Codec, normCodec(t.Codec)) || !inList(cp.Container, container) ||
			slices.ContainsFunc(cp.ApplyConditions, func(c profileCondition) bool { return !c.met(t, all) }) {
			continue
		}
		for _, c := range cp.Conditions {
			if c.met(t, all) {
				continue
			}
			why := failedReasons[strings.ToLower(c.Property)]
			if why == "" {
				why = "ContainerNotSupported"
			}
			if !slices.Contains(out, why) {
				out = append(out, why)
			}
		}
	}
	return out
}

// directPlay is why a file can't play as it is, in Jellyfin's words; empty
// when it can. audio is the chosen track, or nil.
func (d *deviceProfile) directPlay(container string, video, audio *track, all []track) []string {
	container = normCodec(container)
	best := []string{"ContainerNotSupported"}
	for _, p := range d.DirectPlayProfiles {
		if !strings.EqualFold(p.Type, "Video") || !inList(p.Container, container) {
			continue
		}
		var why []string
		if video != nil && !inList(p.VideoCodec, normCodec(video.Codec)) {
			why = append(why, "VideoCodecNotSupported")
		}
		if audio != nil && !inList(p.AudioCodec, normCodec(audio.Codec)) {
			why = append(why, "AudioCodecNotSupported")
		}
		if len(why) == 0 {
			best = nil
			break
		}
		if best[0] == "ContainerNotSupported" || len(why) < len(best) {
			best = why
		}
	}
	if len(best) > 0 && best[0] == "ContainerNotSupported" {
		return best
	}
	if video != nil {
		best = append(best, d.codecFails(video, all, container)...)
	}
	if audio != nil {
		best = append(best, d.codecFails(audio, all, container)...)
	}
	return best
}

// hlsTakes is what the app's player accepts in HLS with MPEG-TS segments,
// the kind Couchside makes.
type hlsTakes struct {
	video, audio []string
	stereo       bool // two channels at most
}

func (d *deviceProfile) hls() hlsTakes {
	out := hlsTakes{video: []string{"h264"}, audio: []string{"aac"}}
	for _, t := range d.TranscodingProfiles {
		if !strings.EqualFold(t.Type, "Video") || !strings.EqualFold(t.Protocol, "hls") || normCodec(t.Container) != "ts" {
			continue
		}
		list := func(s string) []string {
			var l []string
			for _, c := range strings.Split(s, ",") {
				if c = normCodec(c); c != "" {
					l = append(l, c)
				}
			}
			return l
		}
		out.video, out.audio, out.stereo = list(t.VideoCodec), list(t.AudioCodec), t.MaxAudioChannels == "2"
		break
	}
	return out
}

// takesSubtitle reports whether the app loads a subtitle of this format from
// an address of its own.
func (d *deviceProfile) takesSubtitle(format string) bool {
	for _, p := range d.SubtitleProfiles {
		if strings.EqualFold(p.Method, "External") && slices.Contains(strings.Split(strings.ToLower(p.Format), ","), format) {
			return true
		}
	}
	return false
}

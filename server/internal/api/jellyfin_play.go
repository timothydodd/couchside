package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/timothydodd/couchside/internal/db"
	"github.com/timothydodd/couchside/internal/livetv"
	"github.com/timothydodd/couchside/internal/probe"
	"github.com/timothydodd/couchside/internal/transcode"
	"github.com/timothydodd/couchside/internal/worker"
)

// --- a file's tracks -------------------------------------------------------------

// track is one stream of a file, or a subtitle file beside it.
type track struct {
	probe.MediaStream
	key string // its subtitle key: s<N> inside the file, x<N> beside it
}

type jellyMedia struct {
	size, mtime int64
	info        *probe.MediaInfo
}

// jfMedia is what ffprobe says about a file, kept until the file changes.
// When it can't be read now, it's made up from what the scan stored.
func (s *Server) jfMedia(ctx context.Context, f db.File) *probe.MediaInfo {
	s.jelly.mu.Lock()
	m, ok := s.jelly.media[f.ID]
	s.jelly.mu.Unlock()
	if ok && m.size == f.Size && m.mtime == f.Mtime {
		return m.info
	}
	if f.Problem == "" && s.checkLink(ctx, f) == nil {
		info, err := probe.Media(ctx, s.cfg.FFprobe, f.Path)
		if err == nil {
			s.jelly.mu.Lock()
			if s.jelly.media == nil || len(s.jelly.media) > 2000 {
				s.jelly.media = map[int64]jellyMedia{}
			}
			s.jelly.media[f.ID] = jellyMedia{f.Size, f.Mtime, info}
			s.jelly.mu.Unlock()
			return info
		}
		if ctx.Err() == nil {
			slog.Warn("read tracks", "file", f.Path, "err", err)
		}
	}
	info := &probe.MediaInfo{}
	if f.VideoCodec != "" {
		v := probe.MediaStream{Type: "video", Codec: f.VideoCodec, Width: deref(f.Width), Height: deref(f.Height), DVProfile: f.DVProfile}
		switch f.DynamicRange {
		case "hdr10", "dv":
			v.ColorTransfer = "smpte2084"
		case "hlg":
			v.ColorTransfer = "arib-std-b67"
		}
		info.Streams = append(info.Streams, v)
	}
	if f.AudioCodec != "" {
		info.Streams = append(info.Streams, probe.MediaStream{Type: "audio", Codec: f.AudioCodec, Default: true})
	}
	return info
}

// jfTracks lists video, then audio, then subtitles. The Roku app takes a
// track's Index for its place in the list, so they're the same here.
func (s *Server) jfTracks(ctx context.Context, f db.File) []track {
	info := s.jfMedia(ctx, f)
	var out []track
	for _, typ := range []string{"video", "audio", "subtitle"} {
		for _, m := range info.Streams {
			if m.Type != typ || (typ == "video" && m.Index > 0) {
				continue
			}
			t := track{MediaStream: m}
			if typ == "subtitle" {
				t.key = "s" + strconv.Itoa(m.Index)
			}
			out = append(out, t)
		}
	}
	stem := videoStem(f.Path)
	for i, p := range sidecars(f.Path) {
		tags, _ := sidecarTags(stem, filepath.Base(p))
		t := track{MediaStream: probe.MediaStream{Type: "subtitle", Index: i, Text: true,
			Codec: strings.TrimPrefix(strings.ToLower(filepath.Ext(p)), ".")}, key: "x" + strconv.Itoa(i)}
		for _, tag := range tags {
			switch l := strings.ToLower(tag); l {
			case "forced":
				t.Forced = true
			case "default":
				t.Default = true
			case "sdh", "cc", "hi":
				t.HearingImp, t.Title = true, strings.ToUpper(l)
			default:
				t.Language = l
			}
		}
		out = append(out, t)
	}
	return out
}

var langNames = func() map[string]string {
	out := map[string]string{}
	for _, c := range jfCultures {
		out[c["TwoLetterISOLanguageName"].(string)] = c["Name"].(string)
		for _, t := range c["ThreeLetterISOLanguageNames"].([]string) {
			out[t] = c["Name"].(string)
		}
	}
	return out
}()

// label is how a track reads in the apps' menus: "English - AC3 - 5.1".
func (t track) label() string {
	var p []string
	add := func(s string) {
		if s != "" {
			p = append(p, s)
		}
	}
	lang := langNames[strings.ToLower(t.Language)]
	if lang == "" && t.Language != "und" {
		lang = t.Language
	}
	codec := strings.ToUpper(normCodec(t.Codec))
	switch t.Type {
	case "video":
		if h := max(t.Height, (t.Width*9+15)/16); h > 0 {
			name := strconv.Itoa(h) + "p"
			for _, std := range []int{2160, 1440, 1080, 720, 576, 480} {
				if h >= std*9/10 && h <= std*11/10 {
					name = strconv.Itoa(std) + "p"
					break
				}
			}
			if name == "2160p" {
				name = "4K"
			}
			add(name)
		}
		add(codec)
		switch rangeType(t.MediaStream) {
		case "SDR":
			add("SDR")
		case "HDR10", "HLG":
			add(rangeType(t.MediaStream))
		default:
			add("Dolby Vision")
		}
		return strings.Join(p, " ")
	case "audio":
		add(lang)
		if t.Title != "" && !strings.EqualFold(t.Title, lang) {
			add(t.Title)
		}
		add(codec)
		switch t.Channels {
		case 0:
		case 1:
			add("Mono")
		case 2:
			add("Stereo")
		case 6:
			add("5.1")
		case 8:
			add("7.1")
		default:
			add(strconv.Itoa(t.Channels) + " ch")
		}
	default:
		if lang == "" {
			lang = "Unknown"
		}
		add(lang)
		if t.Title != "" && !strings.EqualFold(t.Title, lang) {
			add(t.Title)
		}
		if t.Forced {
			add("Forced")
		}
		add(codec)
		if t.key != "" && t.key[0] == 'x' {
			add("External")
		}
	}
	return strings.Join(p, " - ")
}

func (t track) dto(i int) jm {
	m := jm{"Index": i, "Codec": t.Codec, "Language": t.Language, "DisplayTitle": t.label(), "IsDefault": t.Default, "IsForced": t.Forced,
		"IsHearingImpaired": t.HearingImp, "IsExternal": strings.HasPrefix(t.key, "x"), "IsInterlaced": t.Interlaced, "IsTextSubtitleStream": false,
		"SupportsExternalStream": false, "VideoRange": "Unknown", "VideoRangeType": "Unknown", "AudioSpatialFormat": "None"}
	if t.Title != "" {
		m["Title"] = t.Title
	}
	if t.Profile != "" {
		m["Profile"] = t.Profile
	}
	if t.BitRate > 0 {
		m["BitRate"] = t.BitRate
	}
	switch t.Type {
	case "video":
		m["Type"] = "Video"
		m["Width"], m["Height"], m["Level"], m["BitDepth"], m["RefFrames"], m["IsAVC"], m["IsAnamorphic"], m["PixelFormat"] =
			t.Width, t.Height, t.Level, t.BitDepth, t.RefFrames, t.AVC, t.Anamorphic, t.PixFmt
		if t.FPS > 0 {
			m["AverageFrameRate"], m["RealFrameRate"], m["ReferenceFrameRate"] = t.FPS, t.FPS, t.FPS
		}
		if t.Width > 0 && t.Height > 0 {
			m["AspectRatio"] = fmt.Sprintf("%.2f:1", float64(t.Width)/float64(t.Height))
		}
		rt := rangeType(t.MediaStream)
		m["VideoRangeType"], m["VideoRange"] = rt, "HDR"
		if rt == "SDR" {
			m["VideoRange"] = "SDR"
		}
		if t.DVProfile > 0 {
			m["DvProfile"] = t.DVProfile
		}
	case "audio":
		m["Type"] = "Audio"
		m["Channels"], m["ChannelLayout"], m["SampleRate"] = t.Channels, t.ChannelLayout, t.SampleRate
	default:
		m["Type"], m["IsTextSubtitleStream"], m["SupportsExternalStream"] = "Subtitle", t.Text, t.Text
	}
	return m
}

// --- versions and media sources -----------------------------------------------------

// jfVersions are the copies an item plays, the profile's choice first. A
// movie in parts has only its first part here; jfParts has the rest.
func (s *Server) jfVersions(ctx context.Context, ref jref) ([]db.File, error) {
	files, err := s.jfFilesOf(ctx, ref)
	if err != nil {
		return nil, err
	}
	files = slices.DeleteFunc(files, func(f db.File) bool { return f.Problem != "" })
	if ref.kind != jfMovieSeries {
		return files, nil
	}
	if parts, err := s.jfPartFiles(ctx, ref); err != nil || len(parts) > 0 {
		return parts[:min(1, len(parts))], err
	}
	want, err := s.db.PreferredVersion(ctx, ref.id)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return nil, err
	}
	if i := slices.IndexFunc(files, func(f db.File) bool { return f.ID == want }); i > 0 {
		files[0], files[i] = files[i], files[0]
	}
	return files, nil
}

// jfPartFiles are the files of a movie split into parts, in order, best copy
// of each; none for anything else.
func (s *Server) jfPartFiles(ctx context.Context, ref jref) ([]db.File, error) {
	if ref.kind != jfMovieSeries {
		return nil, nil
	}
	files, err := s.db.FeatureFiles(ctx, ref.id)
	if err != nil {
		return nil, err
	}
	byID := map[int64]db.File{}
	first := int64(0)
	for _, f := range files {
		byID[f.ID] = f
		if f.Role == "part" && f.Problem == "" && first == 0 {
			first = f.ID
		}
	}
	if first == 0 {
		return nil, nil
	}
	info, err := s.db.PlayInfo(ctx, first)
	if err != nil {
		return nil, err
	}
	var out []db.File
	for _, p := range info.Parts {
		out = append(out, byID[p.FileID])
	}
	return out, nil
}

func (s *Server) jfParts(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	out := []jm{}
	parts, err := s.jfPartFiles(r.Context(), ref)
	if err == nil && len(parts) > 1 {
		var it db.Item
		if it, err = s.db.Item(r.Context(), ref.id); err == nil {
			for _, f := range parts[1:] {
				out = append(out, s.jfFileItem(it, f))
			}
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	jfList(w, out, len(out), 0)
}

// source is one version of an item as the apps see it.
type source struct {
	dto    jm
	file   db.File
	tracks []track
	item   string // the item's id
	id     string // the source's id
}

func (s *Server) jfSource(ctx context.Context, ref jref, f db.File, main bool) (source, error) {
	item := jfID2(ref.kind, ref.id, ref.season)
	id := jfID(jfFile, f.ID)
	if main {
		id = item // Jellyfin's first source has its item's id, and the apps assume it
	}
	src := source{file: f, tracks: s.jfTracks(ctx, f), item: item, id: id}
	info := s.jfMedia(ctx, f)
	streams := []jm{}
	audio, sub := -1, -1
	for i, t := range src.tracks {
		streams = append(streams, t.dto(i))
		switch {
		case t.Type == "audio" && (audio < 0 || t.Default && !src.tracks[audio].Default):
			audio = i
		case t.Type == "subtitle" && t.Forced && t.Default && sub < 0:
			sub = i
		}
	}
	name := strings.TrimSuffix(filepath.Base(f.Path), filepath.Ext(f.Path))
	if len(src.tracks) > 0 && src.tracks[0].Type == "video" {
		name = src.tracks[0].label()
	}
	if f.Edition != "" {
		name = f.Edition + " - " + name
	}
	segs := false
	if list, err := s.db.FileSegments(ctx, f.ID); err == nil {
		segs = len(list) > 0
	}
	rate := info.BitRate
	if rate == 0 && deref(f.DurationSec) > 0 {
		rate = int64(float64(f.Size*8) / *f.DurationSec)
	}
	// Path is only a name: where files are on the server is nobody's business,
	// and an app that tried to open it would fail.
	src.dto = jm{"Id": id, "Name": name, "Path": filepath.Base(f.Path), "Protocol": "File", "Type": "Default", "Container": normCodec(f.Container),
		"Size": f.Size, "Bitrate": rate, "RunTimeTicks": toTicks(deref(f.DurationSec)), "MediaStreams": streams, "MediaAttachments": []any{},
		"Formats": []any{}, "RequiredHttpHeaders": jm{}, "IsRemote": false, "ReadAtNativeFramerate": false, "IgnoreDts": false, "IgnoreIndex": false,
		"GenPtsInput": false, "SupportsDirectPlay": true, "SupportsDirectStream": true, "SupportsTranscoding": true, "IsInfiniteStream": false,
		"RequiresOpening": false, "RequiresClosing": false, "RequiresLooping": false, "SupportsProbing": true, "VideoType": "VideoFile",
		"HasSegments": segs, "ETag": tag(f.Mtime), "TranscodingSubProtocol": "http"}
	if audio >= 0 {
		src.dto["DefaultAudioStreamIndex"] = audio
	}
	src.dto["DefaultSubtitleStreamIndex"] = sub
	return src, nil
}

// findSource is the version a request names, or the item's first.
func (s *Server) findSource(ctx context.Context, ref jref, want string) (source, error) {
	files, err := s.jfVersions(ctx, ref)
	if err != nil {
		return source{}, err
	}
	if len(files) == 0 {
		return source{}, httpError{http.StatusUnprocessableEntity, "there's nothing here that plays"}
	}
	i := 0
	if w, ok := jfParse(want); ok && w.kind == jfFile && ref.kind != jfFile {
		if i = slices.IndexFunc(files, func(f db.File) bool { return f.ID == w.id }); i < 0 {
			return source{}, db.ErrNotFound
		}
	}
	return s.jfSource(ctx, ref, files[i], i == 0)
}

// --- starting playback -----------------------------------------------------------------

// jellyPlay is one playback an app has been told how to start. The
// conversion itself begins when the app asks for the playlist, so looking at
// a title costs nothing, and begins again if the server dropped it meanwhile.
type jellyPlay struct {
	id      string
	owner   int64
	at      time.Time
	mode    string // for Settings → System
	req     transcode.Request
	channel string // live TV; req is unused then
	watch   livetv.WatchOpts

	mu   sync.Mutex
	sess string // the HLS or live session, once started
}

func (s *Server) addPlay(p *jellyPlay) {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	p.id, p.at = hex.EncodeToString(b), time.Now()
	s.jelly.mu.Lock()
	defer s.jelly.mu.Unlock()
	if s.jelly.plays == nil {
		s.jelly.plays = map[string]*jellyPlay{}
	}
	var oldest *jellyPlay
	for k, x := range s.jelly.plays {
		if time.Since(x.at) > 24*time.Hour {
			delete(s.jelly.plays, k)
		} else if oldest == nil || x.at.Before(oldest.at) {
			oldest = x
		}
	}
	if len(s.jelly.plays) >= 500 {
		delete(s.jelly.plays, oldest.id)
	}
	s.jelly.plays[p.id] = p
}

// play is a playback of the signed-in profile's.
func (s *Server) play(ctx context.Context, id string) *jellyPlay {
	s.jelly.mu.Lock()
	defer s.jelly.mu.Unlock()
	p := s.jelly.plays[strings.ToLower(strings.TrimSpace(id))]
	if p == nil || p.owner != currentUser(ctx).ID {
		return nil
	}
	return p
}

// endPlay stops what a playback is converting. Its plan stays, since an app
// stops a conversion before it seeks and may ask for the same one again.
func (s *Server) endPlay(p *jellyPlay) {
	p.mu.Lock()
	sid := p.sess
	p.sess = ""
	p.mu.Unlock()
	switch {
	case sid == "":
	case p.channel != "":
		s.tv.LeaveLive(sid)
	default:
		s.tc.Close(sid)
	}
}

// forgetPlay ends a playback for good.
func (s *Server) forgetPlay(p *jellyPlay) {
	s.jelly.mu.Lock()
	delete(s.jelly.plays, p.id)
	s.jelly.mu.Unlock()
	s.endPlay(p)
}

// jfPlaybackInfo answers "how do I play this": as it is, or as HLS from an
// address, with each subtitle's address.
func (s *Server) jfPlaybackInfo(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var in struct {
		DeviceProfile                         *deviceProfile
		MediaSourceId                         string
		AudioStreamIndex, SubtitleStreamIndex *looseInt
		MaxStreamingBitrate                   looseInt
		EnableDirectPlay, EnableDirectStream  *bool
		AllowVideoStreamCopy                  *bool
		AllowAudioStreamCopy                  *bool
	}
	if r.Method == http.MethodPost && r.ContentLength != 0 {
		if err := decode(r, &in); err != nil {
			writeErr(w, err)
			return
		}
	}
	ctx, q := r.Context(), jfParams(r)
	if v := q.get("mediasourceid"); v != "" {
		in.MediaSourceId = v
	}
	for k, dst := range map[string]**looseInt{"audiostreamindex": &in.AudioStreamIndex, "subtitlestreamindex": &in.SubtitleStreamIndex} {
		if n, err := strconv.Atoi(q.get(k)); err == nil {
			v := looseInt(n)
			*dst = &v
		}
	}
	if n, err := strconv.ParseInt(q.get("maxstreamingbitrate"), 10, 64); err == nil {
		in.MaxStreamingBitrate = looseInt(n)
	}
	if b := q.bool("enabledirectplay"); b != nil {
		in.EnableDirectPlay = b
	}
	if b := q.bool("allowvideostreamcopy"); b != nil {
		in.AllowVideoStreamCopy = b
	}
	if b := q.bool("allowaudiostreamcopy"); b != nil {
		in.AllowAudioStreamCopy = b
	}
	prof := in.DeviceProfile
	if prof == nil {
		prof = &deviceProfile{}
	}
	limit := int64(in.MaxStreamingBitrate)
	if most := int64(prof.MaxStreamingBitrate); limit <= 0 || most > 0 && most < limit {
		limit = most
	}
	if ref.kind == jfProgram { // playing a guide program is watching its channel
		p, err := s.db.Program(ctx, ref.id)
		if err != nil {
			writeErr(w, err)
			return
		}
		ref = jref{kind: jfChannel, channel: p.Channel}
	}
	if ref.kind == jfChannel {
		s.jfLiveInfo(w, r, ref.channel, prof, limit)
		return
	}
	src, err := s.findSource(ctx, ref, in.MediaSourceId)
	if err != nil {
		writeErr(w, err)
		return
	}

	pick := func(typ string, want *looseInt, def any) (int, *track) {
		i, _ := def.(int)
		if def == nil {
			i = -1
		}
		if want != nil && *want >= 0 {
			i = int(*want)
		} else if want != nil && typ == "subtitle" {
			i = -1 // off
		}
		if i < 0 || i >= len(src.tracks) || src.tracks[i].Type != typ {
			return -1, nil
		}
		return i, &src.tracks[i]
	}
	var video *track
	if len(src.tracks) > 0 && src.tracks[0].Type == "video" {
		video = &src.tracks[0]
	}
	ai, audio := pick("audio", in.AudioStreamIndex, src.dto["DefaultAudioStreamIndex"])
	si, sub := pick("subtitle", in.SubtitleStreamIndex, src.dto["DefaultSubtitleStreamIndex"])

	// What stops the file from playing as it is.
	why := []string{}
	if in.DeviceProfile != nil {
		why = append(why, prof.directPlay(src.file.Container, video, audio, src.tracks)...)
	}
	if rate, _ := src.dto["Bitrate"].(int64); limit > 0 && rate > limit {
		why = append(why, "ContainerBitrateExceedsLimit")
	}
	burn := -1
	if sub != nil && !sub.Text {
		burn = sub.Index
		why = append(why, "SubtitleCodecNotSupported")
	}
	direct := len(why) == 0 && (in.EnableDirectPlay == nil || *in.EnableDirectPlay)

	token := url.QueryEscape(jfClientOf(r).Token)
	takes := prof.hls()
	p := &jellyPlay{owner: currentUser(ctx).ID, req: s.hlsRequest(src, video, audio, burn, limit, takes, prof)}
	client := jfClientFrom(ctx)
	if client.roku() {
		p.req.MaxSegmentBytes = 20_000_000 // its player buffers a whole segment; as Couchside's own app asks
	} else {
		p.req.EvenSegments = true
	}
	// After a stream fails, the web client (so the LG app) asks again with
	// these off: the same copy would only fail again. Sound is then converted
	// too, so a run starting mid-film has both on the segment grid.
	noCopy := func(b *bool) bool { return b != nil && !*b }
	if noCopy(in.AllowVideoStreamCopy) {
		p.req.AllowCopyVideo, p.req.AllowCopyAudio = false, false
	}
	if noCopy(in.AllowAudioStreamCopy) {
		p.req.AllowCopyAudio = false
	}
	if err := s.checkMedia(ctx, src.file); err != nil {
		writeErr(w, err)
		return
	}
	if info, err := s.db.PlayInfo(ctx, src.file.ID); err == nil {
		p.req.Title = info.Title
		if info.Subtitle != "" {
			p.req.Title += " · " + info.Subtitle
		}
	}
	p.mode = "Converting"
	if direct {
		p.mode = "Direct play"
	}
	s.addPlay(p)
	slog.Info("jellyfin app playback", "client", client.Client, "file", src.file.ID, "direct", direct, "why", strings.Join(why, ","),
		"directRefused", noCopy(in.EnableDirectPlay), "copyRefused", noCopy(in.AllowVideoStreamCopy))

	for i, t := range src.tracks {
		if t.Type != "subtitle" {
			continue
		}
		m := src.dto["MediaStreams"].([]jm)[i]
		if !t.Text {
			m["DeliveryMethod"] = "Encode"
			continue
		}
		// VTT whatever the source: it's what Couchside converts to, and every app takes it.
		m["DeliveryMethod"], m["IsExternalUrl"] = "External", false
		m["DeliveryUrl"] = fmt.Sprintf("/Videos/%s/%s/Subtitles/%d/0/Stream.vtt?ApiKey=%s", src.item, src.id, i, token)
	}
	if sub != nil && sub.Text {
		// Reading a long film's embedded track takes minutes; start now.
		s.prepareSubtitle(r, src.file, sub.key)
	}
	dto := src.dto
	dto["SupportsDirectPlay"], dto["SupportsDirectStream"] = direct, direct
	dto["SupportsTranscoding"] = true
	if ai >= 0 {
		dto["DefaultAudioStreamIndex"] = ai
	}
	dto["DefaultSubtitleStreamIndex"] = si
	if !direct {
		if len(why) == 0 {
			why = []string{"DirectPlayError"}
		}
		dto["TranscodingUrl"] = fmt.Sprintf("/videos/%s/master.m3u8?MediaSourceId=%s&PlaySessionId=%s&ApiKey=%s&AudioStreamIndex=%d&SubtitleStreamIndex=%d&CopyTimestamps=true&TranscodeReasons=%s",
			src.item, src.id, p.id, token, ai, si, strings.Join(why, ","))
		dto["TranscodingSubProtocol"], dto["TranscodingContainer"] = "hls", "ts"
	}
	writeJSON(w, http.StatusOK, jm{"MediaSources": []jm{dto}, "PlaySessionId": p.id})
}

// hlsRequest is the conversion a file would need: its video copied when the
// app's HLS player takes it and it fits the bitrate, else encoded.
func (s *Server) hlsRequest(src source, video, audio *track, burn int, limit int64, takes hlsTakes, prof *deviceProfile) transcode.Request {
	req := transcode.Request{FileID: src.file.ID, Title: filepath.Base(src.file.Path), Path: src.file.Path, Duration: deref(src.file.DurationSec), BurnSubtitle: burn}
	rate, _ := src.dto["Bitrate"].(int64)
	fits := limit <= 0 || rate <= limit
	if video != nil && fits && slices.Contains(takes.video, normCodec(video.Codec)) && len(prof.codecFails(video, src.tracks, "ts")) == 0 {
		req.AllowCopyVideo = true
		if c := normCodec(video.Codec); c != "h264" || video.BitDepth > 8 {
			req.VideoCodecs = []string{video.Codec}
		}
	}
	if !fits {
		k := int(limit/1000) - 200 // leave room for the sound
		req.BitrateK = max(k, 300)
		switch {
		case req.BitrateK >= 6000:
			req.Height = 1080
		case req.BitrateK >= 2000:
			req.Height = 720
		case req.BitrateK >= 1000:
			req.Height = 480
		default:
			req.Height = 360
		}
		req.BitrateK = min(req.BitrateK, 20000)
	}
	if audio != nil {
		req.AudioIndex = audio.Index
	}
	req.AllowCopyAudio = slices.Contains(takes.audio, "aac") && (audio == nil || normCodec(audio.Codec) != "mp3" || slices.Contains(takes.audio, "mp3")) &&
		(audio == nil || !takes.stereo || audio.Channels <= 2)
	if !takes.stereo {
		for _, c := range takes.audio {
			if c == "ac3" || c == "eac3" {
				req.AudioCodecs = append(req.AudioCodecs, c)
			}
		}
	}
	return req
}

// --- media ---------------------------------------------------------------------------------

// jfStream serves the file itself.
func (s *Server) jfStream(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	files, err := s.jfVersions(r.Context(), ref)
	if err != nil {
		writeErr(w, err)
		return
	}
	id := int64(0)
	if want, ok := jfParse(jfParams(r).get("mediasourceid")); ok && want.kind == jfFile {
		for _, f := range files {
			if f.ID == want.id {
				id = f.ID
			}
		}
	} else if len(files) > 0 {
		id = files[0].ID
	}
	if id == 0 {
		writeErr(w, db.ErrNotFound)
		return
	}
	r2 := r.Clone(r.Context())
	r2.URL.RawQuery = "" // none of the app's parameters mean anything to stream
	chi.RouteContext(r2.Context()).URLParams.Add("id", strconv.FormatInt(id, 10))
	s.stream(w, r2)
}

// startPlay starts p's conversion, or finds the one running.
func (s *Server) startPlay(r *http.Request, p *jellyPlay) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.channel != "" {
		if p.sess != "" {
			if _, err := s.tv.LiveFile(p.sess, "index.m3u8"); err == nil {
				return p.sess, nil
			}
		}
		sess, err := s.tv.Watch(r.Context(), p.channel, p.watch)
		switch {
		case errors.Is(err, livetv.ErrNoTuner):
			return "", httpError{http.StatusServiceUnavailable, "All tuners are busy (recordings, other viewers or Plex). Try again when one frees up."}
		case errors.Is(err, livetv.ErrBusyEncoding):
			return "", httpError{http.StatusTooManyRequests, err.Error()}
		case err != nil:
			return "", err
		}
		p.sess = sess.ID
		return p.sess, nil
	}
	if p.sess != "" && s.tc.Get(p.sess) != nil {
		return p.sess, nil
	}
	req := p.req
	req.Owner = p.owner
	sess, err := s.tc.Create(r.Context(), req)
	if errors.Is(err, transcode.ErrBusy) {
		return "", httpError{http.StatusTooManyRequests, err.Error()}
	} else if err != nil {
		return "", err
	}
	p.sess = sess.ID
	return p.sess, nil
}

// jfPlaylist is the HLS playlist of a playback, Couchside's own with its
// segments' addresses rewritten.
func (s *Server) jfPlaylist(w http.ResponseWriter, r *http.Request) {
	q := jfParams(r)
	p := s.play(r.Context(), q.get("playsessionid"))
	if p == nil {
		writeErr(w, httpError{http.StatusNotFound, transcode.ErrNoSession.Error()})
		return
	}
	sid, err := s.startPlay(r, p)
	if err != nil {
		writeErr(w, err)
		return
	}
	var list []byte
	if p.channel != "" {
		s.presence.keepPlaying(r)
		path, err := s.tv.LiveFile(sid, "index.m3u8")
		if err == nil {
			list, err = os.ReadFile(path)
		}
		if err != nil {
			writeErr(w, httpError{http.StatusNotFound, "the channel's stream ended"})
			return
		}
	} else if sess := s.tc.Get(sid); sess != nil {
		list = sess.Playlist()
	} else {
		writeErr(w, httpError{http.StatusNotFound, transcode.ErrNoSession.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(jfRewrite(list, p.id, jfClientOf(r).Token))
}

// jfRewrite points a playlist's segments at jfSegment, with the token in
// each address, since a TV's player sends no headers of ours.
func jfRewrite(list []byte, play, token string) []byte {
	var out bytes.Buffer
	sc := bufio.NewScanner(bytes.NewReader(list))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			line = "hls/" + play + "/" + line + "?ApiKey=" + url.QueryEscape(token)
		}
		out.WriteString(line + "\n")
	}
	return out.Bytes()
}

func (s *Server) jfSegment(w http.ResponseWriter, r *http.Request) {
	p := s.play(r.Context(), chi.URLParam(r, "play"))
	if p == nil {
		writeErr(w, httpError{http.StatusNotFound, transcode.ErrNoSession.Error()})
		return
	}
	rc := chi.RouteContext(r.Context())
	if p.channel != "" {
		p.mu.Lock()
		sid := p.sess
		p.mu.Unlock()
		rc.URLParams.Add("sid", sid)
		rc.URLParams.Add("file", chi.URLParam(r, "seg"))
		s.tvLiveFile(w, r)
		return
	}
	sid, err := s.startPlay(r, p)
	if err != nil {
		writeErr(w, err)
		return
	}
	rc.URLParams.Add("sid", sid)
	s.hlsSegment(w, r)
}

func (s *Server) jfStopEncoding(w http.ResponseWriter, r *http.Request) {
	q := jfParams(r)
	for _, k := range []string{"playsessionid", "livestreamid"} {
		if p := s.play(r.Context(), q.get(k)); p != nil {
			s.endPlay(p)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- subtitles --------------------------------------------------------------------------------

// subtitleRequest is r as a request for Couchside's own VTT of a track.
func subtitleRequest(r *http.Request, file int64, key, query string) *http.Request {
	rc := chi.NewRouteContext()
	rc.URLParams.Add("id", strconv.FormatInt(file, 10))
	rc.URLParams.Add("key", key+".vtt")
	r2 := r.Clone(context.WithValue(r.Context(), chi.RouteCtxKey, rc))
	r2.Method, r2.URL.RawQuery = http.MethodGet, query
	return r2
}

// memWriter collects an answer made by another handler.
type memWriter struct {
	h    http.Header
	code int
	bytes.Buffer
}

func newMemWriter() *memWriter { return &memWriter{h: http.Header{}, code: http.StatusOK} }

func (m *memWriter) Header() http.Header { return m.h }
func (m *memWriter) WriteHeader(c int)   { m.code = c }

func (s *Server) prepareSubtitle(r *http.Request, f db.File, key string) {
	s.subtitleVTT(newMemWriter(), subtitleRequest(r, f.ID, key, "prepare=1"))
}

func (s *Server) jfSubtitle(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	src, err := s.findSource(r.Context(), ref, chi.URLParam(r, "source"))
	if err != nil {
		writeErr(w, err)
		return
	}
	i, err := strconv.Atoi(chi.URLParam(r, "index"))
	if err != nil || i < 0 || i >= len(src.tracks) || src.tracks[i].key == "" || !src.tracks[i].Text {
		writeErr(w, db.ErrNotFound)
		return
	}
	req := subtitleRequest(r, src.file.ID, src.tracks[i].key, "")
	switch chi.URLParam(r, "format") {
	case "vtt":
		s.subtitleVTT(w, req)
	case "js", "json":
		// The web client draws some subtitles itself, from a list of cues.
		req.Header.Del("Range")
		req.Header.Del("If-Modified-Since")
		m := newMemWriter()
		s.subtitleVTT(m, req)
		if m.code != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(m.code)
			_, _ = w.Write(m.Bytes())
			return
		}
		writeJSON(w, http.StatusOK, jm{"TrackEvents": vttCues(&m.Buffer)})
	default:
		writeErr(w, db.ErrNotFound)
	}
}

var reCue = regexp.MustCompile(`^((?:\d+:)?\d+:\d+\.\d+)\s+-->\s+((?:\d+:)?\d+:\d+\.\d+)`)

func vttCues(r io.Reader) []jm {
	out := []jm{}
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	var cur jm
	var text []string
	flush := func() {
		if cur != nil && len(text) > 0 {
			cur["Id"], cur["Text"] = strconv.Itoa(len(out)+1), strings.Join(text, "\n")
			out = append(out, cur)
		}
		cur, text = nil, nil
	}
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if m := reCue.FindStringSubmatch(line); m != nil {
			flush()
			cur = jm{"StartPositionTicks": cueTicks(m[1]), "EndPositionTicks": cueTicks(m[2])}
		} else if line == "" {
			flush()
		} else if cur != nil {
			text = append(text, line)
		}
	}
	flush()
	return out
}

func cueTicks(v string) int64 {
	sec := 0.0
	for _, p := range strings.Split(v, ":") {
		n, _ := strconv.ParseFloat(p, 64)
		sec = sec*60 + n
	}
	return toTicks(sec)
}

// --- seek-bar thumbnails, intros and credits -----------------------------------------------------

// jfTrickplay describes a file's preview thumbnails, or nil.
func (s *Server) jfTrickplay(f db.File) jm {
	ix := worker.Trickplay(s.cfg.CacheDir, f)
	if ix == nil {
		return nil
	}
	return jm{strconv.Itoa(ix.Width): jm{"Width": ix.Width, "Height": ix.Height, "TileWidth": ix.Cols, "TileHeight": ix.Rows,
		"ThumbnailCount": ix.Count, "Interval": ix.Interval * 1000, "Bandwidth": 0}}
}

func (s *Server) jfTrickSheet(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	files, err := s.jfVersions(r.Context(), ref)
	if err != nil || len(files) == 0 {
		writeErr(w, db.ErrNotFound)
		return
	}
	id := files[0].ID
	if want, ok := jfParse(jfParams(r).get("mediasourceid")); ok && want.kind == jfFile {
		for _, f := range files {
			if f.ID == want.id {
				id = f.ID
			}
		}
	}
	rc := chi.RouteContext(r.Context())
	rc.URLParams.Add("id", strconv.FormatInt(id, 10))
	rc.URLParams.Add("name", chi.URLParam(r, "sheet"))
	s.trickplayFile(w, r)
}

func (s *Server) jfSegments(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx, out := r.Context(), []jm{}
	if ref.kind == jfChannel || ref.kind == jfProgram {
		jfList(w, out, 0, 0)
		return
	}
	files, err := s.jfVersions(ctx, ref)
	if err != nil {
		writeErr(w, err)
		return
	}
	if len(files) > 0 {
		s.readChapters(ctx, files[0])
		segs, err := s.db.FileSegments(ctx, files[0].ID)
		if err != nil {
			writeErr(w, err)
			return
		}
		add := func(typ string, from, to float64) {
			out = append(out, jm{"Id": jfID2(jfFile, files[0].ID, len(out)+1), "ItemId": jfID2(ref.kind, ref.id, ref.season), "Type": typ,
				"StartTicks": toTicks(from), "EndTicks": toTicks(to)})
		}
		for _, g := range segs {
			typ := "Intro"
			if g.Kind == "credits" {
				typ = "Outro"
			}
			add(typ, g.Start, g.End)
		}
		// A recording's commercial breaks, as Couchside's own players skip them.
		breaks, done, err := s.db.Commercials(ctx, files[0].ID)
		if err == nil && done {
			dismissed, _ := s.db.CommercialDismissals(ctx, files[0].ID)
			for _, b := range withoutDismissed(s.trimBreaks(ctx, breaks), dismissed) {
				add("Commercial", b.Start, b.End)
			}
		}
	}
	jfList(w, out, len(out), 0)
}

// --- progress ------------------------------------------------------------------------------------

// jfPlaying takes an app's reports: it started, where it is, it stopped.
func (s *Server) jfPlaying(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ItemId, MediaSourceId, PlaySessionId, LiveStreamId, PlayMethod string
		PositionTicks                                                  *looseInt
		IsPaused                                                       bool
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	ctx := r.Context()
	stopped := strings.HasSuffix(r.URL.Path, "/stopped")
	p := s.play(ctx, in.PlaySessionId)
	if p == nil {
		p = s.play(ctx, in.LiveStreamId)
	}
	if stopped && p != nil {
		defer s.forgetPlay(p) // so a player's last request doesn't start it again
	}
	ref, ok := jfParse(in.ItemId)
	if !ok {
		writeErr(w, badRequest("unknown item"))
		return
	}
	if ref.kind == jfChannel || ref.kind == jfProgram {
		s.jfLivePlaying(r, ref, stopped)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	files, err := s.jfVersions(ctx, ref)
	if err != nil {
		writeErr(w, err)
		return
	}
	if len(files) == 0 {
		writeErr(w, db.ErrNotFound)
		return
	}
	f := files[0]
	if want, ok := jfParse(in.MediaSourceId); ok && want.kind == jfFile {
		for _, x := range files {
			if x.ID == want.id {
				f = x
			}
		}
	}
	pos, dur := 0.0, deref(f.DurationSec)
	if in.PositionTicks != nil {
		pos = max(0, float64(*in.PositionTicks)/ticks)
	}
	if dur > 0 {
		pos = min(pos, dur)
	}
	if stopped {
		s.presence.setPlaying(r, nil)
	} else {
		pl := &playing{Kind: "file", FileID: f.ID, Position: pos, Duration: dur, Paused: in.IsPaused, Mode: "Jellyfin app"}
		if p != nil {
			pl.Mode = p.mode
		}
		s.presence.setPlaying(r, pl)
	}
	// A report without a place in the file (it just started, or never got
	// going) mustn't wipe where the profile was.
	if pos > 0 {
		if err := s.db.SaveProgress(ctx, f.ID, pos, dur); err != nil {
			writeErr(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

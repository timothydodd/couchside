package api

import (
	"encoding/binary"
	"encoding/hex"
	"hash/fnv"
	"strings"
)

// Jellyfin's ids are GUIDs. Ours are made from what they stand for, so
// nothing has to be stored: two marker bytes, the kind, a spare byte, a
// 4-byte extra (a season's number) and the 8-byte id. A channel's number
// ("5.1") takes the last 12 bytes as text.
type jfKind byte

const (
	jfUser        jfKind = iota + 1
	jfView               // viewMovies…
	jfMovieSeries        // a title: a movie or a series
	jfSeason
	jfEpisode
	jfFile // one copy, part or extra of a title
	jfChannel
	jfProgram
	jfPerson
	jfGenreKind
	jfRoot
)

const (
	viewMovies = 1
	viewShows  = 2
	viewLiveTV = 3
)

// jref is what an id stands for.
type jref struct {
	kind    jfKind
	id      int64
	season  int
	channel string
}

func jfID(k jfKind, id int64) string { return jfID2(k, id, 0) }

func jfID2(k jfKind, id int64, extra int) string {
	var b [16]byte
	b[0], b[1], b[2] = 0xc0, 0x5d, byte(k)
	binary.BigEndian.PutUint32(b[4:], uint32(int32(extra)))
	binary.BigEndian.PutUint64(b[8:], uint64(id))
	return hex.EncodeToString(b[:])
}

func jfSeasonID(series int64, season int) string { return jfID2(jfSeason, series, season) }

func jfChannelID(number string) string {
	var b [16]byte
	b[0], b[1], b[2] = 0xc0, 0x5d, byte(jfChannel)
	copy(b[4:], number)
	return hex.EncodeToString(b[:])
}

func jfGenreID(name string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.ToLower(name)))
	return jfID(jfGenreKind, int64(h.Sum64()))
}

// jfParse reads an id, with or without dashes and in any case. ok is false
// for one that isn't ours.
func jfParse(s string) (jref, bool) {
	s = strings.ReplaceAll(strings.TrimSpace(s), "-", "")
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 16 || b[0] != 0xc0 || b[1] != 0x5d || b[2] == 0 || b[2] > byte(jfRoot) {
		return jref{}, false
	}
	ref := jref{kind: jfKind(b[2])}
	if ref.kind == jfChannel {
		ref.channel = strings.TrimRight(string(b[4:]), "\x00")
		return ref, ref.channel != ""
	}
	ref.season = int(int32(binary.BigEndian.Uint32(b[4:])))
	ref.id = int64(binary.BigEndian.Uint64(b[8:]))
	return ref, true
}

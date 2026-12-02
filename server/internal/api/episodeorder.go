package api

import (
	"net/http"
	"strings"

	"github.com/timothydodd/couchside/internal/db"
)

// getEpisodeOrder returns a show's hand-set episode order (admins): the
// list as it was typed, and how it fits the episodes here.
func (s *Server) getEpisodeOrder(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	o, err := s.db.EpisodeOrder(r.Context(), id)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

// setEpisodeOrder saves a show's episode order (admins): lines of
// "s01e02 Title", each matched to an episode by title, which is then listed
// and played under that number. The files and the provider match keep their
// own numbering. An empty text removes the order.
func (s *Server) setEpisodeOrder(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var in struct {
		Text string `json:"text"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	text := strings.TrimSpace(strings.ReplaceAll(in.Text, "\r\n", "\n"))
	if len(text) > 400_000 {
		writeErr(w, badRequest("the list is too long"))
		return
	}
	if lines, _ := db.ParseEpisodeOrder(text); text != "" && len(lines) == 0 {
		writeErr(w, badRequest(`no line reads as an episode: write each as "s01e02 Title"`))
		return
	}
	o, err := s.db.SetEpisodeOrder(r.Context(), id, text)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

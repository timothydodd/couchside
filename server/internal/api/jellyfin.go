package api

import (
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/timothydodd/couchside/internal/db"
)

// Jellyfin compatibility (COUCHSIDE_JELLYFIN, off by default): the part of
// Jellyfin's HTTP API that its TV apps need to sign in, browse, play movies
// and shows, and watch live TV, answered from Couchside's own library. It is
// written from what the apps ask for, not from Jellyfin's code.
//
//   - jellyfin.go        routing, the server's identity, the web client's files
//   - jellyfin_auth.go   sign-in and tokens
//   - jellyfin_ids.go    Jellyfin's 32-digit ids for Couchside's numbers
//   - jellyfin_items.go  browsing
//   - jellyfin_dto.go    Couchside's titles in Jellyfin's shapes
//   - jellyfin_play.go   what plays directly, HLS, subtitles, progress
//   - jellyfin_profile.go  a client's capabilities against a file
//   - jellyfin_tv.go     channels and the guide
//
// The apps expect the API at the root of the address they're given, in any
// letter case, so it's tried before Couchside's own routes. The paths don't
// overlap with /api; where they overlap with pages of the web UI
// (/livetv/channels), a browser opening a page gets the page.

// jellyfinVersion is the Jellyfin release whose API this follows. The apps
// refuse servers older than they support.
const jellyfinVersion = "12.4.0"

// jm is a Jellyfin JSON object.
type jm = map[string]any

type jellyState struct {
	mu      sync.Mutex
	kept    map[string]time.Time // sessions whose expiry was moved lately
	plays   map[string]*jellyPlay
	media   map[int64]jellyMedia // probed tracks, by file
	unknown map[string]bool      // requests not supported that were logged already
}

// jellyfinRoots are the first path segments of Jellyfin's API.
var jellyfinRoots = map[string]bool{}

func init() {
	for _, s := range strings.Fields(`web system users userviews useritems userplayeditems userfavoriteitems items shows movies
		videos audio livetv livestreams sessions playingitems displaypreferences quickconnect branding localization persons genres
		studios artists years mediasegments playlists collections playback library scheduledtasks socket syncplay clientlog
		fallbackfont search trailers channels devices musicgenres startup notifications auth plugins packages environment emby
		mediabrowser`) {
		jellyfinRoots[s] = true
	}
}

// jellyfin answers Jellyfin apps, and passes everything else on.
func (s *Server) jellyfin(next http.Handler) http.Handler {
	if !s.cfg.Jellyfin {
		return next
	}
	mux := s.jellyfinRoutes()
	if !s.jellyfinWebReady() {
		slog.Info("Jellyfin apps can connect; the LG app also needs Jellyfin's web client on this server (docs/jellyfin.md)", "folder", s.cfg.JellyfinWeb)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := jellyfinPath(r.URL.Path)
		root, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
		if !jellyfinRoots[root] || (root != "web" && opensPage(r)) {
			next.ServeHTTP(w, r)
			return
		}
		r2 := r.Clone(r.Context())
		if root != "web" { // its files keep their letter case
			r2.URL.Path, r2.URL.RawPath = p, ""
		}
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		mux.ServeHTTP(ww, r2)
		// Missing pictures are normal, and the web client keeps trying /socket.
		if ww.Status() >= 400 && root != "web" && root != "socket" && !strings.Contains(p, "/images/") {
			slog.Warn("jellyfin app request failed", "method", r.Method, "path", p, "status", ww.Status(), "took", time.Since(start))
		}
	})
}

// opensPage reports whether a browser is opening an address as a page,
// rather than an app or a script asking for data.
func opensPage(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if d := r.Header.Get("Sec-Fetch-Dest"); d != "" {
		return d == "document" || d == "iframe"
	}
	// Browsers leave that header out over plain HTTP to a LAN address, which is
	// how most TVs connect, and older ones never send it. Opening a page asks
	// for text/html first; Jellyfin's web client has it last, after JSON, in
	// every request it makes.
	return r.Header.Get("Authorization") == "" && strings.HasPrefix(strings.TrimSpace(r.Header.Get("Accept")), "text/html")
}

// jellyfinPath puts a path in the one form the routes are written in: lower
// case, no trailing slash, no /emby prefix, and the older
// /users/{id}/items… spelling as its current one.
func jellyfinPath(p string) string {
	p = path.Clean("/" + strings.ToLower(p))
	for _, pre := range []string{"/emby/", "/mediabrowser/"} {
		if rest, ok := strings.CutPrefix(p, pre); ok {
			p = "/" + rest
		}
	}
	seg := strings.Split(p[1:], "/")
	if len(seg) >= 3 && seg[0] == "users" {
		rest := strings.Join(seg[3:], "/")
		switch seg[2] {
		case "items":
			if rest == "resume" {
				return "/useritems/resume"
			}
			return path.Clean("/items/" + rest)
		case "views":
			return "/userviews"
		case "playeditems":
			return "/userplayeditems/" + rest
		case "favoriteitems":
			return "/userfavoriteitems/" + rest
		}
	}
	return p
}

func (s *Server) jellyfinRoutes() http.Handler {
	r := chi.NewRouter()
	r.Use(s.realIP, middleware.Recoverer, securityHeaders, jellyfinCORS, middleware.GetHead,
		middleware.Compress(5, "application/json", "application/vnd.apple.mpegurl", "text/vtt", "text/css", "text/javascript", "application/javascript"))

	r.Get("/web", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/web/", http.StatusFound) })
	r.Get("/web/*", s.jellyfinWeb)

	r.Group(func(r chi.Router) {
		r.Use(middleware.NoCache)
		// Open, as in Jellyfin: what server this is, and signing in.
		r.Get("/system/info/public", s.jfPublicInfo)
		r.HandleFunc("/system/ping", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, "Jellyfin Server") })
		r.Get("/users/public", s.jfPublicUsers)
		r.Post("/users/authenticatebyname", s.jfLogin)
		r.Post("/users/authenticatewithquickconnect", s.jfQuickLogin)
		r.Get("/quickconnect/enabled", jfAnswer(true))
		r.Post("/quickconnect/initiate", s.jfQuickStart)
		r.Get("/quickconnect/connect", s.jfQuickPoll)
		r.Get("/branding/configuration", jfAnswer(jm{"LoginDisclaimer": "", "CustomCss": "", "SplashscreenEnabled": false}))
		r.Get("/branding/css", jfCSS)
		r.Get("/branding/css.css", jfCSS)
		r.Get("/localization/options", jfAnswer([]any{jm{"Name": "English", "Value": "en-US"}}))
	})
	// Open, like Couchside's artwork: an image node sends no token.
	r.Get("/items/{id}/images/{type}", s.jfImage)
	r.Get("/items/{id}/images/{type}/{index}", s.jfImage)

	r.Group(func(r chi.Router) {
		r.Use(s.jfAuthenticate, s.presence.track)
		r.Group(func(r chi.Router) {
			r.Use(middleware.NoCache)
			s.jfUserRoutes(r)
		})
		// Media: ranges and caching are the handlers' business.
		r.Get("/videos/{id}/stream", s.jfStream)
		r.Get("/videos/{id}/stream.{ext}", s.jfStream)
		r.Get("/videos/{id}/master.m3u8", s.jfPlaylist)
		r.Get("/videos/{id}/live.m3u8", s.jfPlaylist) // the web client asks for live TV here first
		r.Get("/videos/{id}/main.m3u8", s.jfPlaylist)
		r.Get("/videos/{id}/hls/{play}/{seg}", s.jfSegment)
		r.Get("/videos/{id}/trickplay/{width}/{sheet}", s.jfTrickSheet)
		r.Get("/videos/{id}/{source}/subtitles/{index}/stream.{format}", s.jfSubtitle)
		r.Get("/videos/{id}/{source}/subtitles/{index}/{start}/stream.{format}", s.jfSubtitle)
	})
	unknown := func(w http.ResponseWriter, r *http.Request) {
		s.jellyfinUnknown(r)
		writeErr(w, httpError{http.StatusNotFound, "Couchside doesn't have this part of Jellyfin's API"})
	}
	r.NotFound(unknown)
	r.MethodNotAllowed(unknown)
	return r
}

// jfUserRoutes are for anyone signed in.
func (s *Server) jfUserRoutes(r chi.Router) {
	r.Get("/system/info", s.jfInfo)
	r.Get("/system/endpoint", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, jm{"IsLocal": false, "IsInNetwork": localClient(r)})
	})
	r.Get("/system/configuration", jfAnswer(jm{"EnableFolderView": false, "ServerName": s.cfg.ServerName, "QuickConnectAvailable": true}))
	r.Get("/system/configuration/{name}", jfAnswer(jm{}))
	r.Get("/playback/bitratetest", jfBitrateTest)

	r.Get("/users", s.jfMeList)
	r.Get("/users/me", s.jfMe)
	r.Get("/users/{uid}", s.jfMe)
	r.Post("/users/configuration", jfDone)
	r.Post("/users/{uid}/configuration", jfDone)
	r.Get("/users/{uid}/groupingoptions", jfAnswer([]any{}))
	r.Get("/displaypreferences/{id}", s.jfGetPrefs)
	r.Post("/displaypreferences/{id}", s.jfSetPrefs)
	r.Get("/localization/cultures", jfAnswer(jfCultures))
	r.Get("/localization/countries", jfAnswer([]any{}))
	r.Get("/localization/parentalratings", jfAnswer([]any{}))

	r.Post("/sessions/logout", s.jfLogout)
	r.Get("/sessions", jfAnswer([]any{}))
	r.Post("/sessions/capabilities", jfDone)
	r.Post("/sessions/capabilities/full", jfDone)
	r.Post("/sessions/viewing", jfDone)
	r.Post("/sessions/playing", s.jfPlaying)
	r.Post("/sessions/playing/progress", s.jfPlaying)
	r.Post("/sessions/playing/stopped", s.jfPlaying)
	r.Post("/sessions/playing/ping", jfDone)
	r.Post("/clientlog/document", jfDone)

	r.Get("/userviews", s.jfViews)
	r.Get("/userviews/groupingoptions", jfAnswer([]any{}))
	r.Get("/items", s.jfItems)
	r.Get("/items/latest", s.jfLatest)
	r.Get("/items/filters", s.jfFilters)
	r.Get("/items/filters2", s.jfFilters)
	r.Get("/items/suggestions", s.jfSuggestions)
	r.Get("/items/root", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, jm{"Id": jfID(jfRoot, 1), "Name": "Media Folders", "Type": "UserRootFolder", "IsFolder": true, "ServerId": s.jfServerID()})
	})
	r.Get("/items/{id}", s.jfItem)
	r.Get("/items/{id}/similar", s.jfSimilar)
	r.Get("/movies/{id}/similar", s.jfSimilar)
	r.Get("/shows/{id}/similar", s.jfSimilar)
	r.Get("/items/{id}/specialfeatures", s.jfExtras)
	r.Get("/items/{id}/localtrailers", jfAnswer([]any{}))
	r.Get("/items/{id}/intros", jfEmpty)
	r.Get("/items/{id}/collections", jfEmpty)
	r.Get("/items/{id}/ancestors", s.jfAncestors)
	r.Get("/items/{id}/thememedia", func(w http.ResponseWriter, r *http.Request) {
		none := jm{"Items": []any{}, "TotalRecordCount": 0, "OwnerId": chi.URLParam(r, "id")}
		writeJSON(w, http.StatusOK, jm{"ThemeVideosResult": none, "ThemeSongsResult": none, "SoundtrackSongsResult": none})
	})
	r.Get("/items/{id}/themesongs", jfEmpty)
	r.Post("/items/{id}/playbackinfo", s.jfPlaybackInfo)
	r.Get("/items/{id}/playbackinfo", s.jfPlaybackInfo)
	r.Get("/videos/{id}/additionalparts", s.jfParts)
	r.Delete("/videos/activeencodings", s.jfStopEncoding)
	r.Post("/livestreams/close", s.jfStopEncoding)
	r.Get("/mediasegments/{id}", s.jfSegments)

	r.Get("/useritems/resume", s.jfResume)
	r.Get("/useritems/{id}/userdata", s.jfUserDataOf)
	r.Post("/userplayeditems/{id}", s.jfPlayed)
	r.Delete("/userplayeditems/{id}", s.jfPlayed)
	r.Post("/userfavoriteitems/{id}", s.jfFavorite)
	r.Delete("/userfavoriteitems/{id}", s.jfFavorite)

	r.Get("/shows/nextup", s.jfNextUp)
	r.Get("/shows/upcoming", jfEmpty)
	r.Get("/shows/{id}/seasons", s.jfSeasons)
	r.Get("/shows/{id}/episodes", s.jfEpisodes)
	r.Get("/movies/recommendations", jfAnswer([]any{}))
	r.Get("/genres", s.jfGenres)
	r.Get("/genres/{name}", s.jfGenre)
	r.Get("/persons", s.jfPersons)
	r.Get("/search/hints", s.jfSearchHints)

	r.Get("/livetv/info", s.jfTVInfo)
	r.Get("/livetv/guideinfo", s.jfGuideInfo)
	r.Get("/livetv/channels", s.jfChannels)
	r.Get("/livetv/channels/{id}", s.jfItem)
	r.Get("/livetv/programs", s.jfPrograms)
	r.Post("/livetv/programs", s.jfPrograms)
	r.Get("/livetv/programs/recommended", s.jfProgramsNow)
	r.Get("/livetv/programs/{id}", s.jfItem)

	// Things Couchside doesn't have. The apps list them all the same.
	for _, p := range []string{"/studios", "/artists", "/artists/albumartists", "/years", "/musicgenres", "/trailers", "/channels",
		"/playlists", "/playlists/{id}/items", "/collections", "/devices", "/livetv/recordings", "/livetv/recordings/folders",
		"/livetv/recordings/series", "/livetv/timers", "/livetv/seriestimers"} {
		r.Get(p, jfEmpty)
	}
	for _, p := range []string{"/scheduledtasks", "/syncplay/list", "/fallbackfont/fonts", "/library/mediafolders", "/plugins",
		"/notifications/types"} {
		r.Get(p, jfAnswer([]any{}))
	}
}

// jellyfinUnknown logs a request this doesn't support, once each, so a
// report of something missing in an app can be followed up.
func (s *Server) jellyfinUnknown(r *http.Request) {
	seg := strings.Split(r.URL.Path, "/")
	for i, x := range seg {
		if len(x) >= 20 {
			seg[i] = "{id}"
		}
	}
	k := r.Method + " " + clip(strings.Join(seg, "/"), 120)
	s.jelly.mu.Lock()
	defer s.jelly.mu.Unlock()
	if s.jelly.unknown[k] || len(s.jelly.unknown) >= 200 {
		return
	}
	if s.jelly.unknown == nil {
		s.jelly.unknown = map[string]bool{}
	}
	s.jelly.unknown[k] = true
	slog.Info("a Jellyfin app asked for something Couchside doesn't have", "request", k)
}

// jellyfinCORS lets the LG app, which runs from the TV (Origin null), read
// answers, as tvAppCORS does for /api.
func jellyfinCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o := r.Header.Get("Origin")
		if !tvAppOrigin(o) {
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", o)
		h.Add("Vary", "Origin")
		h.Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Retry-After")
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Range, X-Emby-Authorization, X-Emby-Token, X-MediaBrowser-Token")
			h.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// jellyfinWebReady reports whether Jellyfin's web client is in its folder.
func (s *Server) jellyfinWebReady() bool {
	if s.cfg.JellyfinWeb == "" {
		return false
	}
	for _, f := range []string{"index.html", "manifest.json", "config.json"} {
		if st, err := os.Stat(filepath.Join(s.cfg.JellyfinWeb, f)); err != nil || st.IsDir() {
			return false
		}
	}
	return true
}

// jellyfinWeb serves Jellyfin's web client, which the LG app opens in a
// frame of its own page. Couchside doesn't ship it.
func (s *Server) jellyfinWeb(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(r.URL.Path, "/web/configurationpages") {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	if !s.jellyfinWebReady() {
		http.Error(w, "Jellyfin's web client isn't on this server. The LG app needs it; docs/jellyfin.md says how to add it.", http.StatusNotFound)
		return
	}
	// The app's own page is on the TV (file://), so "same origin" would
	// refuse its frame. Nothing here acts on a cookie, so a frame on another
	// site can't use anyone's sign-in to Couchside.
	w.Header().Del("X-Frame-Options")
	name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/web")
	if name = strings.TrimPrefix(name, "/"); name == "" {
		name = "index.html"
	}
	for _, seg := range strings.Split(name, "/") {
		if strings.HasPrefix(seg, ".") {
			http.NotFound(w, r)
			return
		}
	}
	// A root refuses any path, or link, that leads out of the folder.
	root, err := os.OpenRoot(s.cfg.JellyfinWeb)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer root.Close()
	fsys := root.FS()
	if st, err := fs.Stat(fsys, name); err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache") // ask each time; unchanged files answer 304
	if name == "index.html" {
		// ServeFileFS redirects …/index.html to the folder, which loses nothing
		// in a browser but confuses the app's frame.
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			writeErr(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(b)
		return
	}
	http.ServeFileFS(w, r, fsys, name)
}

// --- small answers ------------------------------------------------------------

func jfAnswer(v any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, v) }
}

func jfDone(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }

func jfEmpty(w http.ResponseWriter, r *http.Request) { jfList(w, []jm{}, 0, 0) }

func jfCSS(w http.ResponseWriter, r *http.Request) { w.Header().Set("Content-Type", "text/css") }

// jfList answers a page of a list.
func jfList(w http.ResponseWriter, items []jm, total, start int) {
	if items == nil {
		items = []jm{}
	}
	writeJSON(w, http.StatusOK, jm{"Items": items, "TotalRecordCount": total, "StartIndex": start})
}

// jfBitrateTest sends bytes for the web client to time.
func jfBitrateTest(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(jfParams(r).get("size"))
	n = min(max(n, 1), 10_000_000)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(n))
	buf := make([]byte, 64<<10)
	for n > 0 {
		k, err := w.Write(buf[:min(n, len(buf))])
		if err != nil {
			return
		}
		n -= k
	}
}

// params are a request's query parameters by lower-case name; the apps
// write the same one in different cases.
type params map[string][]string

func jfParams(r *http.Request) params {
	p := params{}
	for k, v := range r.URL.Query() {
		k = strings.ToLower(k)
		p[k] = append(p[k], v...)
	}
	return p
}

// get is a parameter's value; the Roku app sends some as "null" or a space.
func (p params) get(k string) string {
	if v := p[k]; len(v) > 0 {
		if s := strings.TrimSpace(v[0]); !strings.EqualFold(s, "null") && s != "undefined" && s != "invalid" {
			return s
		}
	}
	return ""
}

func (p params) int(k string, def int) int {
	if n, err := strconv.Atoi(p.get(k)); err == nil {
		return n
	}
	return def
}

// bool reads true or false; nil when it isn't given.
func (p params) bool(k string) *bool {
	if b, err := strconv.ParseBool(strings.ToLower(p.get(k))); err == nil {
		return &b
	}
	return nil
}

// list is a parameter that holds several values, repeated or separated by sep.
func (p params) list(k, sep string) []string {
	var out []string
	for _, v := range p[k] {
		for _, x := range strings.Split(v, sep) {
			if x = strings.TrimSpace(x); x != "" && !strings.EqualFold(x, "null") {
				out = append(out, x)
			}
		}
	}
	return out
}

// page cuts list to the request's startIndex and limit.
func page[T any](list []T, p params) ([]T, int) {
	start := min(max(p.int("startindex", 0), 0), len(list))
	list = list[start:]
	if n := p.int("limit", 0); n > 0 && n < len(list) {
		list = list[:n]
	}
	return list, start
}

// --- the server ----------------------------------------------------------------

func (s *Server) jfServerID() string { return strings.ReplaceAll(s.cfg.ServerID, "-", "") }

func (s *Server) jfInfoMap(r *http.Request) jm {
	scheme := "http"
	if isHTTPS(r) {
		scheme = "https"
	}
	u := url.URL{Scheme: scheme, Host: r.Host}
	return jm{"LocalAddress": u.String(), "ServerName": s.cfg.ServerName, "Version": jellyfinVersion, "ProductName": "Jellyfin Server",
		"OperatingSystem": "", "Id": s.jfServerID(), "StartupWizardCompleted": true}
}

func (s *Server) jfPublicInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.jfInfoMap(r))
}

func (s *Server) jfInfo(w http.ResponseWriter, r *http.Request) {
	out := s.jfInfoMap(r)
	for k, v := range (jm{"HasPendingRestart": false, "IsShuttingDown": false, "SupportsLibraryMonitor": false, "WebSocketPortNumber": 0,
		"CanSelfRestart": false, "CanLaunchWebBrowser": false, "HasUpdateAvailable": false, "CompletedInstallations": []any{},
		"CastReceiverApplications": []any{}, "SystemArchitecture": "X64"}) {
		out[k] = v
	}
	writeJSON(w, http.StatusOK, out)
}

// --- display preferences --------------------------------------------------------

// The apps keep their settings on the server ("display preferences"). They
// go in the profile's prefs, under "jellyfin", so they leave with it.
const (
	jfPrefMax  = 16 << 10 // one app's settings for one page
	jfPrefKeys = 40
)

func jfPrefKey(r *http.Request) string {
	return clip(chi.URLParam(r, "id"), 64) + "|" + clip(strings.ToLower(jfParams(r).get("client")), 32)
}

func (s *Server) jfPrefs(r *http.Request) (map[string]json.RawMessage, error) {
	p, err := s.db.Profile(r.Context(), db.ProfileID(r.Context()))
	if err != nil {
		return nil, err
	}
	var all struct {
		Jellyfin map[string]json.RawMessage `json:"jellyfin"`
	}
	_ = json.Unmarshal(p.Prefs, &all)
	return all.Jellyfin, nil
}

func (s *Server) jfGetPrefs(w http.ResponseWriter, r *http.Request) {
	all, err := s.jfPrefs(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	out := jm{"Id": chi.URLParam(r, "id"), "SortBy": "SortName", "SortOrder": "Ascending", "RememberIndexing": false, "RememberSorting": false,
		"PrimaryImageHeight": 250, "PrimaryImageWidth": 250, "ScrollDirection": "Horizontal", "ShowBackdrop": true, "ShowSidebar": false,
		"CustomPrefs": jm{}, "Client": jfParams(r).get("client")}
	if raw, ok := all[jfPrefKey(r)]; ok {
		_ = json.Unmarshal(raw, &out)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) jfSetPrefs(w http.ResponseWriter, r *http.Request) {
	var in jm
	if err := decode(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	// json_patch drops null members, which is what they mean here too.
	b, err := json.Marshal(in)
	if err != nil || len(b) > jfPrefMax {
		writeErr(w, badRequest("those settings are too big to keep"))
		return
	}
	all, err := s.jfPrefs(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	k := jfPrefKey(r)
	if _, known := all[k]; !known && len(all) >= jfPrefKeys {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	patch, _ := json.Marshal(jm{"jellyfin": map[string]json.RawMessage{k: b}})
	if _, err := s.db.MergeProfilePrefs(r.Context(), db.ProfileID(r.Context()), patch); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// jfCultures are the languages the apps offer for audio and subtitles.
var jfCultures = func() []jm {
	out := []jm{}
	for _, l := range [][]string{{"English", "en", "eng"}, {"Spanish", "es", "spa"}, {"French", "fr", "fre", "fra"}, {"German", "de", "ger", "deu"},
		{"Italian", "it", "ita"}, {"Portuguese", "pt", "por"}, {"Dutch", "nl", "dut", "nld"}, {"Swedish", "sv", "swe"}, {"Norwegian", "no", "nor"},
		{"Danish", "da", "dan"}, {"Finnish", "fi", "fin"}, {"Polish", "pl", "pol"}, {"Czech", "cs", "cze", "ces"}, {"Hungarian", "hu", "hun"},
		{"Greek", "el", "gre", "ell"}, {"Turkish", "tr", "tur"}, {"Russian", "ru", "rus"}, {"Ukrainian", "uk", "ukr"}, {"Arabic", "ar", "ara"},
		{"Hebrew", "he", "heb"}, {"Hindi", "hi", "hin"}, {"Japanese", "ja", "jpn"}, {"Korean", "ko", "kor"}, {"Chinese", "zh", "chi", "zho"},
		{"Thai", "th", "tha"}, {"Vietnamese", "vi", "vie"}, {"Indonesian", "id", "ind"}, {"Romanian", "ro", "rum", "ron"}} {
		out = append(out, jm{"Name": l[0], "DisplayName": l[0], "TwoLetterISOLanguageName": l[1], "ThreeLetterISOLanguageName": l[2],
			"ThreeLetterISOLanguageNames": l[2:]})
	}
	return out
}()

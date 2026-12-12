package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/timothydodd/couchside/internal/auth"
	"github.com/timothydodd/couchside/internal/db"
)

// Signing in from a Jellyfin app makes an ordinary TV session, listed and
// ended like any other. Jellyfin's tokens don't expire and its apps can't
// renew one, so the access token given to them lasts as long as the session:
// it's checked against the session on every request, as all of ours are, and
// using it keeps the session alive (keepSession).
const jfTokenFor = 10 * 365 * 24 * time.Hour

// jfClient is what an app says about itself in its Authorization header:
//
//	MediaBrowser Client="Jellyfin Roku", Device="Den", Version="3.2.6", DeviceId="…", Token="…"
type jfClient struct{ Client, Device, Version, DeviceID, Token string }

func jfClientOf(r *http.Request) jfClient {
	var c jfClient
	for _, name := range []string{"Authorization", "X-Emby-Authorization"} {
		scheme, rest, _ := strings.Cut(strings.TrimSpace(r.Header.Get(name)), " ")
		if !strings.EqualFold(scheme, "MediaBrowser") && !strings.EqualFold(scheme, "Emby") {
			continue
		}
		for k, v := range jfAuthFields(rest) {
			switch strings.ToLower(k) {
			case "client":
				c.Client = v
			case "device":
				c.Device = v
			case "version":
				c.Version = v
			case "deviceid":
				c.DeviceID = v
			case "token":
				c.Token = v
			}
		}
		break
	}
	if c.Token == "" {
		p := jfParams(r)
		for _, t := range []string{r.Header.Get("X-Emby-Token"), r.Header.Get("X-MediaBrowser-Token"), p.get("apikey"), p.get("api_key")} {
			if t != "" {
				c.Token = t
				break
			}
		}
	}
	return c
}

// jfAuthFields reads Key="value", Key="value"; values may be URL-encoded and
// may hold commas.
func jfAuthFields(s string) map[string]string {
	out := map[string]string{}
	for s != "" {
		k, rest, ok := strings.Cut(s, "=")
		if !ok {
			break
		}
		k, rest = strings.Trim(k, " ,"), strings.TrimLeft(rest, " ")
		var v string
		if q, ok := strings.CutPrefix(rest, `"`); ok {
			v, s, _ = strings.Cut(q, `"`)
		} else {
			v, s, _ = strings.Cut(rest, ",")
		}
		if u, err := url.PathUnescape(v); err == nil {
			v = u
		}
		out[k] = strings.TrimSpace(v)
	}
	return out
}

// device names the session: "Den (Jellyfin Roku)".
func (c jfClient) device() string {
	switch {
	case c.Device == "" && c.Client == "":
		return "Jellyfin app"
	case c.Device == "":
		return c.Client
	case c.Client == "":
		return c.Device
	}
	return clip(c.Device, 36) + " (" + clip(c.Client, 20) + ")"
}

func (c jfClient) roku() bool { return strings.Contains(strings.ToLower(c.Client), "roku") }

type jfClientKey struct{}

// jfAuthenticate is authenticate for Jellyfin apps. Cookies don't count
// here, so another site can't make a browser act through these routes.
func (s *Server) jfAuthenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := jfClientOf(r)
		r2 := r.Clone(r.Context())
		r2.Header.Set("Authorization", "Bearer "+c.Token)
		u, err := s.tokenUser(r2)
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "sign in to continue"})
			return
		}
		if u.MustChange {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "choose a new password in Couchside first"})
			return
		}
		ctx := db.WithAccess(db.WithProfile(r.Context(), u.ID), u.Access)
		ctx = context.WithValue(context.WithValue(ctx, userKey{}, u), jfClientKey{}, c)
		s.keepSession(ctx, u.Session, clientIP(r))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func jfClientFrom(ctx context.Context) jfClient {
	c, _ := ctx.Value(jfClientKey{}).(jfClient)
	return c
}

// keepSession moves a session's expiry out, at most daily.
func (s *Server) keepSession(ctx context.Context, sid, ip string) {
	now := time.Now()
	s.jelly.mu.Lock()
	if now.Sub(s.jelly.kept[sid]) < 24*time.Hour {
		s.jelly.mu.Unlock()
		return
	}
	if s.jelly.kept == nil || len(s.jelly.kept) > 1000 {
		s.jelly.kept = map[string]time.Time{}
	}
	s.jelly.kept[sid] = now
	s.jelly.mu.Unlock()
	if err := s.db.KeepSession(ctx, sid, now.Unix(), now.Add(sessionIdle).Unix(), ip); err != nil {
		slog.Warn("keep session", "err", err)
		return
	}
	s.auth.sessions.forget(sid)
}

// jfPublicUsers is the sign-in screen's list of people: the passwordless
// picker's. With passwords required it's empty, and the app asks for a name.
func (s *Server) jfPublicUsers(w http.ResponseWriter, r *http.Request) {
	out := []jm{}
	on, _, err := s.passwordless(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	if on {
		stubs, err := s.pickable(r.Context(), false)
		if err != nil {
			writeErr(w, err)
			return
		}
		for _, p := range stubs {
			out = append(out, s.jfUser(db.Profile{ID: p.ID, Name: p.Name, HasPassword: p.HasPassword}))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) jfUser(p db.Profile) jm {
	return jm{"Id": jfID(jfUser, p.ID), "Name": p.Name, "ServerId": s.jfServerID(), "HasPassword": p.HasPassword,
		"HasConfiguredPassword": p.HasPassword, "HasConfiguredEasyPassword": false, "EnableAutoLogin": false,
		"Configuration": jm{"PlayDefaultAudioTrack": true, "SubtitleMode": "Default", "SubtitleLanguagePreference": "",
			"AudioLanguagePreference": "", "DisplayMissingEpisodes": false, "GroupedFolders": []any{}, "OrderedViews": []any{},
			"LatestItemsExcludes": []any{}, "MyMediaExcludes": []any{}, "HidePlayedInLatest": false, "RememberAudioSelections": true,
			"RememberSubtitleSelections": true, "EnableNextEpisodeAutoPlay": true, "DisplayCollectionsView": false, "EnableLocalPassword": false},
		// Never an administrator here: the apps would offer Jellyfin's
		// dashboard, which Couchside doesn't have.
		"Policy": jm{"IsAdministrator": false, "IsHidden": false, "IsDisabled": false, "EnableLiveTvAccess": true, "EnableLiveTvManagement": false,
			"EnableMediaPlayback": true, "EnableAudioPlaybackTranscoding": true, "EnableVideoPlaybackTranscoding": true,
			"EnablePlaybackRemuxing": true, "EnableContentDeletion": false, "EnableContentDownloading": false, "EnableAllFolders": true,
			"EnableAllChannels": true, "EnableAllDevices": true, "EnableRemoteAccess": true, "EnableSharedDeviceControl": false,
			"EnableRemoteControlOfOtherUsers": false, "EnableUserPreferenceAccess": true, "EnableCollectionManagement": false,
			"EnableSubtitleManagement": false, "SyncPlayAccess": "None", "BlockedTags": []any{}, "AllowedTags": []any{}, "EnabledFolders": []any{},
			"EnabledChannels": []any{}, "EnabledDevices": []any{}, "BlockUnratedItems": []any{}, "AccessSchedules": []any{},
			"EnableContentDeletionFromFolders": []any{}, "MaxActiveSessions": 0, "RemoteClientBitrateLimit": 0,
			"AuthenticationProviderId": "Couchside", "PasswordResetProviderId": "Couchside"}}
}

// jfGrant opens a session for p and answers with its token.
func (s *Server) jfGrant(w http.ResponseWriter, r *http.Request, p db.Profile, device string) {
	if p.MustChangePassword {
		writeErr(w, forbidden("choose a new password in Couchside first"))
		return
	}
	t, err := s.openSession(w, r, p, "tv", device)
	if err != nil {
		writeErr(w, err)
		return
	}
	tok := s.auth.signer.Sign(auth.Claims{Session: t.SessionID, Profile: p.ID, Expires: time.Now().Add(jfTokenFor).Unix()})
	u, c := s.jfUser(p), jfClientOf(r)
	now := jfTime(time.Now().Unix())
	writeJSON(w, http.StatusOK, jm{"User": u, "AccessToken": tok, "ServerId": s.jfServerID(),
		"SessionInfo": jm{"Id": t.SessionID[:min(32, len(t.SessionID))], "UserId": u["Id"], "UserName": p.Name, "Client": c.Client, "DeviceName": c.Device,
			"DeviceId": c.DeviceID, "ApplicationVersion": c.Version, "LastActivityDate": now, "LastPlaybackCheckIn": now, "IsActive": true,
			"ServerId": s.jfServerID(), "PlayState": jm{"CanSeek": false, "IsPaused": false, "IsMuted": false, "RepeatMode": "RepeatNone"},
			"PlayableMediaTypes": []any{}, "SupportedCommands": []any{}, "AdditionalUsers": []any{}, "NowPlayingQueue": []any{}}})
}

// jfLogin signs in with a name and password. The Roku app always tries an
// empty password first and asks for one when that's refused, so for a
// profile with no password picking the name is enough, as in Couchside's own
// passwordless sign-in. An empty password is never checked against one, nor
// counted as a wrong guess.
func (s *Server) jfLogin(w http.ResponseWriter, r *http.Request) {
	var in jm
	if err := decode(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	field := func(names ...string) string {
		for k, v := range in {
			for _, n := range names {
				if t, ok := v.(string); ok && strings.EqualFold(k, n) {
					return t
				}
			}
		}
		return ""
	}
	name, pw := field("Username"), field("Pw")
	device := jfClientOf(r).device()
	if pw != "" {
		if p, ok := s.checkLogin(w, r, name, pw, ""); ok {
			s.jfGrant(w, r, p, device)
		}
		return
	}
	refuse := func() {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "wrong name or password"})
	}
	on, _, err := s.passwordless(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	if !on {
		refuse()
		return
	}
	p, _, err := s.db.ProfileForLogin(r.Context(), name)
	if err != nil || p.HasPassword {
		refuse()
		return
	}
	if p, ok := s.checkPick(w, r, p.ID); ok {
		s.jfGrant(w, r, p, device)
	}
}

// Quick Connect is Couchside's sign-in by code under another name: the TV
// shows the code, and someone signed in enters it at /link.
func (s *Server) jfQuickStart(w http.ResponseWriter, r *http.Request) {
	secret, code, ok := s.newDeviceCode(w, r, jfClientOf(r).device())
	if ok {
		writeJSON(w, http.StatusOK, jfQuick(secret, code, false))
	}
}

func jfQuick(secret, code string, done bool) jm {
	return jm{"Secret": secret, "Code": code, "Authenticated": done, "DateAdded": jfTime(time.Now().Unix()), "DeviceId": "", "DeviceName": "",
		"AppName": "", "AppVersion": ""}
}

func (s *Server) jfQuickPoll(w http.ResponseWriter, r *http.Request) {
	secret := jfParams(r).get("secret")
	code, c, ok := s.findDeviceCode(secret, false)
	if !ok {
		writeErr(w, httpError{http.StatusNotFound, "that code has expired; start again"})
		return
	}
	writeJSON(w, http.StatusOK, jfQuick(secret, code, c.profile != 0))
}

func (s *Server) jfQuickLogin(w http.ResponseWriter, r *http.Request) {
	var in struct{ Secret string }
	if err := decode(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	_, c, ok := s.findDeviceCode(in.Secret, true)
	if !ok || c.profile == 0 {
		writeErr(w, httpError{http.StatusUnauthorized, "that code hasn't been entered yet, or has expired"})
		return
	}
	p, err := s.db.Profile(r.Context(), c.profile)
	if err != nil || p.Disabled {
		writeErr(w, httpError{http.StatusUnauthorized, "that account can't sign in"})
		return
	}
	s.jfGrant(w, r, p, c.device)
}

func (s *Server) jfLogout(w http.ResponseWriter, r *http.Request) {
	sid := currentUser(r.Context()).Session
	if err := s.db.DeleteSession(r.Context(), sid); err != nil {
		writeErr(w, err)
		return
	}
	s.auth.sessions.forget(sid)
	s.presence.setPlaying(r, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) jfMe(w http.ResponseWriter, r *http.Request) {
	p, err := s.db.Profile(r.Context(), currentUser(r.Context()).ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.jfUser(p))
}

func (s *Server) jfMeList(w http.ResponseWriter, r *http.Request) {
	p, err := s.db.Profile(r.Context(), currentUser(r.Context()).ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, []jm{s.jfUser(p)})
}

// jfTime is a moment as Jellyfin writes it.
func jfTime(unix int64) string {
	return time.Unix(unix, 0).UTC().Format("2006-01-02T15:04:05.0000000Z")
}
